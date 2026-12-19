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

func poisonConn(t *testing.T, conn *websocket.Conn) {
	t.Helper()
	// A read deadline in the past makes the next read fail, and gorilla keeps
	// that error on the connection forever.
	_ = conn.SetReadDeadline(time.Now().Add(-time.Hour))
	if _, _, err := conn.ReadMessage(); err == nil {
		t.Fatal("expected the forced read to fail")
	}
}

// assertSingleRetry checks that the code under test dialed exactly one fresh
// connection after the pooled ones turned out to be unusable.
func assertSingleRetry(t *testing.T, srv *wsTestServer, before int32) {
	t.Helper()
	srv.waitDials(t, before+1)
	time.Sleep(150 * time.Millisecond)
	if got := srv.dials.Load() - before; got != 1 {
		t.Fatalf("expected exactly one retry on a fresh connection, got %d dials", got)
	}
}

func TestTakeDiscardsPooledConnWithPermanentReadError(t *testing.T) {
	srv := newWSTestServer(t, func(conn *websocket.Conn, _ int) { drain(conn) })
	p := newTestPool(t, srv)

	dead, _, err := websocket.DefaultDialer.Dial(srv.wsURL(), nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	poisonConn(t, dead)

	now := time.Now()
	p.conns[p.key("oid", "tid")] = []*pooledConn{{conn: dead, created: now, lastUsed: now, handshook: true}}

	srv.waitDials(t, 1)
	before := srv.dials.Load()
	conn, reused, err := p.Take(context.Background(), "oid", "tid", srv.wsURL())
	if err != nil {
		t.Fatalf("Take: %v", err)
	}
	defer conn.Close()
	if reused {
		t.Fatal("a pooled connection with a permanent read error must not be reused")
	}
	assertSingleRetry(t, srv, before)
	if n := p.Idle("oid", "tid"); n != 0 {
		t.Fatalf("dead connection must be evicted from the pool, idle=%d", n)
	}
}

func TestTakeResetsReadDeadlineBeforeReuse(t *testing.T) {
	srv := newWSTestServer(t, func(conn *websocket.Conn, _ int) {
		defer conn.Close()
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":6}`+rs))
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":6}`+rs))
		drain(conn)
	})
	p := newTestPool(t, srv)

	conn, _, err := websocket.DefaultDialer.Dial(srv.wsURL(), nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	// A deadline left in the past must not survive into the reuse.
	_ = conn.SetReadDeadline(time.Now().Add(-time.Hour))

	now := time.Now()
	p.conns[p.key("oid", "tid")] = []*pooledConn{{conn: conn, created: now, lastUsed: now, handshook: true}}

	got, reused, err := p.Take(context.Background(), "oid", "tid", srv.wsURL())
	if err != nil {
		t.Fatalf("Take: %v", err)
	}
	defer got.Close()
	if !reused {
		t.Fatal("a healthy pooled connection must be reused once its deadlines are reset")
	}
	_ = got.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, _, err := got.ReadMessage(); err != nil {
		t.Fatalf("reused connection is not readable: %v", err)
	}
}

func TestTakeRetriesExactlyOnceOnAFreshConnection(t *testing.T) {
	srv := newWSTestServer(t, func(conn *websocket.Conn, _ int) { drain(conn) })
	p := newTestPool(t, srv)

	now := time.Now()
	for i := 0; i < maxPoolPerKey; i++ {
		dead, _, err := websocket.DefaultDialer.Dial(srv.wsURL(), nil)
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		poisonConn(t, dead)
		p.conns[p.key("oid", "tid")] = append(p.conns[p.key("oid", "tid")], &pooledConn{conn: dead, created: now, lastUsed: now, handshook: true})
	}

	srv.waitDials(t, int32(maxPoolPerKey))
	before := srv.dials.Load()
	conn, reused, err := p.Take(context.Background(), "oid", "tid", srv.wsURL())
	if err != nil {
		t.Fatalf("Take: %v", err)
	}
	defer conn.Close()
	if reused {
		t.Fatal("unusable pooled connections must not be handed out")
	}
	assertSingleRetry(t, srv, before)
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
}
