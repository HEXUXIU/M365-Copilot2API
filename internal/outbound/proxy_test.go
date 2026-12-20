package outbound

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gorilla/websocket"
)

func TestRemoveProxyNormalizesAndRejectsMissing(t *testing.T) {
	if err := ConfigurePool([]string{"http://example.com/"}); err != nil {
		t.Fatal(err)
	}
	if err := RemoveProxy("http://example.com"); err != nil {
		t.Fatal(err)
	}
	if len(ProxyPoolStatus()) != 0 {
		t.Fatalf("pool not empty: %#v", ProxyPoolStatus())
	}
	if err := RemoveProxy("http://missing.example"); err == nil {
		t.Fatal("expected missing proxy error")
	}
}

func TestDirectTransportConnectionPoolSettings(t *testing.T) {
	c := directClients()
	tr, ok := c.HTTP.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("unexpected transport type %T", c.HTTP.Transport)
	}
	if tr.MaxIdleConnsPerHost != 32 {
		t.Fatalf("MaxIdleConnsPerHost=%d, want 32", tr.MaxIdleConnsPerHost)
	}
	if tr.MaxIdleConns != 100 {
		t.Fatalf("MaxIdleConns=%d, want 100", tr.MaxIdleConns)
	}
	if c.HTTP.Timeout != 0 {
		t.Fatalf("shared streaming client must keep an open-ended timeout, got %v", c.HTTP.Timeout)
	}
}

func TestWebSocketDialerReadsFramesLargerThanReadBuffer(t *testing.T) {
	c := directClients()
	if c.WebSocket.ReadBufferSize != 64*1024 {
		t.Fatalf("ReadBufferSize=%d, want 65536", c.WebSocket.ReadBufferSize)
	}
	payload := make([]byte, 512*1024)
	for i := range payload {
		payload[i] = byte('a' + i%26)
	}
	up := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		_ = conn.WriteMessage(websocket.TextMessage, payload)
	}))
	defer srv.Close()

	dialer := *c.WebSocket
	conn, _, err := dialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_, msg, err := conn.ReadMessage()
	if err != nil {
		t.Fatalf("read large frame: %v", err)
	}
	if len(msg) != len(payload) || !bytes.Equal(msg, payload) {
		t.Fatalf("large frame truncated: got %d bytes want %d", len(msg), len(payload))
	}
}

func TestUploadHTTPClientHasTimeoutAndSharedTransport(t *testing.T) {
	u := UploadHTTPClient()
	if u.Timeout <= 0 {
		t.Fatalf("upload client timeout=%v, want a deadline", u.Timeout)
	}
	if u.Timeout != UploadClientTimeout {
		t.Fatalf("upload client timeout=%v, want %v", u.Timeout, UploadClientTimeout)
	}
	if u.Transport == nil {
		t.Fatal("upload client must reuse the configured transport")
	}
	if HTTPClient().Timeout != 0 {
		t.Fatalf("streaming client gained a fixed timeout: %v", HTTPClient().Timeout)
	}
}
