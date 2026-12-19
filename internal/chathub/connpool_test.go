package chathub

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

type wsTestServer struct {
	*httptest.Server
	dials atomic.Int32
}

func (s *wsTestServer) wsURL() string {
	return "ws" + strings.TrimPrefix(s.URL, "http")
}

// waitDials blocks until the server has counted at least n connections, so a
// test can measure the dials caused by the code under test only.
func (s *wsTestServer) waitDials(t *testing.T, n int32) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if s.dials.Load() >= n {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("server did not observe %d dials", n)
}

func newWSTestServer(t *testing.T, handle func(conn *websocket.Conn, dial int)) *wsTestServer {
	t.Helper()
	srv := &wsTestServer{}
	up := websocket.Upgrader{}
	srv.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		handle(conn, int(srv.dials.Add(1)))
	}))
	t.Cleanup(srv.Server.Close)
	return srv
}

// drain keeps a server-side connection open until the peer goes away.
func drain(conn *websocket.Conn) {
	for {
		if _, _, err := conn.ReadMessage(); err != nil {
			return
		}
	}
}

func newTestPool(t *testing.T, srv *wsTestServer) *ConnPool {
	t.Helper()
	p := NewConnPool(&websocket.Dialer{}, http.Header{})
	t.Cleanup(p.Close)
	return p
}

func TestTakeHandsOutIdlePooledConnectionWithoutProbing(t *testing.T) {
	srv := newWSTestServer(t, func(conn *websocket.Conn, _ int) { drain(conn) })
	p := newTestPool(t, srv)

	idle, _, err := websocket.DefaultDialer.Dial(srv.wsURL(), nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	now := time.Now()
	p.conns[p.key("oid", "tid")] = []*pooledConn{{conn: idle, created: now, lastUsed: now, handshook: true}}

	srv.waitDials(t, 1)
	got, reused, err := p.Take(context.Background(), "oid", "tid", srv.wsURL())
	if err != nil {
		t.Fatalf("Take: %v", err)
	}
	defer got.Close()
	if !reused {
		t.Fatal("a fresh pooled connection must be handed out without any liveness probe")
	}
	if got != idle {
		t.Fatal("Take must return the pooled connection itself")
	}
	if n := srv.dials.Load(); n != 1 {
		t.Fatalf("handing out a pooled connection must not dial, dials=%d", n)
	}
}

func TestTakeSkipsConnectionsIdleTooLong(t *testing.T) {
	srv := newWSTestServer(t, func(conn *websocket.Conn, _ int) { drain(conn) })
	p := newTestPool(t, srv)

	idle, _, err := websocket.DefaultDialer.Dial(srv.wsURL(), nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	now := time.Now()
	p.conns[p.key("oid", "tid")] = []*pooledConn{{
		conn:      idle,
		created:   now,
		lastUsed:  now.Add(-poolIdleTTL - time.Second),
		handshook: true,
	}}

	conn, reused, err := p.Take(context.Background(), "oid", "tid", srv.wsURL())
	if err != nil {
		t.Fatalf("Take: %v", err)
	}
	defer conn.Close()
	if reused {
		t.Fatal("a connection idle past the TTL must not be reused")
	}
	if n := p.Idle("oid", "tid"); n != 0 {
		t.Fatalf("a connection idle past the TTL must be evicted, idle=%d", n)
	}
}

func TestTakeSkipsConnectionsOlderThanMaxAge(t *testing.T) {
	srv := newWSTestServer(t, func(conn *websocket.Conn, _ int) { drain(conn) })
	p := newTestPool(t, srv)

	old, _, err := websocket.DefaultDialer.Dial(srv.wsURL(), nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	now := time.Now()
	p.conns[p.key("oid", "tid")] = []*pooledConn{{
		conn:      old,
		created:   now.Add(-poolMaxAge - time.Second),
		lastUsed:  now,
		handshook: true,
	}}

	conn, reused, err := p.Take(context.Background(), "oid", "tid", srv.wsURL())
	if err != nil {
		t.Fatalf("Take: %v", err)
	}
	defer conn.Close()
	if reused {
		t.Fatal("a connection older than the max age must not be reused")
	}
}

func TestDialFreshNeverServesAPooledConnection(t *testing.T) {
	srv := newWSTestServer(t, func(conn *websocket.Conn, _ int) { drain(conn) })
	p := newTestPool(t, srv)

	pooled, _, err := websocket.DefaultDialer.Dial(srv.wsURL(), nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	now := time.Now()
	p.conns[p.key("oid", "tid")] = []*pooledConn{{conn: pooled, created: now, lastUsed: now, handshook: true}}

	fresh, err := p.DialFresh(context.Background(), srv.wsURL())
	if err != nil {
		t.Fatalf("DialFresh: %v", err)
	}
	defer fresh.Close()
	if fresh == pooled {
		t.Fatal("DialFresh must never hand out a pooled connection")
	}
	if n := p.Idle("oid", "tid"); n != 1 {
		t.Fatalf("DialFresh must leave the pool untouched, idle=%d", n)
	}
}
