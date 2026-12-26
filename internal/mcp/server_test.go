package mcp

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func withCleanRegistry(t *testing.T) {
	t.Helper()
	prev := GlobalToolRegistry
	GlobalToolRegistry = &toolRegistry{buckets: map[string]*toolBucket{}}
	t.Cleanup(func() { GlobalToolRegistry = prev })
}

// ageBucket rewinds a bucket's activity marker so expiry can be exercised
// without sleeping on wall-clock timers.
func ageBucket(tenant string, d time.Duration) {
	GlobalToolRegistry.mu.Lock()
	if b := GlobalToolRegistry.buckets[tenant]; b != nil {
		b.lastActive = time.Now().Add(-d)
	}
	GlobalToolRegistry.mu.Unlock()
}

func toolNames(tools []Tool) []string {
	names := make([]string, 0, len(tools))
	for _, tool := range tools {
		names = append(names, tool.Name)
	}
	return names
}

func contains(names []string, want string) bool {
	for _, n := range names {
		if n == want {
			return true
		}
	}
	return false
}

func TestTenantToolsNotVisibleToOtherTenant(t *testing.T) {
	withCleanRegistry(t)
	GlobalToolRegistry.MergeToolsForTenant("tenant-a", []Tool{{Name: "read_file"}, {Name: "write_file"}})
	GlobalToolRegistry.MergeToolsForTenant("tenant-b", []Tool{{Name: "run_shell"}})

	a := toolNames(GlobalToolRegistry.ListToolsForTenant("tenant-a"))
	b := toolNames(GlobalToolRegistry.ListToolsForTenant("tenant-b"))
	if contains(a, "run_shell") || len(a) != 2 {
		t.Fatalf("tenant-a list leaked or lost tools: %v", a)
	}
	if contains(b, "read_file") || contains(b, "write_file") || len(b) != 1 {
		t.Fatalf("tenant-b list leaked tenant-a tools: %v", b)
	}
}

