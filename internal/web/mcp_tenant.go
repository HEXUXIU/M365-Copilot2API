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

// maxMCPTenantTokens caps the token table by tenant. Each tenant reuses a
// single token, so the table size is the number of tenants that have sent tools
// since their token last expired. The least-recently-used entry is evicted when
// the cap is exceeded.
var maxMCPTenantTokens = 10000

// mcpTenantTokenSweepInterval is how often a full-table expiry sweep may run.
// Issuing a token must not walk the table on every request, and individual
// lookups already reject their own expired entry.
var mcpTenantTokenSweepInterval = 10 * time.Minute

type mcpTenantToken struct {
	tenant   string
	expires  time.Time
	lastUsed time.Time
}

type mcpTenantTokenStore struct {
	mu        sync.Mutex
	m         map[string]mcpTenantToken
	byTenant  map[string]string
	lastSweep time.Time
}

var mcpTenantTokens = newMCPTenantTokenStore()

func newMCPTenantTokenStore() *mcpTenantTokenStore {
	return &mcpTenantTokenStore{
		m:        map[string]mcpTenantToken{},
		byTenant: map[string]string{},
	}
}

func newMCPTenantToken() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

func (s *mcpTenantTokenStore) deleteLocked(token string) {
	v, ok := s.m[token]
	if !ok {
		return
	}
	delete(s.m, token)
	if s.byTenant[v.tenant] == token {
		delete(s.byTenant, v.tenant)
	}
}

// sweepExpiredLocked removes entries that have outlived their sliding window.
// It runs only on the timed cadence or when capacity is exhausted, never on
// every issuance.
func (s *mcpTenantTokenStore) sweepExpiredLocked(now time.Time) {
	for token, v := range s.m {
		if now.After(v.expires) {
			s.deleteLocked(token)
		}
	}
}

func (s *mcpTenantTokenStore) maybeSweepLocked(now time.Time) {
	if s.lastSweep.IsZero() {
		s.lastSweep = now
		return
	}
	if now.Sub(s.lastSweep) < mcpTenantTokenSweepInterval {
		return
	}
	s.lastSweep = now
	s.sweepExpiredLocked(now)
}

// evictOverCapacityLocked keeps the table below maxMCPTenantTokens by dropping
// the least-recently-used token. Expired entries are cheap to remove first.
func (s *mcpTenantTokenStore) evictOverCapacityLocked(now time.Time) {
	if maxMCPTenantTokens <= 0 || len(s.m) < maxMCPTenantTokens {
		return
	}
	s.sweepExpiredLocked(now)
	for len(s.m) >= maxMCPTenantTokens {
		oldestToken := ""
		var oldestUsed time.Time
		for token, v := range s.m {
			if oldestToken == "" || v.lastUsed.Before(oldestUsed) {
				oldestToken = token
				oldestUsed = v.lastUsed
			}
		}
		if oldestToken == "" {
			return
		}
		s.deleteLocked(oldestToken)
	}
}

// issueMCPTenantToken returns the tenant's existing token when it is still
// valid, otherwise it mints a fresh unguessable token that maps back to tenant.
// The upstream MCP callback (which carries no API key) uses this token to resolve
// the tenant that declared the tools. Returns "" when there is no tenant.
func issueMCPTenantToken(tenant string) string {
	if tenant == "" {
		return ""
	}
	now := time.Now()
	mcpTenantTokens.mu.Lock()
	defer mcpTenantTokens.mu.Unlock()

	if token, ok := mcpTenantTokens.byTenant[tenant]; ok {
		if v, ok := mcpTenantTokens.m[token]; ok && now.Before(v.expires) {
			v.expires = now.Add(mcpTenantTokenTTL)
			v.lastUsed = now
			mcpTenantTokens.m[token] = v
			return token
		}
		mcpTenantTokens.deleteLocked(token)
		delete(mcpTenantTokens.byTenant, tenant)
	}

	mcpTenantTokens.maybeSweepLocked(now)
	mcpTenantTokens.evictOverCapacityLocked(now)
	for {
		token, err := newMCPTenantToken()
		if err != nil {
			return ""
		}
		if _, exists := mcpTenantTokens.m[token]; exists {
			continue
		}
		mcpTenantTokens.m[token] = mcpTenantToken{tenant: tenant, expires: now.Add(mcpTenantTokenTTL), lastUsed: now}
		mcpTenantTokens.byTenant[tenant] = token
		return token
	}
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
		mcpTenantTokens.deleteLocked(token)
		return "", false
	}
	v.expires = now.Add(mcpTenantTokenTTL)
	v.lastUsed = now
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
