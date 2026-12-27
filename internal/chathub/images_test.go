package chathub

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"github.com/gorilla/websocket"
	"strings"
	"testing"
)

func TestImageURLs(t *testing.T) {
	raw := []json.RawMessage{
		json.RawMessage(`{"content":{"image":{"downloadUrl":"https://cdn.example.com/image/1.png","thumbnailUrl":"https://cdn.example.com/image/1.png"}},"url":"https://example.com/page"}`),
		json.RawMessage(`{"src":"https://cdn.example.com/image/2.webp"}`),
	}
	got := imageURLs(raw)
	if len(got) != 2 {
		t.Fatalf("got %v", got)
	}
}

func TestImageURLsImageReferenceUrls(t *testing.T) {
	// Captured live from ChatHub image generation progress message
	// (contentGenerationProgressList[0].ImageReferenceUrls).
	raw := []json.RawMessage{json.RawMessage(`{
	  "type": 1,
	  "target": "update",
	  "arguments": [{
	    "messages": [{
	      "text": "Loading image",
	      "contentGenerationProgressList": [{
	        "contentType": "image",
	        "pollUrl": "eyJQb2xsSWQiOiJjZTRjMjYyZiIsIkZpbGVUb2tlbiI6InRva19oZXJlIn0=",
	        "fileToken": "e4dbaf90-17b5-4025-a4a8-5ff377c7849c",
	        "ImageReferenceUrls": [
	          "https://designerapp.officeapps.live.com/designerapp/document.ashx?path=%2Fe0b90f31-23a9-41cb-b556-8eb15d31b16c%2FDallEGeneratedImages%2Fdalle-a7176d65-397f-475f-a470-81da39f348cd0251616132911800150700.png&dcHint=KoreaCentral&speCId=a899c570-5d1e-49e7-b272-9a5ffc47427c&speType=Image&speIdx=0&fileToken=eyJUb2tlblByZWZpeCI6IkFBRC03In0"
	        ]
	      }],
	      "contentType": "GraphicArt",
	      "contentOrigin": "ImageGeneration"
	    }]
	  }]
	}`)}
	got := imageURLs(raw)
	if len(got) != 1 {
		t.Fatalf("got %v", got)
	}
	if !strings.Contains(got[0], "designerapp.officeapps.live.com") {
		t.Fatalf("unexpected url %q", got[0])
	}
}

func TestImageURLsRejectsUnsafe(t *testing.T) {
	raw := []json.RawMessage{json.RawMessage(`{"url":"http://example.com/a.png"}`)}
	if got := imageURLs(raw); len(got) != 0 {
		t.Fatal(got)
	}
}

func TestContainsFold(t *testing.T) {
	cases := []struct {
		in   string
		sub  string
		want bool
	}{
		{`{"URL":1}`, "url", true},
		{`{"ThumbnailUrl":1}`, "url", true},
		{`{"SRC":1}`, "src", true},
		{`{"Value":1}`, "value", true},
		{`{"DATA":1}`, "data", true},
		{`{"text":"hello"}`, "url", false},
		{`{"text":"hello"}`, "src", false},
		{`{"text":"hello"}`, "value", false},
		{`{"text":"hello"}`, "data", false},
		{`{"a":1}`, "url", false},
		{"", "url", false},
		{"ur", "url", false},
		{`{"x":"URL"}`, "url", true},
	}
	for _, c := range cases {
		if got := containsFold([]byte(c.in), c.sub); got != c.want {
			t.Fatalf("containsFold(%q, %q) = %v, want %v", c.in, c.sub, got, c.want)
		}
	}
}

// candidateKeys collects every key imageURLs' walk could act on. The prefilter
// may only skip frames that contain none of them.
func candidateKeys(v any, out *[]string) {
	switch x := v.(type) {
	case []any:
		for _, e := range x {
			candidateKeys(e, out)
		}
	case map[string]any:
		for k, e := range x {
			lk := strings.ToLower(k)
			if lk == "url" || lk == "imageurl" || lk == "thumbnailurl" || lk == "downloadurl" ||
				lk == "src" || lk == "value" || lk == "data" || strings.Contains(lk, "url") {
				*out = append(*out, k)
			}
			candidateKeys(e, out)
		}
	}
}

