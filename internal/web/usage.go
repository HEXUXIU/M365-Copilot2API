package web

import (
	"bufio"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

type UsageRecord struct {
	Time         time.Time `json:"time"`
	APIKeyPrefix string    `json:"api_key_prefix"`
	AccountEmail string    `json:"account_email"`
	Model        string    `json:"model"`
	Endpoint     string    `json:"endpoint"`
	Stream       bool      `json:"stream"`
	InputTokens  int64     `json:"input_tokens"`
	OutputTokens int64     `json:"output_tokens"`
	CacheTokens  int64     `json:"cache_tokens"`
	DurationMs   int64     `json:"duration_ms"`
	Status       int       `json:"status"`
}

const (
	maxUsageRecords = 10000

	// usageLogBackups is how many rotated usage.jsonl.N files are kept.
	usageLogBackups = 5
)

// maxUsageLogBytes is the size at which usage.jsonl is rotated. It is a var so
// tests can exercise rotation without writing megabytes.
var maxUsageLogBytes int64 = 8 << 20

type usageLog struct {
	mu      sync.Mutex
	Path    string
	records []UsageRecord
	pending []UsageRecord
	persist *persistStore
}

var globalUsage = &usageLog{}

func openUsageLog() *usageLog {
	p := strings.TrimSpace(os.Getenv("M365_USAGE_LOG"))
	if p == "" {
		dir := strings.TrimSpace(os.Getenv("M365_DATA_DIR"))
		if dir == "" {
			h, _ := os.UserHomeDir()
			dir = filepath.Join(h, ".config", "m365-copilot2api")
		}
		p = filepath.Join(dir, "usage.jsonl")
	}
	s := &usageLog{Path: p}
	s.persist = &persistStore{flush: s.flush}
	if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
		log.Printf("[usage] MkdirAll failed: %v", err)
	}
	s.load()
	return s
}

func (s *usageLog) load() {
	var newestFirst [][]UsageRecord
	need := maxUsageRecords
	for _, p := range s.logPathsNewestFirst() {
		if need <= 0 {
			break
		}
		recs := readUsageFile(p)
		if len(recs) == 0 {
			continue
		}
		if len(recs) > need {
			recs = recs[len(recs)-need:]
		}
		newestFirst = append(newestFirst, recs)
		need -= len(recs)
	}
	for i := len(newestFirst) - 1; i >= 0; i-- {
		s.records = append(s.records, newestFirst[i]...)
	}
	s.trim()
}

func (s *usageLog) logPathsNewestFirst() []string {
	paths := []string{s.Path}
	for i := 1; i <= usageLogBackups; i++ {
		paths = append(paths, s.rotatedPath(i))
	}
	return paths
}

func (s *usageLog) rotatedPath(i int) string {
	return fmt.Sprintf("%s.%d", s.Path, i)
}

func readUsageFile(path string) []UsageRecord {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	var recs []UsageRecord
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		var rec UsageRecord
		if json.Unmarshal(scanner.Bytes(), &rec) == nil {
			rec.APIKeyPrefix = maskAPIKeyPrefix(rec.APIKeyPrefix)
			recs = append(recs, rec)
		}
	}
	return recs
}

func (s *usageLog) trim() {
	if len(s.records) > maxUsageRecords {
		s.records = s.records[len(s.records)-maxUsageRecords:]
	}
}

func maskAPIKeyPrefix(key string) string {
	key = strings.TrimSpace(key)
	if key == "" {
		return ""
	}
	// Preserve prefixes produced by older Bearer extraction and this helper.
	if key == "***" || (len(key) == 11 && strings.HasSuffix(key, "...")) || (len(key) == 4 && strings.HasSuffix(key, "***")) {
		return key
	}
	if len(key) <= 8 {
		if len(key) == 1 {
			return "***"
		}
		return key[:1] + "***"
	}
	return key[:8] + "..."
}

func (s *usageLog) record(rec UsageRecord) {
	rec.APIKeyPrefix = maskAPIKeyPrefix(rec.APIKeyPrefix)
	s.mu.Lock()
	s.records = append(s.records, rec)
	s.trim()
	s.pending = append(s.pending, rec)
	s.mu.Unlock()
	s.persist.markDirty()
}

