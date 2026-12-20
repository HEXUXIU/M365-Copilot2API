package web

import (
	"testing"
	"time"
)

func resetResponseSweep() {
	responseSweepMu.Lock()
	lastResponseSweep = time.Time{}
	responseSweepMu.Unlock()
}

func TestSweepResponseBucketsRemovesExpiredKeys(t *testing.T) {
	resetResponseSweep()
	now := time.Now()
	s := &Server{responseMessages: map[string]map[string]*RespNode{
		"tenant-a\x00sess": {
			"resp_old": {At: now.Add(-2 * time.Hour)},
		},
		"tenant-b\x00sess": {
			"resp_live": {At: now.Add(-time.Minute)},
		},
	}}

	s.sweepResponseBuckets(now)

	if _, ok := s.responseMessages["tenant-a\x00sess"]; ok {
		t.Fatal("expired bucket key was not removed from the outer map")
	}
	bucket, ok := s.responseMessages["tenant-b\x00sess"]
	if !ok || bucket["resp_live"] == nil {
		t.Fatal("active session history was deleted")
	}
}

func TestSweepResponseBucketsKeepsPartiallyLiveBucket(t *testing.T) {
	resetResponseSweep()
	now := time.Now()
	s := &Server{responseMessages: map[string]map[string]*RespNode{
		"tenant-a\x00sess": {
			"resp_old":  {At: now.Add(-3 * time.Hour)},
			"resp_live": {At: now},
		},
	}}

	s.sweepResponseBuckets(now)

	bucket, ok := s.responseMessages["tenant-a\x00sess"]
	if !ok {
		t.Fatal("bucket with a live entry was removed")
	}
	if _, ok := bucket["resp_old"]; ok {
		t.Fatal("expired entry survived the sweep")
	}
	if bucket["resp_live"] == nil {
		t.Fatal("live entry was deleted")
	}
}

func TestSweepResponseBucketsThrottled(t *testing.T) {
	resetResponseSweep()
	now := time.Now()
	s := &Server{responseMessages: map[string]map[string]*RespNode{
		"tenant-a\x00sess": {"resp_old": {At: now.Add(-2 * time.Hour)}},
	}}

	s.sweepResponseBuckets(now)
	s.responseMessages["tenant-c\x00sess"] = map[string]*RespNode{"resp_old": {At: now.Add(-2 * time.Hour)}}
	s.sweepResponseBuckets(now.Add(time.Second))

	if _, ok := s.responseMessages["tenant-c\x00sess"]; !ok {
		t.Fatal("sweep ran more often than the throttle interval")
	}
}
