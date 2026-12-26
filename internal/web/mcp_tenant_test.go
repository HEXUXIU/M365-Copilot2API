package web

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"m365-copilot2api/internal/chathub"
	"m365-copilot2api/internal/mcp"
)

func newMCPGateway(t *testing.T) *httptest.Server {
	t.Helper()
	prevResolver, prevValidator := mcp.TenantResolver, mcp.APIKeyValidator
	mcp.TenantResolver = resolveMCPTenant
	mcp.APIKeyValidator = func(r *http.Request) bool { return rawAPIKey(r) != "" }
	mcp.GlobalToolRegistry.ClearTools()
	t.Cleanup(func() {
		mcp.TenantResolver = prevResolver
		mcp.APIKeyValidator = prevValidator
		mcp.GlobalToolRegistry.ClearTools()
	})
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/mcp/sse", mcp.HandleSSE)
	mux.HandleFunc("/v1/mcp/message", mcp.HandleMessage)
	mux.HandleFunc("/v1/mcp/tools", mcp.HandleToolsList)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func mcpKeyRequest(key string) *http.Request {
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	r.Header.Set("Authorization", "Bearer "+key)
	return r
}

// declareTools drives the real registration path: a chat request that carries
// tools must file them under the caller's tenant only.
func declareTools(t *testing.T, key string, names ...string) {
	t.Helper()
	body := oaiReq{}
	for _, name := range names {
		body.Tools = append(body.Tools, chathub.Tool{
			Type:     "function",
			Function: json.RawMessage(fmt.Sprintf(`{"name":%q,"parameters":{"type":"object"}}`, name)),
		})
	}
	buildAnswerRequest("hi", "magic", body, agentLedger{}, "router", "", tenantFromRequest(mcpKeyRequest(key)), runtimeSettings{}, chathub.FeatureFlags{}, chathubLocale{}, false)
}

func toolsListNames(t *testing.T, srv *httptest.Server, apiKey string) []string {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, srv.URL+"/v1/mcp/tools", nil)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+apiKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("tools list: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("tools list status=%d", resp.StatusCode)
	}
	var payload struct {
		Tools []struct {
			Name string `json:"name"`
		} `json:"tools"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		t.Fatalf("decode: %v", err)
	}
	names := make([]string, 0, len(payload.Tools))
	for _, tool := range payload.Tools {
		names = append(names, tool.Name)
	}
	return names
}

// sseToolsList opens the SSE stream exactly like the upstream callback does —
// no API key — then asks for tools/list over the session's message endpoint.
func sseToolsList(t *testing.T, srv *httptest.Server, sseURL string) []string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, sseURL, nil)
	if err != nil {
		t.Fatalf("build sse request: %v", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("open sse: %v", err)
	}
	defer resp.Body.Close()
	reader := bufio.NewReader(resp.Body)

	var endpoint string
	for endpoint == "" {
		line, err := reader.ReadString('\n')
		if err != nil {
			t.Fatalf("read endpoint event: %v", err)
		}
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "data: ") {
			endpoint = strings.TrimPrefix(line, "data: ")
		}
	}

	post, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	if err != nil {
		t.Fatalf("build message request: %v", err)
	}
	postResp, err := http.DefaultClient.Do(post)
	if err != nil {
		t.Fatalf("post tools/list: %v", err)
	}
	postResp.Body.Close()
	if postResp.StatusCode != http.StatusAccepted {
		t.Fatalf("message status=%d", postResp.StatusCode)
	}

	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			t.Fatalf("read message event: %v", err)
		}
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		var rpc struct {
			Result struct {
				Tools []struct {
					Name string `json:"name"`
				} `json:"tools"`
			} `json:"result"`
		}
		if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &rpc); err != nil {
			t.Fatalf("decode rpc response: %v", err)
		}
		names := make([]string, 0, len(rpc.Result.Tools))
		for _, tool := range rpc.Result.Tools {
			names = append(names, tool.Name)
		}
		return names
	}
}

// sseMessageStatus opens an SSE stream and reports the status of the JSON-RPC
// message that the upstream callback would post to the advertised endpoint.
func sseMessageStatus(t *testing.T, srv *httptest.Server, sseURL string) int {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, sseURL, nil)
	if err != nil {
		t.Fatalf("build sse request: %v", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("open sse: %v", err)
	}
	defer resp.Body.Close()
	reader := bufio.NewReader(resp.Body)
	var endpoint string
	for endpoint == "" {
		line, err := reader.ReadString('\n')
		if err != nil {
			t.Fatalf("read endpoint event: %v", err)
		}
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "data: ") {
			endpoint = strings.TrimPrefix(line, "data: ")
		}
	}
	post, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	if err != nil {
		t.Fatalf("build message request: %v", err)
	}
	postResp, err := http.DefaultClient.Do(post)
	if err != nil {
		t.Fatalf("post tools/list: %v", err)
	}
	defer postResp.Body.Close()
	return postResp.StatusCode
}

func withCleanTenantTokens(t *testing.T, ttl time.Duration) {
	t.Helper()
	prevTTL := mcpTenantTokenTTL
	mcpTenantTokenTTL = ttl
	mcpTenantTokens.mu.Lock()
	prev := mcpTenantTokens.m
	prevByTenant := mcpTenantTokens.byTenant
	prevSweep := mcpTenantTokens.lastSweep
	mcpTenantTokens.m = map[string]mcpTenantToken{}
	mcpTenantTokens.byTenant = map[string]string{}
	mcpTenantTokens.lastSweep = time.Time{}
	mcpTenantTokens.mu.Unlock()
	t.Cleanup(func() {
		mcpTenantTokenTTL = prevTTL
		mcpTenantTokens.mu.Lock()
		mcpTenantTokens.m = prev
		mcpTenantTokens.byTenant = prevByTenant
		mcpTenantTokens.lastSweep = prevSweep
		mcpTenantTokens.mu.Unlock()
	})
}

func withTenantTokenCapacity(t *testing.T, capacity int) {
	t.Helper()
	prev := maxMCPTenantTokens
	maxMCPTenantTokens = capacity
	t.Cleanup(func() { maxMCPTenantTokens = prev })
}

func TestMCPTenantTokenRefreshedOnUse(t *testing.T) {
	withCleanTenantTokens(t, 100*time.Millisecond)
	token := issueMCPTenantToken("tenant-a")
	if token == "" {
		t.Fatal("no token issued")
	}
	// Each lookup lands inside the window and must push the deadline forward, so
	// the token survives well past its original expiry.
	for i := 0; i < 4; i++ {
		time.Sleep(60 * time.Millisecond)
		tenant, ok := lookupMCPTenantToken(token)
		if !ok || tenant != "tenant-a" {
			t.Fatalf("token expired while in use at step %d (ok=%v tenant=%q)", i, ok, tenant)
		}
	}
}

func TestMCPTenantTokenExpiresWhenUnused(t *testing.T) {
	withCleanTenantTokens(t, 40*time.Millisecond)
	token := issueMCPTenantToken("tenant-a")
	time.Sleep(80 * time.Millisecond)
	if tenant, ok := lookupMCPTenantToken(token); ok || tenant != "" {
		t.Fatalf("idle token still valid: ok=%v tenant=%q", ok, tenant)
	}
	if _, ok := lookupMCPTenantToken("deadbeef"); ok {
		t.Fatal("unknown token resolved to a tenant")
	}
}

func TestMCPTenantTokenConcurrentUse(t *testing.T) {
	withCleanTenantTokens(t, time.Second)
	token := issueMCPTenantToken("tenant-a")
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(2)
		go func() { defer wg.Done(); issueMCPTenantToken("tenant-b") }()
		go func() { defer wg.Done(); lookupMCPTenantToken(token) }()
	}
	wg.Wait()
	if tenant, ok := lookupMCPTenantToken(token); !ok || tenant != "tenant-a" {
		t.Fatalf("token lost under concurrent use: ok=%v tenant=%q", ok, tenant)
	}
}

func TestMCPTenantTokenReusedPerTenant(t *testing.T) {
	withCleanTenantTokens(t, time.Hour)
	first := issueMCPTenantToken("tenant-a")
	second := issueMCPTenantToken("tenant-a")
	if first == "" {
		t.Fatal("no token issued")
	}
	if first != second {
		t.Fatalf("same tenant got two tokens: %q vs %q", first, second)
	}
	other := issueMCPTenantToken("tenant-b")
	if other == "" || other == first {
		t.Fatalf("different tenant did not get its own token: %q vs %q", first, other)
	}
}

func TestMCPTenantTokenIsLongEnough(t *testing.T) {
	withCleanTenantTokens(t, time.Hour)
	token := issueMCPTenantToken("tenant-a")
	if len(token) < 64 {
		t.Fatalf("token too short: %d bytes (%q)", len(token), token)
	}
}

func TestMCPTenantTokenEvictsLeastRecentlyUsed(t *testing.T) {
	withCleanTenantTokens(t, time.Hour)
	withTenantTokenCapacity(t, 2)
	a := issueMCPTenantToken("tenant-a")
	b := issueMCPTenantToken("tenant-b")
	if a == "" || b == "" {
		t.Fatal("no token issued")
	}
	// Make b unambiguously the least recently used even if the clock has coarse
	// resolution, then refresh a so only b is evictable.
	mcpTenantTokens.mu.Lock()
	v := mcpTenantTokens.m[b]
	v.lastUsed = time.Now().Add(-time.Minute)
	mcpTenantTokens.m[b] = v
	mcpTenantTokens.mu.Unlock()
	if _, ok := lookupMCPTenantToken(a); !ok {
		t.Fatal("tenant-a token missing before eviction")
	}
	c := issueMCPTenantToken("tenant-c")
	if c == "" {
		t.Fatal("no token issued for tenant-c")
	}
	if tenant, ok := lookupMCPTenantToken(b); ok || tenant != "" {
		t.Fatalf("least-recently-used token survived eviction: ok=%v tenant=%q", ok, tenant)
	}
	for _, tc := range []struct{ token, tenant string }{{a, "tenant-a"}, {c, "tenant-c"}} {
		if tenant, ok := lookupMCPTenantToken(tc.token); !ok || tenant != tc.tenant {
			t.Fatalf("token for %s lost after eviction: ok=%v tenant=%q", tc.tenant, ok, tenant)
		}
	}
}

func TestMCPToolsListIsolatedPerTenant(t *testing.T) {
	srv := newMCPGateway(t)
	declareTools(t, "key-a", "read_file", "write_file")
	declareTools(t, "key-b", "run_shell")

	a := toolsListNames(t, srv, "key-a")
	b := toolsListNames(t, srv, "key-b")
	if len(a) != 2 || a[0] != "read_file" || a[1] != "write_file" {
		t.Fatalf("tenant A list wrong: %v", a)
	}
	if len(b) != 1 || b[0] != "run_shell" {
		t.Fatalf("tenant B list wrong: %v", b)
	}
}

func TestMCPSSEToolsListIsolatedPerTenant(t *testing.T) {
	srv := newMCPGateway(t)
	declareTools(t, "key-a", "read_file")
	declareTools(t, "key-b", "run_shell")

	tenantA := tenantFromRequest(mcpKeyRequest("key-a"))
	tenantB := tenantFromRequest(mcpKeyRequest("key-b"))

	a := sseToolsList(t, srv, srv.URL+"/v1/mcp/sse?mcp_token="+issueMCPTenantToken(tenantA))
	if len(a) != 1 || a[0] != "read_file" {
		t.Fatalf("tenant A sse list wrong: %v", a)
	}
	b := sseToolsList(t, srv, srv.URL+"/v1/mcp/sse?mcp_token="+issueMCPTenantToken(tenantB))
	if len(b) != 1 || b[0] != "run_shell" {
		t.Fatalf("tenant B sse list wrong: %v", b)
	}
}

// The SSE callback carries no API key, so a missing or unknown token must not
// resolve to some other tenant's bucket. It must also not be allowed to post
// JSON-RPC into the session at all.
func TestMCPSSEWithoutTokenSeesNoTenantTools(t *testing.T) {
	srv := newMCPGateway(t)
	declareTools(t, "key-a", "read_file")

	for _, url := range []string{
		srv.URL + "/v1/mcp/sse",
		srv.URL + "/v1/mcp/sse?mcp_token=deadbeef",
		srv.URL + "/v1/mcp/sse?tenant=" + tenantFromRequest(mcpKeyRequest("key-a")),
	} {
		if status := sseMessageStatus(t, srv, url); status != http.StatusForbidden {
			t.Fatalf("unauthenticated sse message via %s status=%d, want 403", url, status)
		}
	}
}

func TestMCPSingleTenantBehaviourUnchanged(t *testing.T) {
	srv := newMCPGateway(t)
	declareTools(t, "key-solo", "read_file")
	declareTools(t, "key-solo", "read_file", "write_file")

	want := []string{"read_file", "write_file"}
	got := toolsListNames(t, srv, "key-solo")
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("single tenant list changed: %v", got)
	}

	viaSSE := sseToolsList(t, srv, srv.URL+"/v1/mcp/sse?mcp_token="+issueMCPTenantToken(tenantFromRequest(mcpKeyRequest("key-solo"))))
	if len(viaSSE) != len(want) || viaSSE[0] != want[0] || viaSSE[1] != want[1] {
		t.Fatalf("single tenant sse list changed: %v", viaSSE)
	}
}
