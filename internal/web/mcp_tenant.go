package web

import (
	"crypto/rand"
	"encoding/hex"
	"net/http"
	"strings"
	"sync"
	"time"
)

// mcpTenantTokenTTL bounds how long an opaque SSE tenant token stays valid. The
// token only has to outlive the upstream MCP round trip of the request that
// issued it, so an hour is generous while keeping the map from growing forever.
const mcpTenantTokenTTL = time.Hour

type mcpTenantToken struct {
	tenant  string
	expires time.Time
}

var mcpTenantTokens = struct {
	mu sync.Mutex
	m  map[string]mcpTenantToken
}{m: map[string]mcpTenantToken{}}

// issueMCPTenantToken mints an unguessable token that maps back to tenant, so
// the upstream MCP callback (which carries no API key) can still be resolved to
// the tenant that declared the tools. Returns "" when there is no tenant.
func issueMCPTenantToken(tenant string) string {
	if tenant == "" {
		return ""
	}
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return ""
	}
	token := hex.EncodeToString(buf)
	now := time.Now()
	mcpTenantTokens.mu.Lock()
	defer mcpTenantTokens.mu.Unlock()
	for k, v := range mcpTenantTokens.m {
		if now.After(v.expires) {
			delete(mcpTenantTokens.m, k)
		}
	}
	mcpTenantTokens.m[token] = mcpTenantToken{tenant: tenant, expires: now.Add(mcpTenantTokenTTL)}
	return token
}

func lookupMCPTenantToken(token string) (string, bool) {
	if token == "" {
		return "", false
	}
	now := time.Now()
	mcpTenantTokens.mu.Lock()
	defer mcpTenantTokens.mu.Unlock()
	v, ok := mcpTenantTokens.m[token]
	if !ok {
		return "", false
	}
	if now.After(v.expires) {
		delete(mcpTenantTokens.m, token)
		return "", false
	}
	return v.tenant, true
}

// resolveMCPTenant maps an MCP request to its tenant. /v1/mcp/tools is called by
// the client and carries the API key; the upstream SSE callback does not, so it
// presents the opaque token embedded in the mcpServerURL instead.
func resolveMCPTenant(r *http.Request) string {
	if tenant, ok := lookupMCPTenantToken(strings.TrimSpace(r.URL.Query().Get("mcp_token"))); ok {
		return tenant
	}
	return tenantFromRequest(r)
}