func TestMayContainImageKeyIsConservative(t *testing.T) {
	frames := []string{
		`{"type":1,"target":"update","arguments":[{"messages":[{"text":"hello world"}]}]}`,
		`{"type":2,"item":{"result":{"message":"done"}}}`,
		`{"type":6}`,
		`{"type":1,"target":"update","arguments":[{"messages":[{"text":"","contentGenerationProgressList":[{"contentType":"image"}]}]}]}`,
		`{"nested":[{"deep":{"deeper":[{"text":"no keys here"}]}}]}`,
		`[{"a":1},{"b":[2,3]}]`,
		`not json at all`,
		`{"url":"https://cdn.example.com/a.png"}`,
		`{"ImageReferenceUrls":["https://cdn.example.com/a.png"]}`,
		`{"SRC":"https://cdn.example.com/a.png"}`,
	}
	for _, f := range frames {
		raw := json.RawMessage(f)
		if mayContainImageKey(raw) {
			continue
		}
		var v any
		if json.Unmarshal(raw, &v) != nil {
			continue
		}
		var keys []string
		candidateKeys(v, &keys)
		if len(keys) != 0 {
			t.Fatalf("prefilter skipped %q but walk would see keys %v", f, keys)
		}
	}
}

func TestImageURLsSkipsFramesWithoutImageKeys(t *testing.T) {
	raw := []json.RawMessage{
		json.RawMessage(`{"type":1,"target":"update","arguments":[{"messages":[{"text":"plain prose only"}]}]}`),
		json.RawMessage(`{"src":"https://cdn.example.com/image/1.png"}`),
	}
	got := imageURLs(raw)
	if len(got) != 1 || got[0] != "https://cdn.example.com/image/1.png" {
		t.Fatalf("got %v", got)
	}
}

func TestIsImageURLDataPrefix(t *testing.T) {
	if isImageURL("data:image/png;base64,####not-base64####") {
		t.Fatal("malformed base64 data URL must be rejected")
	}
	if isImageURL("data:image/png") {
		t.Fatal("data URL without a comma must be rejected without panicking")
	}
	if !isImageURL("data:image/png;base64,aGVsbG8=") {
		t.Fatal("well-formed base64 data URL must count as an image")
	}
	if isImageURL("data:text/plain;base64,aGk=") {
		t.Fatal("non-image data URL must be rejected")
	}
	if isImageURL("http://example.com/a.png") {
		t.Fatal("non-https URL must be rejected")
	}
	if !isImageURL("https://cdn.example.com/a?b=x.png&c=1") {
		t.Fatal("https png URL with a trailing query must be accepted")
	}
}

func TestIsStdBase64PayloadMatchesDecoder(t *testing.T) {
	cases := []string{
		"", "aGVsbG8=", "aGVsbG8", "aGVsbG9=", "a===", "QQ==QQ", "####",
		"aGVs\nbG8=", "Zm9vYmFy", "Zm9vYmFy=", "Zm9vYmF", "a-_b", "aGVsbG8==",
		strings.Repeat("aB+/", 1000) + "QQ==",
	}
	for _, payload := range cases {
		_, err := base64.StdEncoding.DecodeString(payload)
		want := err == nil
		if got := isStdBase64Payload(payload); got != want {
			t.Fatalf("isStdBase64Payload(%q) = %v, decoder says %v", payload, got, want)
		}
	}
}

func TestChatAcceptsImageOnlyCompletion(t *testing.T) {
	const imgURL = "https://designerapp.officeapps.live.com/designerapp/document.ashx?path=%2Ftest%2FDallEGeneratedImages%2Fsample.png&speType=Image"
	srv := newWSTestServer(t, func(conn *websocket.Conn, dial int) {
		serveAny(conn, nil, func(conn *websocket.Conn) {
			msg := `{"type":1,"target":"update","arguments":[{"messages":[{"author":"bot","text":"","contentType":"GraphicArt","contentOrigin":"ImageGeneration","contentGenerationProgressList":[{"contentType":"image","ImageReferenceUrls":["` + imgURL + `"]}]}]}]}` + rs +
				`{"type":2,"item":{"messages":[{"author":"bot","text":""}],"result":{"value":"Success"}}}` + rs +
				`{"type":3}` + rs
			_ = conn.WriteMessage(websocket.TextMessage, []byte(msg))
			drain(conn)
		})
	})
	c := newTestClient(t, srv)

	res, err := c.Chat(context.Background(), testAccount, Request{Text: "Generate an image", Tone: "magic"})
	if err != nil {
		t.Fatalf("Chat returned unexpected error for image-only completion: %v", err)
	}
	got := res.ImageURLs()
	if len(got) != 1 || got[0] != imgURL {
		t.Fatalf("ImageURLs() = %v, want [%s]", got, imgURL)
	}
}
