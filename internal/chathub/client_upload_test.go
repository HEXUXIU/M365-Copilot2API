package chathub

import (
	"context"
	"io"
	"math/rand"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

type captureRoundTripper struct {
	bodies  []string
	lengths []int64
	types   []string
	reply   string
}

func (c *captureRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) {
	b, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, err
	}
	c.bodies = append(c.bodies, string(b))
	c.lengths = append(c.lengths, r.ContentLength)
	c.types = append(c.types, r.Header.Get("Content-Type"))
	return &http.Response{
		StatusCode: http.StatusOK,
		Status:     "200 OK",
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(c.reply)),
		Request:    r,
	}, nil
}

func TestQueryEscapedLenMatchesQueryEscape(t *testing.T) {
	for i := 0; i < 256; i++ {
		s := string([]byte{byte(i)})
		if got, want := queryEscapedLen(s), len(url.QueryEscape(s)); got != want {
			t.Fatalf("queryEscapedLen(%q) = %d, want %d", s, got, want)
		}
	}
	rng := rand.New(rand.NewSource(1))
	for n := 0; n < 200; n++ {
		b := make([]byte, rng.Intn(64))
		for i := range b {
			b[i] = byte(rng.Intn(256))
		}
		s := string(b)
		if got, want := queryEscapedLen(s), len(url.QueryEscape(s)); got != want {
			t.Fatalf("queryEscapedLen(%q) = %d, want %d", s, got, want)
		}
	}
	for _, s := range []string{"", "a", "aB+/=", "data:image/png;base64,", " ", "+", "%", "&", "=", "~-_."} {
		if got, want := queryEscapedLen(s), len(url.QueryEscape(s)); got != want {
			t.Fatalf("queryEscapedLen(%q) = %d, want %d", s, got, want)
		}
	}
}

func TestQueryEscapeReaderMatchesQueryEscape(t *testing.T) {
	var all []byte
	for i := 0; i < 256; i++ {
		all = append(all, byte(i))
	}
	payloads := []string{
		"data:image/png;base64," + strings.Repeat("aB+/=xY", 9000),
		string(all),
		strings.Repeat(string(all), 300),
		"",
		"a",
	}
	for _, payload := range payloads {
		got, err := io.ReadAll(&queryEscapeReader{s: payload})
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != url.QueryEscape(payload) {
			t.Fatalf("streamed escape differs for %d-byte payload: got %d bytes, want %d", len(payload), len(got), len(url.QueryEscape(payload)))
		}
	}
}

func TestUploadAttachmentsBodyMatchesFormEncode(t *testing.T) {
	rt := &captureRoundTripper{reply: `{"docId":"doc-1","fileName":"a.png","fileType":"png","result":{"value":"Success"}}`}
	c := &Client{HTTPHeader: http.Header{}, HTTPClient: &http.Client{Transport: rt}}
	atts := []Attachment{
		{Type: "image", URL: "data:image/png;base64," + strings.Repeat("aB+/", 20000)},
		{Type: "image", URL: "data:image/jpeg;base64,Zm9vYmFy"},
		{Type: "text", URL: "https://example.com/not-an-image"},
	}
	conversationID := "conv id&weird=1"
	if err := c.uploadAttachments(context.Background(), Account{AccessToken: "tok"}, conversationID, atts); err != nil {
		t.Fatal(err)
	}
	if len(rt.bodies) != 2 {
		t.Fatalf("got %d uploads, want 2", len(rt.bodies))
	}
	for i := 0; i < 2; i++ {
		want := url.Values{}
		want.Set("scenario", "UploadImage")
		want.Set("conversationId", conversationID)
		want.Set("FileBase64", atts[i].URL)
		want.Add("optionsSets", "cwcgptvsan")
		want.Add("optionsSets", "flux_v3_gptv_enable_upload_multi_image_in_turn_wo_ch")
		encoded := want.Encode()
		if rt.bodies[i] != encoded {
			t.Fatalf("attachment %d body mismatch:\n got %d bytes\nwant %d bytes", i, len(rt.bodies[i]), len(encoded))
		}
		if rt.lengths[i] != int64(len(encoded)) {
			t.Fatalf("attachment %d ContentLength = %d, want %d", i, rt.lengths[i], len(encoded))
		}
		if rt.types[i] != "application/x-www-form-urlencoded" {
			t.Fatalf("attachment %d content type = %q", i, rt.types[i])
		}
	}
	if atts[0].DocID != "doc-1" || atts[1].DocID != "doc-1" {
		t.Fatalf("docIDs not assigned: %+v", atts)
	}
	if atts[0].FileType != "png" {
		t.Fatalf("fileType = %q", atts[0].FileType)
	}
	if atts[2].DocID != "" {
		t.Fatalf("non-image attachment must be skipped, got %+v", atts[2])
	}
}

func TestUploadAttachmentsRejectsInvalidDataURL(t *testing.T) {
	rt := &captureRoundTripper{reply: `{}`}
	c := &Client{HTTPHeader: http.Header{}, HTTPClient: &http.Client{Transport: rt}}
	for _, tc := range []struct {
		url string
		err string
	}{
		{"data:image/png;base64", "invalid image data URL"},
		{"data:image/png,abc", "image URL is not base64"},
		{"data:image/png;base64,####", "decode image"},
	} {
		atts := []Attachment{{Type: "image", URL: tc.url}}
		err := c.uploadAttachments(context.Background(), Account{AccessToken: "tok"}, "c", atts)
		if err == nil || !strings.Contains(err.Error(), tc.err) {
			t.Fatalf("url %q: got %v, want %q", tc.url, err, tc.err)
		}
	}
	if len(rt.bodies) != 0 {
		t.Fatalf("invalid attachments must not reach upstream, got %d uploads", len(rt.bodies))
	}
}

func TestUploadClientKeepsTransportAndAddsDeadline(t *testing.T) {
	rt := &captureRoundTripper{reply: `{}`}
	c := &Client{HTTPHeader: http.Header{}, HTTPClient: &http.Client{Transport: rt}}
	uc := c.uploadClient()
	if uc.Transport != http.RoundTripper(rt) {
		t.Fatal("upload client must reuse the caller's transport")
	}
	if uc.Timeout != 5*time.Minute {
		t.Fatalf("upload timeout = %v, want 5m", uc.Timeout)
	}
	if got := (&Client{}).uploadClient(); got.Timeout != 5*time.Minute {
		t.Fatalf("default upload client timeout = %v", got.Timeout)
	}
}

func TestUploadAttachmentsHonoursMaxAttachments(t *testing.T) {
	rt := &captureRoundTripper{reply: `{"docId":"d","result":{"value":"Success"}}`}
	c := &Client{HTTPHeader: http.Header{}, HTTPClient: &http.Client{Transport: rt}}
	atts := make([]Attachment, maxAttachments+1)
	for i := range atts {
		atts[i] = Attachment{Type: "image", URL: "data:image/png;base64,Zm9v"}
	}
	err := c.uploadAttachments(context.Background(), Account{AccessToken: "tok"}, "c", atts)
	if err == nil || !strings.Contains(err.Error(), "too many image attachments") {
		t.Fatalf("got %v", err)
	}
	if len(rt.bodies) != maxAttachments {
		t.Fatalf("got %d uploads, want %d", len(rt.bodies), maxAttachments)
	}
}
