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

// serveHandshakeThenDrain answers the SignalR handshake so Warm succeeds.
func serveHandshakeThenDrain(conn *websocket.Conn) {
	defer conn.Close()
	if _, _, err := conn.ReadMessage(); err != nil {
		return
	}
	if err := conn.WriteMessage(websocket.TextMessage, []byte("{}\x1e")); err != nil {
		return
	}
	drain(conn)
}

func TestWarmCountsOnlyFreshConnectionsTowardsCapacity(t *testing.T) {
	srv := newWSTestServer(t, func(conn *websocket.Conn, _ int) { serveHandshakeThenDrain(conn) })
	p := newTestPool(t, srv)

	now := time.Now()
	stale := make([]*pooledConn, 0, maxPoolPerKey)
	for i := 0; i < maxPoolPerKey; i++ {
		c, _, err := websocket.DefaultDialer.Dial(srv.wsURL(), nil)
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		stale = append(stale, &pooledConn{conn: c, created: now, lastUsed: now.Add(-poolIdleTTL - time.Second), handshook: true})
	}
	p.conns[p.key("oid", "tid")] = stale

	if n := p.Idle("oid", "tid"); n != 0 {
		t.Fatalf("stale connections must not count as idle, got %d", n)
	}
	if !p.Warm(context.Background(), Account{OID: "oid", TID: "tid"}, srv.wsURL()) {
		t.Fatal("Warm must refill when the pool only holds stale connections")
	}
	if n := p.Idle("oid", "tid"); n != 1 {
		t.Fatalf("expected one fresh connection after warming, got %d", n)
	}
}

func TestPoolCountersTrackHitsMissesAndEvictions(t *testing.T) {
	srv := newWSTestServer(t, func(conn *websocket.Conn, _ int) { serveHandshakeThenDrain(conn) })
	p := newTestPool(t, srv)

	conn, reused, err := p.Take(context.Background(), "oid", "tid", srv.wsURL())
	if err != nil {
		t.Fatalf("Take: %v", err)
	}
	if reused {
		t.Fatal("an empty pool must not report a hit")
	}
	conn.Close()
	if got := p.misses.Load(); got != 1 {
		t.Fatalf("expected one miss, got %d", got)
	}

	live, _, err := websocket.DefaultDialer.Dial(srv.wsURL(), nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	now := time.Now()
	p.conns[p.key("oid", "tid")] = []*pooledConn{{conn: live, created: now, lastUsed: now, handshook: true}}
	got, reused, err := p.Take(context.Background(), "oid", "tid", srv.wsURL())
	if err != nil {
		t.Fatalf("Take: %v", err)
	}
	if !reused {
		t.Fatal("a fresh pooled connection must be a hit")
	}
	got.Close()
	if n := p.hits.Load(); n != 1 {
		t.Fatalf("expected one hit, got %d", n)
	}

	old, _, err := websocket.DefaultDialer.Dial(srv.wsURL(), nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	p.conns[p.key("oid", "tid")] = []*pooledConn{{conn: old, created: now, lastUsed: now.Add(-poolIdleTTL - time.Second), handshook: true}}
	evictedConn, _, err := p.Take(context.Background(), "oid", "tid", srv.wsURL())
	if err != nil {
		t.Fatalf("Take: %v", err)
	}
	evictedConn.Close()
	if n := p.evicted.Load(); n != 1 {
		t.Fatalf("expected one eviction, got %d", n)
	}

	p.noteWriteRetry()
	p.noteReadRetry()
	stats := p.Stats()
	for _, k := range []string{"hits", "misses", "evicted", "write_retries", "read_retries"} {
		if _, ok := stats[k]; !ok {
			t.Fatalf("Stats must expose %q, got %v", k, stats)
		}
	}
	if stats["hits"].(uint64) != 1 || stats["misses"].(uint64) != 2 || stats["evicted"].(uint64) != 1 {
		t.Fatalf("unexpected counters: %v", stats)
	}
	if stats["write_retries"].(uint64) != 1 || stats["read_retries"].(uint64) != 1 {
		t.Fatalf("retry counters not exposed: %v", stats)
	}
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

	fresh, _, err := p.DialFresh(context.Background(), srv.wsURL())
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
