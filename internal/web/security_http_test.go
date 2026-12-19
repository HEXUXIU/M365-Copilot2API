package web

import (
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
)

func firstWebAppAsset(t *testing.T) string {
	t.Helper()
	w := httptest.NewRecorder()
	(&Server{}).serveWebApp(w, httptest.NewRequest(http.MethodGet, "/webapp/index.html", nil))
	re := regexp.MustCompile(`/webapp/assets/[^"']+\.js`)
	asset := re.FindString(w.Body.String())
	if asset == "" {
		t.Fatalf("SPA shell referenced no js asset: %q", w.Body.String())
	}
	return asset
}

func TestStaticAssetGzipWhenAccepted(t *testing.T) {
	asset := firstWebAppAsset(t)
	r := httptest.NewRequest(http.MethodGet, asset, nil)
	r.Header.Set("Accept-Encoding", "gzip, deflate, br")
	w := httptest.NewRecorder()
	(&Server{}).serveWebApp(w, r)

	if got := w.Header().Get("Content-Encoding"); got != "gzip" {
		t.Fatalf("Content-Encoding=%q, want gzip", got)
	}
	if !strings.Contains(w.Header().Get("Vary"), "Accept-Encoding") {
		t.Fatalf("Vary=%q, want Accept-Encoding", w.Header().Get("Vary"))
	}
	if w.Header().Get("Content-Length") != "" {
		t.Fatalf("Content-Length must not describe the gzip body, got %q", w.Header().Get("Content-Length"))
	}
	zr, err := gzip.NewReader(w.Body)
	if err != nil {
		t.Fatalf("body is not gzip: %v", err)
	}
	plain, err := io.ReadAll(zr)
	if err != nil {
		t.Fatalf("gunzip: %v", err)
	}
	if len(plain) == 0 {
		t.Fatal("decompressed asset is empty")
	}
	if len(plain) <= len(w.Body.Bytes()) {
		t.Fatalf("gzip did not shrink the asset: %d -> %d", len(plain), len(w.Body.Bytes()))
	}
}

func TestStaticAssetNotGzippedWithoutAcceptEncoding(t *testing.T) {
	asset := firstWebAppAsset(t)
	w := httptest.NewRecorder()
	(&Server{}).serveWebApp(w, httptest.NewRequest(http.MethodGet, asset, nil))

	if got := w.Header().Get("Content-Encoding"); got != "" {
		t.Fatalf("Content-Encoding=%q, want none", got)
	}
	if !strings.Contains(w.Header().Get("Vary"), "Accept-Encoding") {
		t.Fatalf("Vary=%q, want Accept-Encoding", w.Header().Get("Vary"))
	}
	if w.Code != http.StatusOK || w.Body.Len() == 0 {
		t.Fatalf("status=%d body=%d", w.Code, w.Body.Len())
	}
}

func TestStaticAssetGzipDisabledByQZero(t *testing.T) {
	asset := firstWebAppAsset(t)
	r := httptest.NewRequest(http.MethodGet, asset, nil)
	r.Header.Set("Accept-Encoding", "gzip;q=0")
	w := httptest.NewRecorder()
	(&Server{}).serveWebApp(w, r)
	if got := w.Header().Get("Content-Encoding"); got != "" {
		t.Fatalf("Content-Encoding=%q, want none for gzip;q=0", got)
	}
}

func TestStaticAssetRangeRequestStaysUncompressed(t *testing.T) {
	asset := firstWebAppAsset(t)
	r := httptest.NewRequest(http.MethodGet, asset, nil)
	r.Header.Set("Accept-Encoding", "gzip")
	r.Header.Set("Range", "bytes=0-9")
	w := httptest.NewRecorder()
	(&Server{}).serveWebApp(w, r)

	if w.Code != http.StatusPartialContent {
		t.Fatalf("status=%d, want 206", w.Code)
	}
	if got := w.Header().Get("Content-Encoding"); got != "" {
		t.Fatalf("Content-Encoding=%q on a range response", got)
	}
	if w.Body.Len() != 10 {
		t.Fatalf("range body=%d bytes, want 10", w.Body.Len())
	}
}

func TestCacheHeadersForShellAndAssets(t *testing.T) {
	s := &Server{}

	w := httptest.NewRecorder()
	s.serveWebApp(w, httptest.NewRequest(http.MethodGet, "/webapp/index.html", nil))
	cc := w.Header().Get("Cache-Control")
	if cc != "no-store" {
		t.Fatalf("index.html Cache-Control=%q, want no-store", cc)
	}
	if strings.Contains(cc, "immutable") {
		t.Fatalf("index.html must not be immutable: %q", cc)
	}

	aw := httptest.NewRecorder()
	s.serveWebApp(aw, httptest.NewRequest(http.MethodGet, firstWebAppAsset(t), nil))
	acc := aw.Header().Get("Cache-Control")
	if !strings.Contains(acc, "immutable") || !strings.Contains(acc, "max-age=31536000") {
		t.Fatalf("asset Cache-Control=%q, want immutable with long max-age", acc)
	}

	// The root SPA shell must stay uncached so a redeploy is picked up.
	rw := httptest.NewRecorder()
	s.Routes().ServeHTTP(rw, httptest.NewRequest(http.MethodGet, "/", nil))
	if got := rw.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("root Cache-Control=%q, want no-store", got)
	}
}

func TestRootShellGzipWhenAccepted(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.Header.Set("Accept-Encoding", "gzip")
	w := httptest.NewRecorder()
	(&Server{}).Routes().ServeHTTP(w, r)
	if got := w.Header().Get("Content-Encoding"); got != "gzip" {
		t.Fatalf("root Content-Encoding=%q, want gzip", got)
	}
	zr, err := gzip.NewReader(w.Body)
	if err != nil {
		t.Fatalf("root body is not gzip: %v", err)
	}
	plain, err := io.ReadAll(zr)
	if err != nil {
		t.Fatalf("gunzip root: %v", err)
	}
	if !strings.Contains(string(plain), "root") {
		t.Fatalf("decompressed shell missing #root: %q", string(plain))
	}
}