// flush 批量追加本次累积的记录，锁外写盘。
func (s *usageLog) flush() error {
	s.mu.Lock()
	pending := s.pending
	s.pending = nil
	s.mu.Unlock()
	if len(pending) == 0 {
		return nil
	}
	var buf []byte
	for _, rec := range pending {
		if b, err := json.Marshal(rec); err == nil {
			buf = append(buf, b...)
			buf = append(buf, '\n')
		}
	}
	s.rotateIfNeeded(int64(len(buf)))
	f, err := os.OpenFile(s.Path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.Write(buf)
	if err != nil {
		s.mu.Lock()
		s.pending = append(pending, s.pending...)
		s.mu.Unlock()
		return err
	}
	return f.Sync()
}

// rotateIfNeeded shifts usage.jsonl to usage.jsonl.N once the next append would
// push it past maxUsageLogBytes, keeping at most usageLogBackups rotated files.
func (s *usageLog) rotateIfNeeded(incoming int64) {
	fi, err := os.Stat(s.Path)
	if err != nil || fi.Size()+incoming <= maxUsageLogBytes {
		return
	}
	_ = os.Remove(s.rotatedPath(usageLogBackups))
	for i := usageLogBackups - 1; i >= 1; i-- {
		_ = os.Rename(s.rotatedPath(i), s.rotatedPath(i+1))
	}
	_ = os.Rename(s.Path, s.rotatedPath(1))
}

// trendGranularity picks the bucket size for the trend chart: daily for
// multi-day ranges, hourly for a 24h range, and per-minute when that window
// holds less than an hour of data — so the chart never collapses to a single bar
// (or none) for short histories. It returns the label layout and bucket width
// (0 meaning "no truncation").
func trendGranularity(days int, recs []UsageRecord, cutoff time.Time) (string, time.Duration) {
	if days > 1 {
		return "01-02", 0
	}
	var minT, maxT time.Time
	for _, rec := range recs {
		if rec.Time.Before(cutoff) {
			continue
		}
		if minT.IsZero() || rec.Time.Before(minT) {
			minT = rec.Time
		}
		if rec.Time.After(maxT) {
			maxT = rec.Time
		}
	}
	if !minT.IsZero() && maxT.Sub(minT) < time.Hour {
		return "15:04", time.Minute
	}
	return "15:04", time.Hour
}

// trendBucketer labels a timestamp for its trend bucket. Buckets are cut on
// local calendar boundaries rather than with time.Truncate, which rounds against
// the Unix epoch and therefore lands on the wrong clock boundary in zones with a
// fractional UTC offset (e.g. UTC+05:30).
func trendBucketer(layout string, width time.Duration, loc *time.Location) func(time.Time) string {
	return func(t time.Time) string {
		lt := t.In(loc)
		switch width {
		case time.Hour:
			return time.Date(lt.Year(), lt.Month(), lt.Day(), lt.Hour(), 0, 0, 0, loc).Format(layout)
		case time.Minute:
			return time.Date(lt.Year(), lt.Month(), lt.Day(), lt.Hour(), lt.Minute(), 0, 0, loc).Format(layout)
		}
		return lt.Format(layout)
	}
}

func (s *usageLog) snapshot(days int) map[string]any {
	cutoff := time.Now().AddDate(0, 0, -days)
	s.mu.Lock()
	recs := make([]UsageRecord, 0, len(s.records))
	for _, rec := range s.records {
		if !rec.Time.Before(cutoff) {
			recs = append(recs, rec)
		}
	}
	s.mu.Unlock()

	loc := time.Now().Location()
	nowLocal := time.Now().In(loc)
	today := time.Date(nowLocal.Year(), nowLocal.Month(), nowLocal.Day(), 0, 0, 0, 0, loc)
	dayAgo := time.Now().Add(-24 * time.Hour)

	var (
		requests, in, out, cache, durationMs int64
		todayReq, todayTok                   int64
		h24Req, h24Tok                       int64
	)
	keyCounts := map[string]*usageCountStat{}
	modelCounts := map[string]*usageCountStat{}
	endpointCounts := map[string]*usageCountStat{}
	trendMap := map[string]*usageTrendPoint{}

	trendFmt, trendTruncate := trendGranularity(days, recs, cutoff)
	bucketKey := trendBucketer(trendFmt, trendTruncate, loc)

	for _, rec := range recs {
		if rec.Time.Before(cutoff) {
			continue
		}
		requests++
		reqTok := rec.InputTokens + rec.OutputTokens + rec.CacheTokens
		in += rec.InputTokens
		out += rec.OutputTokens
		cache += rec.CacheTokens
		durationMs += rec.DurationMs
		if !rec.Time.Before(today) {
			todayReq++
			todayTok += reqTok
		}
		if rec.Time.After(dayAgo) {
			h24Req++
			h24Tok += reqTok
		}
		key := rec.APIKeyPrefix
		ks, ok := keyCounts[key]
		if !ok {
			ks = &usageCountStat{}
			keyCounts[key] = ks
		}
		ks.Requests++
		ks.Tokens += reqTok
		if mc, ok := modelCounts[rec.Model]; ok {
			mc.Requests++
			mc.Tokens += reqTok
		} else {
			modelCounts[rec.Model] = &usageCountStat{Requests: 1, Tokens: reqTok}
		}
		if ec, ok := endpointCounts[rec.Endpoint]; ok {
			ec.Requests++
			ec.Tokens += reqTok
		} else {
			endpointCounts[rec.Endpoint] = &usageCountStat{Requests: 1, Tokens: reqTok}
		}
		date := bucketKey(rec.Time)
		if tp, ok := trendMap[date]; ok {
			tp.Requests++
			tp.Tokens += reqTok
		} else {
			trendMap[date] = &usageTrendPoint{Date: date, Requests: 1, Tokens: reqTok}
		}
	}

	avgMs := int64(0)
	if requests > 0 {
		avgMs = durationMs / requests
	}

	model := make([]map[string]any, 0, len(modelCounts))
	for name, c := range modelCounts {
		model = append(model, map[string]any{"name": name, "requests": c.Requests, "tokens": c.Tokens})
	}
	sort.Slice(model, func(i, j int) bool { return model[i]["tokens"].(int64) > model[j]["tokens"].(int64) })

	ep := make([]map[string]any, 0, len(endpointCounts))
	for k, c := range endpointCounts {
		ep = append(ep, map[string]any{"endpoint": k, "requests": c.Requests, "tokens": c.Tokens})
	}
	sort.Slice(ep, func(i, j int) bool { return ep[i]["tokens"].(int64) > ep[j]["tokens"].(int64) })

	keys := make([]map[string]any, 0, len(keyCounts))
	for k, c := range keyCounts {
		keys = append(keys, map[string]any{"api_key_prefix": k, "requests": c.Requests, "tokens": c.Tokens})
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i]["requests"].(int64) > keys[j]["requests"].(int64) })

	trend := make([]map[string]any, 0, len(trendMap))
	for _, t := range trendMap {
		trend = append(trend, map[string]any{"date": t.Date, "requests": t.Requests, "tokens": t.Tokens})
	}
	sort.Slice(trend, func(i, j int) bool { return trend[i]["date"].(string) < trend[j]["date"].(string) })

	return map[string]any{
		"summary": map[string]any{
			"requests":         requests,
			"tokens":           in + out + cache,
			"input":            in,
			"output":           out,
			"cache":            cache,
			"avg_ms":           avgMs,
			"today_requests":   todayReq,
			"today_tokens":     todayTok,
			"last24h_requests": h24Req,
			"last24h_tokens":   h24Tok,
		},
		"models":    model,
		"endpoints": ep,
		"keys":      keys,
		"trend":     trend,
	}
}

func (s *usageLog) logs(limit, offset int) map[string]any {
	s.mu.Lock()
	total := len(s.records)
	if offset > total {
		offset = total
	}
	start := total - offset - limit
	if start < 0 {
		start = 0
	}
	end := total - offset
	if end < 0 {
		end = 0
	}
	var out []UsageRecord
	if start < end {
		out = append(make([]UsageRecord, 0, end-start), s.records[start:end]...)
	}
	s.mu.Unlock()

	if start >= end {
		return map[string]any{"logs": []UsageRecord{}, "total": total}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Time.After(out[j].Time) })
	return map[string]any{"logs": out, "total": total}
}

type usageCountStat struct {
	Requests int64
	Tokens   int64
}

type usageTrendPoint struct {
	Date     string `json:"date"`
	Requests int64  `json:"requests"`
	Tokens   int64  `json:"tokens"`
}
