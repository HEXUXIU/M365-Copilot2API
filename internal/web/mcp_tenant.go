package web

import (
	"crypto/rand"
	"encoding/hex"
	"net/http"
	"strings"
	"sync"
	"time"
)

// mcpTenantTokenTTL bounds how long an opaque SSE tenant token stays valid
// without being used. A successful lookup extends the deadline, so a token
// keeps working for as long as the session that holds it is alive and only
// goes away once nothing has presented it for a full window. Six hours matches
// the tool bucket window: long enough that an in-flight conversation never
// loses its tenant mid-way, short enough that abandoned tokens do not pile up.
var mcpTenantTokenTTL = 6 * time.Hour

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
	v.expires = now.Add(mcpTenantTokenTTL)
	mcpTenantTokens.m[token] = v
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
