package mcp

import (
	"encoding/json"
	"net/http/httptest"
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
	prev := toolBucketTTL
	toolBucketTTL = 80 * time.Millisecond
	t.Cleanup(func() { toolBucketTTL = prev })

	GlobalToolRegistry.MergeToolsForTenant("tenant-a", []Tool{{Name: "read_file"}})
	GlobalToolRegistry.MergeToolsForTenant("tenant-b", []Tool{{Name: "run_shell"}})
	for i := 0; i < 4; i++ {
		time.Sleep(50 * time.Millisecond)
		if got := toolNames(GlobalToolRegistry.ListToolsForTenant("tenant-a")); len(got) != 1 || got[0] != "read_file" {
			t.Fatalf("actively read bucket lost tools at step %d: %v", i, got)
		}
		if got := toolNames(GlobalToolRegistry.ListToolsForTenant("tenant-b")); len(got) != 1 || got[0] != "run_shell" {
			t.Fatalf("tenant-b isolation broken at step %d: %v", i, got)
		}
	}
}

func TestToolBucketTTLIsSlidingOnMerge(t *testing.T) {
	withCleanRegistry(t)
	prev := toolBucketTTL
	toolBucketTTL = 80 * time.Millisecond
	t.Cleanup(func() { toolBucketTTL = prev })

	GlobalToolRegistry.MergeToolsForTenant("tenant-a", []Tool{{Name: "read_file"}})
	for i := 0; i < 4; i++ {
		time.Sleep(50 * time.Millisecond)
		GlobalToolRegistry.MergeToolsForTenant("tenant-a", []Tool{{Name: "write_file"}})
	}
	if got := toolNames(GlobalToolRegistry.ListToolsForTenant("tenant-a")); len(got) != 2 {
		t.Fatalf("actively merged bucket lost tools: %v", got)
	}
}

func TestToolBucketResolveToolsRefreshesTTL(t *testing.T) {
	withCleanRegistry(t)
	prev := toolBucketTTL
	toolBucketTTL = 80 * time.Millisecond
	t.Cleanup(func() { toolBucketTTL = prev })

	GlobalToolRegistry.MergeToolsForTenant("tenant-a", []Tool{{Name: "read_file"}})
	GlobalToolRegistry.MergeToolsForTenant("tenant-b", []Tool{{Name: "run_shell"}})
	for i := 0; i < 4; i++ {
		time.Sleep(50 * time.Millisecond)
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
		go func() { defer wg.Done(); GlobalToolRegistry.MergeToolsForTenant("tenant-a", []Tool{{Name: "read_file"}}) }()
		go func() { defer wg.Done(); GlobalToolRegistry.ListToolsForTenant("tenant-a") }()
	}
	wg.Wait()
	if got := toolNames(GlobalToolRegistry.ListToolsForTenant("tenant-a")); len(got) != 1 {
		t.Fatalf("concurrent access changed tools: %v", got)
	}
}

func TestToolBucketCapPerTenant(t *testing.T) {
	withCleanRegistry(t)
	tools := make([]Tool, 0, maxToolsPerTenant+10)
	for i := 0; i < maxToolsPerTenant+10; i++ {
		tools = append(tools, Tool{Name: string(rune('a' + i%26)) + time.Now().Format("150405.000000000")})
	}
	GlobalToolRegistry.MergeToolsForTenant("tenant-a", tools)
	if got := len(GlobalToolRegistry.ListToolsForTenant("tenant-a")); got > maxToolsPerTenant {
		t.Fatalf("bucket exceeded cap: %d", got)
	}
}
