package web

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
)

type debugRecord struct {
	ID           string    `json:"id"`
	At           time.Time `json:"at"`
	Path         string    `json:"path"`
	Method       string    `json:"method"`
	Status       int       `json:"status"`
	Level        string    `json:"level"`
	DurationMS   int64     `json:"durationMs"`
	InputTokens  *int      `json:"inputTokens"`
	OutputTokens *int      `json:"outputTokens"`
	TokenSource  string    `json:"tokenSource"`
	CacheHit     *bool     `json:"cacheHit"`
	CacheSource  string    `json:"cacheSource"`
	Client       any       `json:"client"`
	Upstream     any       `json:"upstream"`
	Gateway      any       `json:"gateway"`
}
type debugEntry struct {
	rec  debugRecord
	size int
}

type debugStore struct {
	mu      sync.RWMutex
	entries []debugEntry
	bytes   int
	path    string

	writerOnce sync.Once
	closeOnce  sync.Once
	queueMu    sync.Mutex
	queue      chan []byte
	done       chan struct{}
	closed     bool
	dropped    atomic.Uint64
}

func openDebugStore() *debugStore {
	p := strings.TrimSpace(os.Getenv("M365_DEBUG_LOG"))
	if p == "" {
		p = "debug-logs.jsonl"
	}
	return &debugStore{path: p}
}

var sensitiveKeys = map[string]bool{
	"api_key": true, "apikey": true, "accesstoken": true, "authorization": true,
	"access_token": true, "refreshtoken": true, "refresh_token": true,
	"clientsecret": true, "client_secret": true, "password": true, "current_password": true,
	"new_password": true, "token": true, "bearer": true, "session_key": true,
	"secret": true, "next_token": true, "pkce_verifier": true, "code_verifier": true,
	"sessionkey": true, "nexttoken": true, "pkceverifier": true, "codeverifier": true,
	"currentpassword": true, "newpassword": true,
}

func redactBody(b []byte) any {
	var v any
	if json.Unmarshal(b, &v) != nil {
		return string(b)
	}
	redactValue(v)
	return v
}

func redactValue(v any) {
	switch x := v.(type) {
	case map[string]any:
		for k, val := range x {
			if sensitiveKeys[strings.ToLower(k)] {
				if _, isNested := val.(map[string]any); isNested {
					redactValue(val)
				} else {
					x[k] = "[redacted]"
				}
			} else {
				redactValue(val)
			}
		}
	case []any:
		for _, e := range x {
			redactValue(e)
		}
	}
}
func debugLevel(status int) string {
	if status >= 500 {
		return "error"
	}
	if status >= 400 {
		return "warn"
	}
	return "info"
}
func debugLevelRank(level string) int {
	switch strings.ToLower(strings.TrimSpace(level)) {
	case "debug":
		return 0
	case "info":
		return 1
	case "warn":
		return 2
	case "error":
		return 3
	case "silent":
		return 4
	}
	return 1
}

// currentLogLevelRank reports the runtime level. It is initialized from the
// environment but updated whenever the admin UI saves settings, so the level is
// no longer frozen at process start.
func currentLogLevelRank() int {
	logLevelMu.RLock()
	defer logLevelMu.RUnlock()
	return configuredLogLevel
}

func setLogLevelRank(rank int) {
	logLevelMu.Lock()
	configuredLogLevel = rank
	logLevelMu.Unlock()
}

func setLogLevel(level string) {
	setLogLevelRank(debugLevelRank(level))
}

const (
	maxDebugRecords     = 500
	maxDebugStoreBytes  = 32 << 20
	debugWriteQueueSize = 512
	debugWriteBatch     = 64
	debugFlushInterval  = 250 * time.Millisecond
)

func (d *debugStore) add(r debugRecord) {
	configured := currentLogLevelRank()
	if configured >= debugLevelRank("silent") || debugLevelRank(r.Level) < configured {
		return
	}
	d.appendRecord(r)
}

// appendRecord retains the record in memory under a combined record-count and
// byte budget, then hands the serialized line to a background writer. No file
// I/O happens while the store lock is held.
func (d *debugStore) appendRecord(r debugRecord) {
	line, err := json.Marshal(r)
	if err != nil {
		return
	}
	size := len(line) + 1
	d.mu.Lock()
	if size <= maxDebugStoreBytes {
		d.entries = append(d.entries, debugEntry{rec: r, size: size})
		d.bytes += size
		for len(d.entries) > maxDebugRecords || (d.bytes > maxDebugStoreBytes && len(d.entries) > 0) {
			d.bytes -= d.entries[0].size
			d.entries[0] = debugEntry{}
			d.entries = d.entries[1:]
		}
		if len(d.entries) == 0 {
			d.entries = nil
		}
	}
	d.mu.Unlock()
	d.enqueue(append(line, '\n'))
}

func (d *debugStore) enqueue(line []byte) {
	d.writerOnce.Do(func() {
		d.queue = make(chan []byte, debugWriteQueueSize)
		d.done = make(chan struct{})
		go d.writeLoop(d.queue)
	})
	d.queueMu.Lock()
	defer d.queueMu.Unlock()
	if d.closed {
		return
	}
	select {
	case d.queue <- line:
	default:
		n := d.dropped.Add(1)
		if n == 1 || n%1000 == 0 {
			log.Printf("[debug-log] writer queue full; dropped=%d lines", n)
		}
	}
}

