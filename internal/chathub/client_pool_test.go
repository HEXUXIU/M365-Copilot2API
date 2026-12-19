package chathub

import (
	"bytes"
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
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

// serveAny answers a connection regardless of whether the client already
// handshaked on it: a pooled connection is handed out mid-conversation, a
// fresh one starts with the SignalR handshake. onPayload decides what upstream
// sends once the request payload arrives.
func serveAny(conn *websocket.Conn, payloads *atomic.Int32, onPayload func(conn *websocket.Conn)) {
	defer conn.Close()
	for {
		_, msg, err := conn.ReadMessage()
		if err != nil {
			return
		}
		if bytes.Contains(msg, []byte(`"protocol":"json"`)) {
			if err := conn.WriteMessage(websocket.TextMessage, []byte("{}\x1e")); err != nil {
				return
			}
			continue
		}
		if bytes.Contains(msg, []byte(`"type":6`)) {
			continue
		}
		if payloads != nil {
			payloads.Add(1)
		}
		onPayload(conn)
		return
	}
}

// halfClosePooled sends FIN without a WebSocket close frame while keeping the
// read side open: the client's writes still succeed into the kernel buffer and
// only its first read fails, which is how a pooled socket dies in production.
func halfClosePooled(conn *websocket.Conn) {
	defer conn.Close()
	tcp, ok := conn.UnderlyingConn().(*net.TCPConn)
	if !ok {
		return
	}
	_ = tcp.CloseWrite()
	drain(conn)
}

func replyHi(conn *websocket.Conn) {
	_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":1,"target":"update","arguments":[{"messages":[{"author":"bot","text":"hi"}]}]}`+rs))
	_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":3}`+rs))
	drain(conn)
}

// seedPooledConn puts a live, already handshaked connection into the pool.
func seedPooledConn(t *testing.T, c *Client, srv *wsTestServer) {
	t.Helper()
	live, _, err := websocket.DefaultDialer.Dial(srv.wsURL(), nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	now := time.Now()
	c.Pool.conns[c.Pool.key(testAccount.OID, testAccount.TID)] = []*pooledConn{{
		conn:      live,
		created:   now,
		lastUsed:  now,
		handshook: true,
	}}
}

func TestPooledConnFirstReadFailureRetriesOnFreshConnection(t *testing.T) {
	var payloads atomic.Int32
	srv := newWSTestServer(t, func(conn *websocket.Conn, dial int) {
		if dial == 1 {
			halfClosePooled(conn)
			return
		}
		serveAny(conn, &payloads, replyHi)
	})
	c := newTestClient(t, srv)
	seedPooledConn(t, c, srv)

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
	if got := c.Pool.readRetries.Load(); got != 1 {
		t.Fatalf("expected exactly one first-read retry, got %d", got)
	}
	if got := c.Pool.writeRetries.Load(); got != 0 {
		t.Fatalf("the write succeeded, so no write retry may be counted, got %d", got)
	}
}

func TestFirstReadRetryHappensAtMostOnce(t *testing.T) {
	var payloads atomic.Int32
	srv := newWSTestServer(t, func(conn *websocket.Conn, dial int) {
		if dial == 1 {
			halfClosePooled(conn)
			return
		}
		// The redialed connection dies right after the payload too.
		serveAny(conn, &payloads, func(conn *websocket.Conn) { conn.Close() })
	})
	c := newTestClient(t, srv)
	seedPooledConn(t, c, srv)

	if _, err := c.Chat(context.Background(), testAccount, Request{Text: "hello"}); err == nil {
		t.Fatal("expected an error once the redialed connection died as well")
	}
	if got := c.Pool.readRetries.Load(); got != 1 {
		t.Fatalf("a request may be retried only once, read_retries=%d", got)
	}
}

func TestNoRetryOnceTheStreamProducedData(t *testing.T) {
	var payloads atomic.Int32
	srv := newWSTestServer(t, func(conn *websocket.Conn, dial int) {
		if dial == 1 {
			serveAny(conn, &payloads, func(conn *websocket.Conn) {
				_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":1,"target":"update","arguments":[{"messages":[{"author":"bot","text":"hi"}]}]}`+rs))
				conn.Close()
			})
			return
		}
		serveAny(conn, &payloads, replyHi)
	})
	c := newTestClient(t, srv)
	seedPooledConn(t, c, srv)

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
	if got := payloads.Load(); got != 1 {
		t.Fatalf("a request that already streamed data must not be retried, payloads=%d", got)
	}
	if got := c.Pool.readRetries.Load(); got != 0 {
		t.Fatalf("a request that already streamed data must not be retried, read_retries=%d", got)
	}
}

// newRetryDialStatusServer serves the seeded pooled connection, then answers
// every later dial with the given HTTP status.
func newRetryDialStatusServer(t *testing.T, status int) *wsTestServer {
	t.Helper()
	srv := &wsTestServer{}
	up := websocket.Upgrader{}
	srv.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if srv.dials.Add(1) == 1 {
			conn, err := up.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			halfClosePooled(conn)
			return
		}
		w.Header().Set("Retry-After", "7")
		w.WriteHeader(status)
	}))
	t.Cleanup(srv.Server.Close)
	return srv
}

func TestRetryDialFailureKeepsStatusClassification(t *testing.T) {
	cases := []struct {
		status int
		kind   string
	}{
		{429, "QUOTA_429"},
		{401, "AUTH_EXPIRED_401"},
		{503, "OVERLOAD_503"},
		{403, "FORBIDDEN_403"},
	}
	for _, tc := range cases {
		t.Run(tc.kind, func(t *testing.T) {
			srv := newRetryDialStatusServer(t, tc.status)
			c := newTestClient(t, srv)
			seedPooledConn(t, c, srv)

			_, err := c.Chat(context.Background(), testAccount, Request{Text: "hello"})
			var de *DialError
			if !errors.As(err, &de) {
				t.Fatalf("expected a DialError, got %v", err)
			}
			if de.Status != tc.status || de.Kind != tc.kind {
				t.Fatalf("retry dial lost the classification: status=%d kind=%q", de.Status, de.Kind)
			}
			if de.RetryAfter != 7 {
				t.Fatalf("expected Retry-After to survive, got %d", de.RetryAfter)
			}
		})
	}
}

func TestRetryPathContextCanceledMapsToClientCanceled(t *testing.T) {
	srv := newWSTestServer(t, func(conn *websocket.Conn, dial int) {
		if dial == 1 {
			halfClosePooled(conn)
			return
		}
		serveAny(conn, nil, replyHi)
	})
	c := newTestClient(t, srv)
	seedPooledConn(t, c, srv)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := c.Chat(ctx, testAccount, Request{Text: "hello"})
	var de *DialError
	if !errors.As(err, &de) {
		t.Fatalf("expected a DialError, got %v", err)
	}
	if de.Kind != "CLIENT_CANCELED" {
		t.Fatalf("a cancelled context must classify as CLIENT_CANCELED, got %q", de.Kind)
	}
}

func TestClassifyDialFailureKeepsStatusAndCancellation(t *testing.T) {
	if de := classifyDialFailure(nil, context.Canceled); de.Kind != "CLIENT_CANCELED" {
		t.Fatalf("cancelled dial must be CLIENT_CANCELED, got %q", de.Kind)
	}
	resp := &http.Response{StatusCode: 429, Header: http.Header{"Retry-After": []string{"7"}}}
	de := classifyDialFailure(resp, errors.New("boom"))
	if de.Kind != "QUOTA_429" || de.Status != 429 || de.RetryAfter != 7 {
		t.Fatalf("status classification lost: %+v", de)
	}
}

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
