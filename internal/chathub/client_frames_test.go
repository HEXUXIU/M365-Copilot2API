package chathub

import (
	"context"
	"sync"
	"testing"

	"github.com/gorilla/websocket"
)

// replyMixed sends several RS-separated frames inside a single WebSocket
// message, with padding whitespace and a ping, so frame splitting, trimming and
// event retention are all exercised.
func replyMixed(conn *websocket.Conn) {
	msg := "  " + `{"type":1,"target":"update","arguments":[{"messages":[{"author":"bot","text":"hi"}]}]}` + rs +
		`{"type":6}` + rs + "\n" +
		`{"type":1,"target":"update","arguments":[{"messages":[{"messageType":"Progress","contentType":"SearchResults","text":"searching","image":{"downloadUrl":"https://cdn.example.com/image/1.png"}}]}]}` + rs +
		`{"type":3}` + rs
	_ = conn.WriteMessage(websocket.TextMessage, []byte(msg))
	drain(conn)
}

func TestChatFrameSplittingAndResultFields(t *testing.T) {
	srv := newWSTestServer(t, func(conn *websocket.Conn, dial int) {
		serveAny(conn, nil, replyMixed)
	})
	c := newTestClient(t, srv)

	res, err := c.Chat(context.Background(), testAccount, Request{Text: "hello"})
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if res.Text != "hi" {
		t.Fatalf("text = %q", res.Text)
	}
	if len(res.Events) != 4 {
		t.Fatalf("got %d events, want 4", len(res.Events))
	}
	wantFrames := []string{
		`{"type":1,"target":"update","arguments":[{"messages":[{"author":"bot","text":"hi"}]}]}`,
		`{"type":6}`,
		`{"type":1,"target":"update","arguments":[{"messages":[{"messageType":"Progress","contentType":"SearchResults","text":"searching","image":{"downloadUrl":"https://cdn.example.com/image/1.png"}}]}]}`,
		`{"type":3}`,
	}
	for i, want := range wantFrames {
		if string(res.Events[i]) != want {
			t.Fatalf("event %d = %q, want %q", i, res.Events[i], want)
		}
	}
	if len(res.NormalizedEvents()) != 4 {
		t.Fatalf("got %d normalized events, want 4", len(res.NormalizedEvents()))
	}
	wantKinds := []string{"update", "ping", "update", "complete"}
	for i, want := range wantKinds {
		if res.NormalizedEvents()[i].Kind != want {
			t.Fatalf("normalized %d kind = %q, want %q", i, res.NormalizedEvents()[i].Kind, want)
		}
	}
	if got := res.ImageURLs(); len(got) != 1 || got[0] != "https://cdn.example.com/image/1.png" {
		t.Fatalf("images = %v", got)
	}
}

func TestResultDerivedViewsAreLazyAndCached(t *testing.T) {
	srv := newWSTestServer(t, func(conn *websocket.Conn, dial int) {
		serveAny(conn, nil, replyMixed)
	})
	c := newTestClient(t, srv)

	res, err := c.Chat(context.Background(), testAccount, Request{Text: "hello"})
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if res.derived.normDone || res.derived.imgDone {
		t.Fatal("derived views must not be computed unless requested")
	}

	normalized := res.NormalizedEvents()
	images := res.ImageURLs()
	if !res.derived.normDone || !res.derived.imgDone {
		t.Fatal("derived views must be computed once requested")
	}
	wantNormalized := NormalizeEvents(res.Events)
	if len(normalized) != len(wantNormalized) {
		t.Fatalf("normalized len = %d, want %d", len(normalized), len(wantNormalized))
	}
	for i := range normalized {
		if normalized[i].Kind != wantNormalized[i].Kind || string(normalized[i].Raw) != string(wantNormalized[i].Raw) {
			t.Fatalf("normalized %d = %+v, want %+v", i, normalized[i], wantNormalized[i])
		}
	}
	wantImages := imageURLs(res.Events)
	if len(images) != len(wantImages) {
		t.Fatalf("images = %v, want %v", images, wantImages)
	}
	for i := range images {
		if images[i] != wantImages[i] {
			t.Fatalf("image %d = %q, want %q", i, images[i], wantImages[i])
		}
	}

	var wg sync.WaitGroup
	got := make([][]Event, 16)
	gotImages := make([][]string, 16)
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			got[i] = res.NormalizedEvents()
			gotImages[i] = res.ImageURLs()
		}(i)
	}
	wg.Wait()
	for i := 0; i < 16; i++ {
		if &got[i][0] != &normalized[0] {
			t.Fatal("concurrent NormalizedEvents recomputed the result")
		}
		if &gotImages[i][0] != &images[0] {
			t.Fatal("concurrent ImageURLs recomputed the result")
		}
	}
}

func TestChatWithEventsStillCarriesRaw(t *testing.T) {
	srv := newWSTestServer(t, func(conn *websocket.Conn, dial int) {
		serveAny(conn, nil, replyMixed)
	})
	c := newTestClient(t, srv)

	var raws []string
	_, err := c.ChatWithEvents(context.Background(), testAccount, Request{Text: "hello"}, func(ev StreamEvent) error {
		if ev.Kind != "text" && ev.Kind != "reasoning" {
			raws = append(raws, string(ev.Raw))
		}
		return nil
	})
	if err != nil {
		t.Fatalf("ChatWithEvents: %v", err)
	}
	if len(raws) != 1 {
		t.Fatalf("got %d non-text events with Raw, want 1: %v", len(raws), raws)
	}
	if raws[0] == "" || raws[0][0] != '{' {
		t.Fatalf("progress event Raw = %q", raws[0])
	}
}
