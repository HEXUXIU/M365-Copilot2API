package chathub

import (
	"bytes"
	"context"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func newTestClient(t *testing.T, srv *wsTestServer) *Client {
	t.Helper()
	old := wsBase
	wsBase = srv.wsURL()
	t.Cleanup(func() { wsBase = old })
	d := &websocket.Dialer{}
	c := &Client{
		HTTPHeader: http.Header{},
		HTTPClient: http.DefaultClient,
		Dialer:     d,
		Pool:       NewConnPool(d, http.Header{}),
	}
	t.Cleanup(c.Pool.Close)
	return c
}

// serveChatHub answers the SignalR handshake and hands the request payload to
// reply, which decides what the upstream sends back.
func serveChatHub(conn *websocket.Conn, reply func(conn *websocket.Conn)) {
	defer conn.Close()
	if _, _, err := conn.ReadMessage(); err != nil {
		return
	}
	if err := conn.WriteMessage(websocket.TextMessage, []byte("{}\x1e")); err != nil {
		return
	}
	for {
		_, msg, err := conn.ReadMessage()
		if err != nil {
			return
		}
		if bytes.Contains(msg, []byte(`"type":6`)) {
			continue
		}
		reply(conn)
		return
	}
}

// serveChatHubCounting is serveChatHub plus a count of request payloads that
// actually reached upstream, which is what a duplicated retry would inflate.
func serveChatHubCounting(conn *websocket.Conn, payloads *atomic.Int32, reply func(conn *websocket.Conn)) {
	defer conn.Close()
	if _, _, err := conn.ReadMessage(); err != nil {
		return
	}
	if err := conn.WriteMessage(websocket.TextMessage, []byte("{}\x1e")); err != nil {
		return
	}
	for {
		_, msg, err := conn.ReadMessage()
		if err != nil {
			return
		}
		if bytes.Contains(msg, []byte(`"type":6`)) {
			continue
		}
		payloads.Add(1)
		reply(conn)
		return
	}
}

var testAccount = Account{AccessToken: "token", OID: "oid", TID: "tid"}

// seedDeadPooledConn puts a connection whose socket is already closed into the
// pool, so handing it out makes the payload write fail before anything is
// delivered upstream.
func seedDeadPooledConn(t *testing.T, c *Client, srv *wsTestServer) {
	t.Helper()
	dead, _, err := websocket.DefaultDialer.Dial(srv.wsURL(), nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	dead.Close()
	now := time.Now()
	c.Pool.conns[c.Pool.key(testAccount.OID, testAccount.TID)] = []*pooledConn{{
		conn:      dead,
		created:   now,
		lastUsed:  now,
		handshook: true,
	}}
}

func TestPooledConnPayloadWriteFailureRetriesOnFreshConnection(t *testing.T) {
	var payloads atomic.Int32
	srv := newWSTestServer(t, func(conn *websocket.Conn, _ int) {
		serveChatHubCounting(conn, &payloads, func(conn *websocket.Conn) {
			_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":1,"target":"update","arguments":[{"messages":[{"author":"bot","text":"hi"}]}]}`+rs))
			_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":3}`+rs))
			drain(conn)
		})
	})
	c := newTestClient(t, srv)
	seedDeadPooledConn(t, c, srv)

	res, err := c.Chat(context.Background(), testAccount, Request{Text: "hello"})
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if res.Text != "hi" {
		t.Fatalf("unexpected text %q", res.Text)
	}
	if got := payloads.Load(); got != 1 {
		t.Fatalf("expected exactly one payload to reach upstream, got %d", got)
	}
}

func TestPooledConnPayloadWriteFailureRetriesOnlyOnce(t *testing.T) {
	var payloads atomic.Int32
	srv := newWSTestServer(t, func(conn *websocket.Conn, _ int) {
		serveChatHubCounting(conn, &payloads, func(conn *websocket.Conn) {
			// The payload was delivered, then upstream dies: a second retry
			// would duplicate the request.
			conn.Close()
		})
	})
	c := newTestClient(t, srv)
	seedDeadPooledConn(t, c, srv)

	if _, err := c.Chat(context.Background(), testAccount, Request{Text: "hello"}); err == nil {
		t.Fatal("expected an error once the retried connection died after the payload was sent")
	}
	if got := payloads.Load(); got != 1 {
		t.Fatalf("a failure after the payload was written must not be retried, payloads=%d", got)
	}
}

func TestNoRetryOnceTheStreamProducedData(t *testing.T) {
	srv := newWSTestServer(t, func(conn *websocket.Conn, _ int) {
		serveChatHub(conn, func(conn *websocket.Conn) {
			_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":1,"target":"update","arguments":[{"messages":[{"author":"bot","text":"hi"}]}]}`+rs))
			conn.Close()
		})
	})
	c := newTestClient(t, srv)

	var deltas []string
	_, err := c.ChatWithDelta(context.Background(), testAccount, Request{Text: "hello"}, func(d string) error {
		deltas = append(deltas, d)
		return nil
	})
	if err == nil {
		t.Fatal("expected an error once the stream died after partial data")
	}
	if len(deltas) == 0 || deltas[0] != "hi" {
		t.Fatalf("expected the partial text to have been streamed, got %q", deltas)
	}
	srv.waitDials(t, 1)
	time.Sleep(300 * time.Millisecond)
	if got := srv.dials.Load(); got != 1 {
		t.Fatalf("a request that already streamed data must not be retried, dials=%d", got)
	}
}

func TestRequestConnectionIsClosedInsteadOfPooled(t *testing.T) {
	closed := make(chan struct{})
	srv := newWSTestServer(t, func(conn *websocket.Conn, dial int) {
		if dial != 1 {
			serveChatHub(conn, func(conn *websocket.Conn) {})
			return
		}
		serveChatHub(conn, func(conn *websocket.Conn) {
			_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":1,"target":"update","arguments":[{"messages":[{"author":"bot","text":"hi"}]}]}`+rs))
			_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":3}`+rs))
			for {
				if _, _, err := conn.ReadMessage(); err != nil {
					close(closed)
					return
				}
			}
		})
	})
	c := newTestClient(t, srv)

	res, err := c.Chat(context.Background(), testAccount, Request{Text: "hello"})
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if res.Text != "hi" {
		t.Fatalf("unexpected text %q", res.Text)
	}
	select {
	case <-closed:
	case <-time.After(3 * time.Second):
		t.Fatal("the request connection was kept alive; it must be closed, never pooled")
	}
}