func (d *debugStore) writeLoop(queue chan []byte) {
	defer close(d.done)
	ticker := time.NewTicker(debugFlushInterval)
	defer ticker.Stop()
	batch := make([][]byte, 0, debugWriteBatch)
	flush := func() {
		if len(batch) == 0 {
			return
		}
		d.writeBatch(batch)
		batch = batch[:0]
	}
	for {
		select {
		case line, ok := <-queue:
			if !ok {
				flush()
				return
			}
			batch = append(batch, line)
			if len(batch) >= debugWriteBatch {
				flush()
			}
		case <-ticker.C:
			flush()
		}
	}
}

func (d *debugStore) writeBatch(lines [][]byte) {
	f, err := os.OpenFile(d.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return
	}
	defer f.Close()
	w := bufio.NewWriter(f)
	for _, line := range lines {
		_, _ = w.Write(line)
	}
	_ = w.Flush()
}

func (d *debugStore) close() {
	d.writerOnce.Do(func() {
		d.queue = make(chan []byte, debugWriteQueueSize)
		d.done = make(chan struct{})
		go d.writeLoop(d.queue)
	})
	d.closeOnce.Do(func() {
		d.queueMu.Lock()
		d.closed = true
		close(d.queue)
		d.queueMu.Unlock()
		<-d.done
	})
}

func (d *debugStore) droppedCount() uint64 {
	return d.dropped.Load()
}

func (d *debugStore) list() []debugRecord {
	d.mu.RLock()
	defer d.mu.RUnlock()
	o := make([]debugRecord, 0, len(d.entries))
	for i := len(d.entries) - 1; i >= 0; i-- {
		o = append(o, d.entries[i].rec)
	}
	return o
}
func (d *debugStore) get(id string) (debugRecord, bool) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	for _, e := range d.entries {
		if e.rec.ID == id {
			return e.rec, true
		}
	}
	return debugRecord{}, false
}

const (
	maxDebugCaptureBytes = 256 << 10
	// Keep debug snapshots bounded without truncating the request forwarded to
	// the actual handler. Images and audio data URLs commonly exceed 256 KiB.
	maxDebugRequestBytes = 10 << 20
)

type limitedBuffer struct {
	bytes.Buffer
	truncated bool
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if b.Len() >= maxDebugCaptureBytes {
		b.truncated = true
		return len(p), nil
	}
	if len(p) > maxDebugCaptureBytes-b.Len() {
		_, _ = b.Buffer.Write(p[:maxDebugCaptureBytes-b.Len()])
		b.truncated = true
		return len(p), nil
	}
	return b.Buffer.Write(p)
}

type captureWriter struct {
	http.ResponseWriter
	status int
	body   limitedBuffer
}

func (c *captureWriter) WriteHeader(s int) { c.status = s; c.ResponseWriter.WriteHeader(s) }
func (c *captureWriter) Flush() {
	if c.status == 0 {
		c.status = 200
	}
	if f, ok := c.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}
func (c *captureWriter) Header() http.Header { return c.ResponseWriter.Header() }
func (c *captureWriter) Write(b []byte) (int, error) {
	if c.status == 0 {
		c.status = 200
	}
	c.body.Write(b)
	return c.ResponseWriter.Write(b)
}
func (s *Server) debugMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/v1/") {
			next.ServeHTTP(w, r)
			return
		}
		if currentLogLevelRank() > debugLevelRank("debug") {
			next.ServeHTTP(w, r)
			return
		}
		var in []byte
		if r.Body != nil && r.ContentLength > 0 && r.ContentLength < maxDebugCaptureBytes {
			in, _ = io.ReadAll(io.LimitReader(r.Body, maxDebugCaptureBytes))
			r.Body = io.NopCloser(io.MultiReader(bytes.NewReader(in), r.Body))
		}
		cw := &captureWriter{ResponseWriter: w}
		start := time.Now()
		next.ServeHTTP(cw, r)
		out := cw.body.Bytes()
		rec := debugRecord{ID: "dbg_" + uuid.NewString(), At: start, Level: debugLevel(cw.status), Path: r.URL.Path, Method: r.Method, Status: cw.status, DurationMS: time.Since(start).Milliseconds(), TokenSource: "unavailable_from_chathub", CacheSource: "not_reported_by_upstream", Client: redactBody(in), Gateway: redactBody(out), Upstream: map[string]any{"captured": false, "reason": "ChatHub transport tracing not yet attached to request context"}}
		s.debug.add(rec)
	})
}
func (s *Server) debugList(w http.ResponseWriter, r *http.Request) {
	jsonOut(w, map[string]any{"records": s.debug.list()})
}
func (s *Server) debugDetail(w http.ResponseWriter, r *http.Request) {
	if x, ok := s.debug.get(r.URL.Query().Get("id")); ok {
		jsonOut(w, x)
		return
	}
	writeOpenAIError(w, http.StatusNotFound, "not_found", "not found")
}
