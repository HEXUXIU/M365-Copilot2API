package web

import (
	"bytes"
	"log"
	"os"
	"strings"
	"testing"
)

func captureLog(t *testing.T, fn func()) string {
	t.Helper()
	var buf bytes.Buffer
	prevWriter := log.Writer()
	prevFlags := log.Flags()
	log.SetOutput(&buf)
	log.SetFlags(0)
	defer func() {
		log.SetOutput(prevWriter)
		log.SetFlags(prevFlags)
	}()
	fn()
	return buf.String()
}

func withLogLevel(t *testing.T, level string) {
	t.Helper()
	prev := currentLogLevelRank()
	setLogLevel(level)
	t.Cleanup(func() { setLogLevelRank(prev) })
}

// The default level must keep per-request timing/trace lines out of the log so
// log volume does not scale with QPS.
func TestTimingLogsSuppressedAtDefaultLevel(t *testing.T) {
	if v := os.Getenv("M365_LOG_LEVEL"); strings.TrimSpace(v) != "" {
		t.Skipf("M365_LOG_LEVEL=%q overrides the default", v)
	}
	withLogLevel(t, "info")
	if got := currentLogLevelRank(); got != debugLevelRank("info") {
		t.Fatalf("default log level = %d, want info (%d)", got, debugLevelRank("info"))
	}
	out := captureLog(t, func() {
		logDebugf("[req-trace] id=%s stage=body_parsed messages=%d", "r1", 3)
		logDebugf("[multimodal-entry] messages=%d", 3)
		logDebugf("[debug] res.Text bytes=%d", 12)
	})
	if out != "" {
		t.Fatalf("default level must not emit timing/trace logs, got %q", out)
	}
}

func TestTimingLogsEmittedAtDebugLevel(t *testing.T) {
	withLogLevel(t, "debug")
	out := captureLog(t, func() {
		logDebugf("[req-trace] id=%s stage=body_parsed messages=%d", "r1", 3)
	})
	if !strings.Contains(out, "[req-trace] id=r1 stage=body_parsed messages=3") {
		t.Fatalf("debug level must emit timing/trace logs, got %q", out)
	}
}

func TestUppercaseDebugLevelEnablesDebugLogs(t *testing.T) {
	withLogLevel(t, "DEBUG")
	out := captureLog(t, func() {
		logDebugf("[req-trace] id=%s stage=body_parsed messages=%d", "r1", 3)
	})
	if !strings.Contains(out, "[req-trace] id=r1 stage=body_parsed messages=3") {
		t.Fatalf("uppercase DEBUG must emit timing/trace logs, got %q", out)
	}
}

// Per-request summaries and errors keep using log.Printf and must stay visible
// at the default level.
func TestSummaryLogsStayAtDefaultLevel(t *testing.T) {
	out := captureLog(t, func() {
		log.Printf("[req-trace] id=%s stage=http_start stream=%t", "r1", true)
		log.Printf("[req-trace] id=%s stage=http_return total_ms=%d", "r1", 12)
		log.Printf("[tool-router] id=%s parsed=%t calls=%d raw=%q", "r1", true, 1, "{}")
	})
	for _, want := range []string{"stage=http_start", "stage=http_return", "[tool-router] id=r1 parsed=true calls=1"} {
		if !strings.Contains(out, want) {
			t.Fatalf("summary log %q missing at default level, got %q", want, out)
		}
	}
}

func TestLogLevelParsing(t *testing.T) {
	for level, want := range map[string]int{"debug": 0, "DEBUG": 0, "Info": 1, "WARN": 2, "error": 3, "silent": 4, "": 1, "nonsense": 1} {
		if got := debugLevelRank(level); got != want {
			t.Fatalf("debugLevelRank(%q) = %d, want %d", level, got, want)
		}
	}
}