func TestHandleToolsListTenantScoped(t *testing.T) {
	withCleanRegistry(t)
	GlobalToolRegistry.MergeToolsForTenant("tenant-a", []Tool{{Name: "read_file"}})
	GlobalToolRegistry.MergeToolsForTenant("tenant-b", []Tool{{Name: "run_shell"}})

	for _, tc := range []struct{ tenant, want, unwanted string }{
		{"tenant-a", "read_file", "run_shell"},
		{"tenant-b", "run_shell", "read_file"},
	} {
		rec := httptest.NewRecorder()
		HandleToolsList(rec, httptest.NewRequest("GET", "/v1/mcp/tools?tenant="+tc.tenant, nil))
		var payload struct {
			Tools []Tool `json:"tools"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
			t.Fatalf("decode: %v", err)
		}
		names := toolNames(payload.Tools)
		if !contains(names, tc.want) || contains(names, tc.unwanted) {
			t.Fatalf("tenant %s got %v", tc.tenant, names)
		}
	}
}

func TestSessionToolsListUsesSessionTenant(t *testing.T) {
	withCleanRegistry(t)
	GlobalToolRegistry.MergeToolsForTenant("tenant-a", []Tool{{Name: "read_file"}})
	GlobalToolRegistry.MergeToolsForTenant("tenant-b", []Tool{{Name: "run_shell"}})

	sess := &session{id: "s1", tenant: "tenant-b"}
	resp := handleRPC(nil, sess, &jsonRPCRequest{JSONRPC: "2.0", Method: "tools/list"})
	var result struct {
		Tools []Tool `json:"tools"`
	}
	if err := json.Unmarshal(resp.Result, &result); err != nil {
		t.Fatalf("decode: %v", err)
	}
	names := toolNames(result.Tools)
	if !contains(names, "run_shell") || contains(names, "read_file") {
		t.Fatalf("session tenant isolation broken: %v", names)
	}
}

func TestSingleTenantBehaviorUnchanged(t *testing.T) {
	withCleanRegistry(t)
	GlobalToolRegistry.MergeTools([]Tool{{Name: "read_file"}})
	GlobalToolRegistry.MergeTools([]Tool{{Name: "read_file"}, {Name: "write_file"}})

	names := toolNames(GlobalToolRegistry.ListTools())
	if len(names) != 2 || !contains(names, "read_file") || !contains(names, "write_file") {
		t.Fatalf("dedup/append behaviour changed: %v", names)
	}

	rec := httptest.NewRecorder()
	HandleToolsList(rec, httptest.NewRequest("GET", "/v1/mcp/tools", nil))
	var payload struct {
		Tools []Tool `json:"tools"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got := toolNames(payload.Tools); len(got) != 2 {
		t.Fatalf("unscoped listing changed: %v", got)
	}
}

func TestToolBucketExpiresAndIsFreed(t *testing.T) {
	withCleanRegistry(t)
	prev := toolBucketTTL
	toolBucketTTL = 20 * time.Millisecond
	t.Cleanup(func() { toolBucketTTL = prev })

	GlobalToolRegistry.MergeToolsForTenant("tenant-a", []Tool{{Name: "read_file"}})
	// No access at all for a full window: any later sweep must drop the bucket.
	time.Sleep(40 * time.Millisecond)
	GlobalToolRegistry.MergeToolsForTenant("tenant-b", []Tool{{Name: "run_shell"}})
	if got := GlobalToolRegistry.ListToolsForTenant("tenant-a"); len(got) != 0 {
		t.Fatalf("expired bucket still listed: %v", toolNames(got))
	}
	GlobalToolRegistry.mu.RLock()
	buckets := len(GlobalToolRegistry.buckets)
	GlobalToolRegistry.mu.RUnlock()
	if buckets != 1 {
		t.Fatalf("expired bucket not freed, buckets=%d", buckets)
	}
}

func TestToolBucketTTLIsSlidingOnRead(t *testing.T) {
	withCleanRegistry(t)

	GlobalToolRegistry.MergeToolsForTenant("tenant-a", []Tool{{Name: "read_file"}})
	GlobalToolRegistry.MergeToolsForTenant("tenant-b", []Tool{{Name: "run_shell"}})
	for i := 0; i < 3; i++ {
		ageBucket("tenant-a", toolBucketTTL/2)
		if got := toolNames(GlobalToolRegistry.ListToolsForTenant("tenant-a")); len(got) != 1 || got[0] != "read_file" {
			t.Fatalf("actively read bucket lost tools at step %d: %v", i, got)
		}
		if got := toolNames(GlobalToolRegistry.ListToolsForTenant("tenant-b")); len(got) != 1 || got[0] != "run_shell" {
			t.Fatalf("tenant-b isolation broken at step %d: %v", i, got)
		}
	}
	ageBucket("tenant-a", 2*toolBucketTTL)
	GlobalToolRegistry.ListToolsForTenant("tenant-b")
	if got := GlobalToolRegistry.ListToolsForTenant("tenant-a"); len(got) != 0 {
		t.Fatalf("bucket idle for a full window was not swept: %v", got)
	}
}

func TestToolBucketTTLIsSlidingOnMerge(t *testing.T) {
	withCleanRegistry(t)

	GlobalToolRegistry.MergeToolsForTenant("tenant-a", []Tool{{Name: "read_file"}})
	for i := 0; i < 3; i++ {
		ageBucket("tenant-a", toolBucketTTL/2)
		GlobalToolRegistry.MergeToolsForTenant("tenant-a", []Tool{{Name: "write_file"}})
		if got := toolNames(GlobalToolRegistry.ListToolsForTenant("tenant-a")); len(got) != 2 {
			t.Fatalf("actively merged bucket lost tools at step %d: %v", i, got)
		}
	}
}

func TestToolBucketResolveToolsRefreshesTTL(t *testing.T) {
	withCleanRegistry(t)

	GlobalToolRegistry.MergeToolsForTenant("tenant-a", []Tool{{Name: "read_file"}})
	GlobalToolRegistry.MergeToolsForTenant("tenant-b", []Tool{{Name: "run_shell"}})
	for i := 0; i < 3; i++ {
		ageBucket("tenant-a", toolBucketTTL/2)
		ageBucket("tenant-b", toolBucketTTL/2)
		if got := toolNames(GlobalToolRegistry.resolveTools("tenant-a")); len(got) != 1 || got[0] != "read_file" {
			t.Fatalf("resolveTools lost tools at step %d: %v", i, got)
		}
		if got := toolNames(GlobalToolRegistry.resolveTools("tenant-b")); len(got) != 1 || got[0] != "run_shell" {
			t.Fatalf("tenant-b isolation broken at step %d: %v", i, got)
		}
	}
}

func TestToolRegistryConcurrentAccess(t *testing.T) {
	withCleanRegistry(t)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			GlobalToolRegistry.MergeToolsForTenant("tenant-a", []Tool{{Name: "read_file"}})
		}()
		go func() { defer wg.Done(); GlobalToolRegistry.ListToolsForTenant("tenant-a") }()
	}
	wg.Wait()
	if got := toolNames(GlobalToolRegistry.ListToolsForTenant("tenant-a")); len(got) != 1 {
		t.Fatalf("concurrent access changed tools: %v", got)
	}
}

