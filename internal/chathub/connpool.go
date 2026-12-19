package chathub

import (
	"bytes"
	"context"
	"log"
	"net/http"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

type pooledConn struct {
	conn      *websocket.Conn
	created   time.Time
	lastUsed  time.Time
	handshook bool
}

const maxPoolPerKey = 2

const (
	poolMaxAge = 2 * time.Minute
	// poolIdleTTL caps how long a connection may sit unread before it is
	// considered stale: upstream closes idle ChatHub sockets, and a socket
	// that has been idle that long cannot be verified cheaply.
	poolIdleTTL = 30 * time.Second
	// poolProbeWindow bounds the liveness read performed before a pooled
	// connection is handed out. Nothing is in flight on a pooled socket, so
	// the read either returns a server keepalive/close frame immediately or
	// the connection is treated as unusable.
	poolProbeWindow = 100 * time.Millisecond
)

// MaxPoolPerKey is the number of idle connections kept per account. Exported so
// the keep-alive loop refills only to the pool's real capacity.
const MaxPoolPerKey = maxPoolPerKey

type ConnPool struct {
	mu     sync.Mutex
	conns  map[string][]*pooledConn // key = oid|tid, up to maxPoolPerKey connections
	dialer *websocket.Dialer
	header http.Header
	stop   chan struct{}
}

func NewConnPool(dialer *websocket.Dialer, header http.Header) *ConnPool {
	p := &ConnPool{
		conns:  make(map[string][]*pooledConn),
		dialer: dialer,
		header: header,
		stop:   make(chan struct{}),
	}
	go p.gcLoop()
	return p
}

func (p *ConnPool) key(oid, tid string) string { return oid + "|" + tid }

func (p *ConnPool) Take(ctx context.Context, oid, tid string, wsURL string) (*websocket.Conn, bool, error) {
	p.mu.Lock()
	key := p.key(oid, tid)
	now := time.Now()
	kept := make([]*pooledConn, 0, len(p.conns[key]))
	var candidate *websocket.Conn
	for _, pc := range p.conns[key] {
		fresh := pc.handshook && now.Sub(pc.created) < poolMaxAge && now.Sub(pc.lastUsed) < poolIdleTTL
		if !fresh {
			pc.conn.Close()
			continue
		}
		if candidate == nil {
			candidate = pc.conn
			continue
		}
		kept = append(kept, pc)
	}
	if len(kept) == 0 {
		delete(p.conns, key)
	} else {
		p.conns[key] = kept
	}
	p.mu.Unlock()

	if candidate != nil {
		if err := probeConn(candidate); err != nil {
			log.Printf("[connpool] discarding unusable pooled connection oid=%s: %v", oid, err)
			candidate.Close()
			candidate = nil
		}
	}

	if candidate != nil {
		return candidate, true, nil
	}

	conn, resp, err := p.dialer.DialContext(ctx, wsURL, p.header.Clone())
	if err != nil {
		if resp != nil {
			log.Printf("[connpool] dial failed oid=%s status=%d", oid, resp.StatusCode)
		}
		return nil, false, err
	}
	return conn, false, nil
}

// probeConn verifies that a pooled connection can still be read from and
// leaves both deadlines cleared for the caller. gorilla/websocket makes every
// read error permanent on a connection, so a failed probe also poisons the
// connection — which is exactly why the caller must discard it instead of
// handing it out.
func probeConn(conn *websocket.Conn) error {
	_ = conn.SetReadDeadline(time.Now().Add(poolProbeWindow))
	_, msg, err := conn.ReadMessage()
	_ = conn.SetReadDeadline(time.Time{})
	_ = conn.SetWriteDeadline(time.Time{})
	if err != nil {
		return err
	}
	// No request is in flight on a pooled socket, so the only frames that can
	// arrive are server keepalives; answer them to keep the socket healthy.
	if bytes.Contains(msg, []byte(`"type":6`)) {
		if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":6}`+rs)); err != nil {
			return err
		}
	}
	return nil
}

func (p *ConnPool) Warm(ctx context.Context, acc Account, wsURL string) bool {
	if wsURL == "" {
		return false
	}
	key := p.key(acc.OID, acc.TID)

	p.mu.Lock()
	if len(p.conns[key]) >= maxPoolPerKey {
		p.mu.Unlock()
		return false
	}
	p.mu.Unlock()

	conn, resp, err := p.dialer.DialContext(ctx, wsURL, p.header.Clone())
	if err != nil {
		if resp != nil {
			log.Printf("[connpool] warm dial failed oid=%s status=%d err=%v", acc.OID, resp.StatusCode, err)
		} else {
			log.Printf("[connpool] warm dial failed oid=%s err=%v", acc.OID, err)
		}
		return false
	}

	if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"protocol":"json","version":1}`+"\x1e")); err != nil {
		log.Printf("[connpool] warm handshake send failed: %v", err)
		conn.Close()
		return false
	}
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	_, _, err = conn.ReadMessage()
	if err != nil {
		log.Printf("[connpool] warm handshake recv failed: %v", err)
		conn.Close()
		return false
	}
	_ = conn.SetReadDeadline(time.Time{})

	p.mu.Lock()
	if len(p.conns[key]) >= maxPoolPerKey {
		conn.Close()
		p.mu.Unlock()
		return false
	}
	now := time.Now()
	p.conns[key] = append(p.conns[key], &pooledConn{conn: conn, created: now, lastUsed: now, handshook: true})
	p.mu.Unlock()

	log.Printf("[connpool] warmed connection oid=%s tid=%s", acc.OID, acc.TID)
	return true
}

// Idle returns how many pooled, still-fresh connections this pool currently
// holds for the account. Used by the keeper to refill only the real gap.
func (p *ConnPool) Idle(oid, tid string) int {
	if p == nil {
		return 0
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	n := 0
	for _, pc := range p.conns[p.key(oid, tid)] {
		if pc.handshook && now.Sub(pc.created) < poolMaxAge && now.Sub(pc.lastUsed) < poolIdleTTL {
			n++
		}
	}
	return n
}

func (p *ConnPool) Discard(oid, tid string, conn *websocket.Conn) {
	if conn != nil {
		conn.Close()
	}
}

func (p *ConnPool) GC() {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	for k, conns := range p.conns {
		kept := conns[:0]
		for _, pc := range conns {
			if now.Sub(pc.created) > poolMaxAge || now.Sub(pc.lastUsed) > poolIdleTTL {
				pc.conn.Close()
			} else {
				kept = append(kept, pc)
			}
		}
		if len(kept) == 0 {
			delete(p.conns, k)
		} else {
			p.conns[k] = kept
		}
	}
}

func (p *ConnPool) Close() {
	close(p.stop)
	p.mu.Lock()
	defer p.mu.Unlock()
	for k, conns := range p.conns {
		for _, pc := range conns {
			pc.conn.Close()
		}
		delete(p.conns, k)
	}
}

func (p *ConnPool) Stats() map[string]any {
	p.mu.Lock()
	defer p.mu.Unlock()
	total := 0
	details := make([]map[string]any, 0)
	for k, conns := range p.conns {
		for _, pc := range conns {
			total++
			details = append(details, map[string]any{"key": k, "age_ms": time.Since(pc.created).Milliseconds(), "handshook": pc.handshook})
		}
	}
	return map[string]any{"mode": "connpool", "pooled_connections": total, "details": details}
}

func (p *ConnPool) gcLoop() {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-p.stop:
			return
		case <-ticker.C:
			p.GC()
		}
	}
}