func TestResolveToolsDoesNotFallBackToUnscoped(t *testing.T) {
	withCleanRegistry(t)
	GlobalToolRegistry.MergeTools([]Tool{{Name: "global_tool"}})
	if got := GlobalToolRegistry.resolveTools("tenant-missing"); len(got) != 0 {
		t.Fatalf("missing tenant inherited the unscoped bucket: %v", toolNames(got))
	}
}

func TestNewSessionIDIsUnpredictable(t *testing.T) {
	seen := make(map[string]bool, 64)
	for i := 0; i < 64; i++ {
		id := newSessionID()
		if !strings.HasPrefix(id, "mcp-") || len(id) < 36 {
			t.Fatalf("session id too short or malformed: %q", id)
		}
		if seen[id] {
			t.Fatalf("duplicate session id: %q", id)
		}
		seen[id] = true
	}
}

func TestHandleMessageRejectsUnauthorizedSession(t *testing.T) {
	prevValidator := APIKeyValidator
	APIKeyValidator = nil
	t.Cleanup(func() { APIKeyValidator = prevValidator })

	id := GlobalRegistry.RegisterSessionForTenantToken("tenant-a", "right-token", nil)
	if id == "" {
		t.Fatal("no session registered")
	}
	defer GlobalRegistry.UnregisterSession(id)

	for _, target := range []string{
		"/v1/mcp/message?sessionId=" + id,
		"/v1/mcp/message?sessionId=" + id + "&mcp_token=wrong-token",
	} {
		rec := httptest.NewRecorder()
		HandleMessage(rec, httptest.NewRequest(http.MethodPost, target, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)))
		if rec.Code != http.StatusForbidden {
			t.Fatalf("%s status=%d, want 403", target, rec.Code)
		}
	}
}

func TestHandleMessageAcceptsMatchingToken(t *testing.T) {
	prevValidator := APIKeyValidator
	APIKeyValidator = nil
	t.Cleanup(func() { APIKeyValidator = prevValidator })

	id := GlobalRegistry.RegisterSessionForTenantToken("tenant-a", "right-token", nil)
	if id == "" {
		t.Fatal("no session registered")
	}
	defer GlobalRegistry.UnregisterSession(id)

	rec := httptest.NewRecorder()
	HandleMessage(rec, httptest.NewRequest(http.MethodPost, "/v1/mcp/message?sessionId="+id+"&mcp_token=right-token", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status=%d body=%s, want 202", rec.Code, rec.Body.String())
	}
}

func TestToolBucketCapPerTenant(t *testing.T) {
	withCleanRegistry(t)
	tools := make([]Tool, 0, maxToolsPerTenant+10)
	for i := 0; i < maxToolsPerTenant+10; i++ {
		tools = append(tools, Tool{Name: string(rune('a'+i%26)) + time.Now().Format("150405.000000000")})
	}
	GlobalToolRegistry.MergeToolsForTenant("tenant-a", tools)
	if got := len(GlobalToolRegistry.ListToolsForTenant("tenant-a")); got > maxToolsPerTenant {
		t.Fatalf("bucket exceeded cap: %d", got)
	}
}
