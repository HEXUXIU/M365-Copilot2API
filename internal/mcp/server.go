package mcp

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// ToolProvider is the interface for discovering and invoking tools.
type ToolProvider interface {
	ListTools(ctx context.Context) ([]Tool, error)
	CallTool(ctx context.Context, name string, arguments map[string]any) (CallResult, error)
}

// GlobalToolRegistry holds the registered tools, bucketed per tenant so a tool
// declared by one tenant is never visible to another one.
var GlobalToolRegistry = &toolRegistry{buckets: map[string]*toolBucket{}}

// toolBucketTTL is the sliding window after which a tenant's tools are dropped.
// Clients only redeclare tools when they send a request, so a long conversation
// or an idle stretch between turns must not make an actively used bucket
// disappear: reading or merging a bucket pushes its deadline forward, and only
// a bucket with no access at all for a full window is swept. Six hours covers a
// long working session plus lunch and a few context switches, while still
// bounding memory for tenants that are gone for good.
var toolBucketTTL = 6 * time.Hour

const maxToolsPerTenant = 512

type toolBucket struct {
	tools      []Tool
	lastActive time.Time
}

type toolRegistry struct {
	mu      sync.RWMutex
	buckets map[string]*toolBucket
}

func (r *toolRegistry) sweepLocked(now time.Time) {
	for tenant, b := range r.buckets {
		if now.Sub(b.lastActive) > toolBucketTTL {
			delete(r.buckets, tenant)
		}
	}
}

func (r *toolRegistry) merge(tenant string, tools []Tool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	r.sweepLocked(now)
	b := r.buckets[tenant]
	if b == nil {
		b = &toolBucket{}
		r.buckets[tenant] = b
	}
	existing := make(map[string]bool, len(b.tools))
	for _, t := range b.tools {
		existing[t.Name] = true
	}
	for _, t := range tools {
		if !existing[t.Name] {
			b.tools = append(b.tools, t)
			existing[t.Name] = true
		}
	}
	if len(b.tools) > maxToolsPerTenant {
		b.tools = append([]Tool(nil), b.tools[len(b.tools)-maxToolsPerTenant:]...)
	}
	b.lastActive = now
}

func (r *toolRegistry) list(tenant string) []Tool {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	r.sweepLocked(now)
	b := r.buckets[tenant]
	if b == nil {
		return nil
	}
	b.lastActive = now
	return append([]Tool(nil), b.tools...)
}

// RegisterTools replaces the unscoped tools.
func (r *toolRegistry) RegisterTools(tools []Tool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.buckets[""] = &toolBucket{tools: append([]Tool(nil), tools...), lastActive: time.Now()}
}

// MergeTools adds tools that are not already in the unscoped bucket by name.
func (r *toolRegistry) MergeTools(tools []Tool) { r.merge("", tools) }

// MergeToolsForTenant adds tools to a single tenant's bucket.
func (r *toolRegistry) MergeToolsForTenant(tenant string, tools []Tool) {
	r.merge(tenant, tools)
}

// ListTools returns the unscoped tools.
func (r *toolRegistry) ListTools() []Tool { return r.list("") }

// ListToolsForTenant returns only the tools declared by that tenant.
func (r *toolRegistry) ListToolsForTenant(tenant string) []Tool { return r.list(tenant) }

// resolveTools returns only the tenant's own tools. A missing tenant bucket is
// empty, never a fallback to the unscoped bucket: inheriting it would expose one
// tenant's tools to another.
func (r *toolRegistry) resolveTools(tenant string) []Tool {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	r.sweepLocked(now)
	b, ok := r.buckets[tenant]
	if !ok || b == nil {
		return nil
	}
	b.lastActive = now
	return append([]Tool(nil), b.tools...)
}

// ClearTools clears every bucket.
func (r *toolRegistry) ClearTools() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.buckets = map[string]*toolBucket{}
}

// ClearToolsForTenant clears a single tenant's bucket.
func (r *toolRegistry) ClearToolsForTenant(tenant string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.buckets, tenant)
}

// TenantResolver is injected by the web package to map a request to its tenant.
// When nil, the ?tenant= query parameter is used. Once a resolver is injected it
// is authoritative: the query parameter is ignored so a caller cannot point a
// request at somebody else's tenant.
var TenantResolver func(r *http.Request) string

func tenantFromRequest(r *http.Request) string {
	if TenantResolver != nil {
		return strings.TrimSpace(TenantResolver(r))
	}
	return strings.TrimSpace(r.URL.Query().Get("tenant"))
}

// GlobalRegistry is a global registry of MCP sessions, keyed by session ID.
var GlobalRegistry = &sessionRegistry{sessions: map[string]*session{}}

// APIKeyValidator is injected by the web package to validate API keys.
// When nil, no authentication is enforced on MCP endpoints.
var APIKeyValidator func(r *http.Request) bool

// HandleToolsList returns the currently registered tools as JSON. Mount at /v1/mcp/tools.
func HandleToolsList(w http.ResponseWriter, r *http.Request) {
	if APIKeyValidator != nil && !APIKeyValidator(r) {
		http.Error(w, `{"error":{"message":"valid API key required","type":"auth_error"}}`, http.StatusUnauthorized)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	tools := GlobalToolRegistry.resolveTools(tenantFromRequest(r))
	if tools == nil {
		tools = []Tool{}
	}
	log.Printf("[mcp-tools] HandleToolsList called, returning %d tools", len(tools))
	json.NewEncoder(w).Encode(map[string]any{"tools": tools})
}

type sessionRegistry struct {
	mu       sync.Mutex
	sessions map[string]*session
}

type session struct {
	id         string
	tenant     string
	authToken  string
	providerMu sync.RWMutex
	provider   ToolProvider
	created    time.Time
	msgCh      chan json.RawMessage
	done       chan struct{}
}

// newSessionID returns an unguessable session identifier. A Unix timestamp would
// let anyone who learns one ID compute all the others and inject JSON-RPC into
// somebody else's SSE stream.
func newSessionID() string {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return ""
	}
	return "mcp-" + hex.EncodeToString(buf)
}

// RegisterSession creates a new MCP session with the given tool provider and returns the session ID.
func (r *sessionRegistry) RegisterSession(provider ToolProvider) string {
	return r.RegisterSessionForTenant("", provider)
}

// RegisterSessionForTenant creates a session bound to a tenant so tools/list
// only exposes that tenant's tools.
func (r *sessionRegistry) RegisterSessionForTenant(tenant string, provider ToolProvider) string {
	return r.RegisterSessionForTenantToken(tenant, "", provider)
}

// RegisterSessionForTenantToken creates a session that remembers the opaque
// tenant token presented on the SSE request, so HandleMessage can prove that a
// caller without an API key is allowed to use this session.
func (r *sessionRegistry) RegisterSessionForTenantToken(tenant, authToken string, provider ToolProvider) string {
	id := newSessionID()
	if id == "" {
		return ""
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sessions[id] = &session{
		id:        id,
		tenant:    tenant,
		authToken: authToken,
		provider:  provider,
		created:   time.Now(),
		msgCh:     make(chan json.RawMessage, 64),
		done:      make(chan struct{}),
	}
	return id
}

// UnregisterSession removes a session from the registry.
func (r *sessionRegistry) UnregisterSession(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if s, ok := r.sessions[id]; ok {
		close(s.done)
		delete(r.sessions, id)
	}
}

func (r *sessionRegistry) getSession(id string) *session {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.sessions[id]
}

// HandleSSE handles MCP SSE connections. Mount at /v1/mcp/sse.
func HandleSSE(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}

	// Create a new session before committing the SSE stream, so a random-source
	// failure is a normal HTTP error instead of a half-open event stream.
	token := strings.TrimSpace(r.URL.Query().Get("mcp_token"))
	tenant := tenantFromRequest(r)
	// A token that resolves to no tenant proves nothing. Remembering it would
	// let the session be used without any API key just by echoing the garbage.
	authToken := token
	if authToken != "" && tenant == "" {
		authToken = ""
	}
	sessionID := GlobalRegistry.RegisterSessionForTenantToken(tenant, authToken, nil)
	if sessionID == "" {
		http.Error(w, "could not create session", http.StatusInternalServerError)
		return
	}
	sess := GlobalRegistry.getSession(sessionID)
	defer GlobalRegistry.UnregisterSession(sessionID)

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("Access-Control-Allow-Origin", "*")

	absPath := "/v1/mcp/message"
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	endpoint := fmt.Sprintf("%s://%s%s?sessionId=%s", scheme, r.Host, absPath, url.QueryEscape(sessionID))
	// The upstream callback carries no API key, so it proves ownership with the
	// same opaque tenant token that was presented on the SSE request.
	if authToken != "" {
		endpoint += "&mcp_token=" + url.QueryEscape(authToken)
	}
	fmt.Fprintf(w, "event: endpoint\ndata: %s\n\n", endpoint)
	flusher.Flush()

	ctx := r.Context()
	for {
		select {
		case <-ctx.Done():
			return
		case <-sess.done:
			return
		case msg, ok := <-sess.msgCh:
			if !ok {
				return
			}
			fmt.Fprintf(w, "event: message\ndata: %s\n\n", string(msg))
			flusher.Flush()
		}
	}
}

// authorizeSession proves that the caller owns the session. Upstream callbacks
// carry no API key, so they present the same opaque mcp_token that opened the
// SSE stream; API clients may instead authenticate with their API key and must
// resolve to the session's tenant.
func authorizeSession(r *http.Request, sess *session) bool {
	if sess == nil {
		return false
	}
	token := strings.TrimSpace(r.URL.Query().Get("mcp_token"))
	if token != "" && sess.authToken != "" && subtle.ConstantTimeCompare([]byte(token), []byte(sess.authToken)) == 1 {
		return true
	}
	if APIKeyValidator != nil && APIKeyValidator(r) {
		if TenantResolver == nil {
			return false
		}
		return strings.TrimSpace(TenantResolver(r)) == sess.tenant
	}
	return false
}

// HandleMessage handles MCP JSON-RPC messages. Mount at /v1/mcp/message.
func HandleMessage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Content-Type", "application/json")

	sessionID := r.URL.Query().Get("sessionId")
	if sessionID == "" {
		json.NewEncoder(w).Encode(newRPCError(nil, -32000, "sessionId required"))
		return
	}

	sess := GlobalRegistry.getSession(sessionID)
	if sess == nil {
		json.NewEncoder(w).Encode(newRPCError(nil, -32000, "session not found"))
		return
	}
	if !authorizeSession(r, sess) {
		w.WriteHeader(http.StatusForbidden)
		json.NewEncoder(w).Encode(newRPCError(nil, -32001, "not authorized for this session"))
		return
	}

	var req jsonRPCRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		json.NewEncoder(w).Encode(newRPCError(nil, -32700, "parse error: "+err.Error()))
		return
	}

	resp := handleRPC(r.Context(), sess, &req)
	if resp == nil {
		w.WriteHeader(http.StatusAccepted)
		return
	}

	b, _ := json.Marshal(resp)
	select {
	case sess.msgCh <- b:
	default:
		log.Printf("[mcp] dropped response for session %s (channel full)", sessionID)
	}
	w.WriteHeader(http.StatusAccepted)
	json.NewEncoder(w).Encode(map[string]string{"status": "accepted"})
}

// SetSessionTools sets the tools for an existing session. Called after SSE is established.
func SetSessionTools(sessionID string, provider ToolProvider) {
	sess := GlobalRegistry.getSession(sessionID)
	if sess != nil {
		sess.providerMu.Lock()
		sess.provider = provider
		sess.providerMu.Unlock()
	}
}

type jsonRPCRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      *int64          `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}
type jsonRPCResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      *int64          `json:"id,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcErr         `json:"error,omitempty"`
}
type rpcErr struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func newRPCError(id *int64, code int, msg string) *jsonRPCResponse {
	return &jsonRPCResponse{JSONRPC: "2.0", ID: id, Error: &rpcErr{Code: code, Message: msg}}
}
func jsonRPCResult(id *int64, result any) *jsonRPCResponse {
	b, _ := json.Marshal(result)
	return &jsonRPCResponse{JSONRPC: "2.0", ID: id, Result: b}
}

func handleRPC(ctx context.Context, sess *session, req *jsonRPCRequest) *jsonRPCResponse {
	switch req.Method {
	case "initialize":
		return jsonRPCResult(req.ID, map[string]any{
			"protocolVersion": "2024-11-05",
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "m365-copilot2api", "version": "0.1.0"},
		})
	case "tools/list":
		// First check session-specific tools, then fall back to global registry
		sess.providerMu.RLock()
		provider := sess.provider
		sess.providerMu.RUnlock()
		var tools []Tool
		if provider != nil {
			t, err := provider.ListTools(ctx)
			if err == nil && len(t) > 0 {
				tools = t
			}
		}
		if len(tools) == 0 {
			tools = GlobalToolRegistry.resolveTools(sess.tenant)
		}
		if tools == nil {
			tools = []Tool{}
		}
		return jsonRPCResult(req.ID, map[string]any{"tools": tools})
	case "tools/call":
		sess.providerMu.RLock()
		provider := sess.provider
		sess.providerMu.RUnlock()
		if provider == nil {
			return newRPCError(req.ID, -32603, "no tools available")
		}
		var params struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &params); err != nil {
			return newRPCError(req.ID, -32602, "invalid params: "+err.Error())
		}
		result, err := provider.CallTool(ctx, params.Name, params.Arguments)
		if err != nil {
			return jsonRPCResult(req.ID, map[string]any{
				"content": []map[string]any{{"type": "text", "text": fmt.Sprintf("error: %v", err)}},
				"isError": true,
			})
		}
		return jsonRPCResult(req.ID, result)
	case "notifications/initialized":
		return nil
	default:
		return newRPCError(req.ID, -32601, fmt.Sprintf("method not found: %s", req.Method))
	}
}

// StaticToolProvider holds a static list of tools.
type StaticToolProvider struct {
	mu     sync.RWMutex
	tools  []Tool
	onCall func(ctx context.Context, name string, args map[string]any) (CallResult, error)
}

func NewStaticToolProvider(tools []Tool, onCall func(ctx context.Context, name string, args map[string]any) (CallResult, error)) *StaticToolProvider {
	return &StaticToolProvider{tools: tools, onCall: onCall}
}
func (p *StaticToolProvider) ListTools(ctx context.Context) ([]Tool, error) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return append([]Tool(nil), p.tools...), nil
}
func (p *StaticToolProvider) CallTool(ctx context.Context, name string, args map[string]any) (CallResult, error) {
	if p.onCall == nil {
		return CallResult{}, fmt.Errorf("tool %s not implemented", name)
	}
	return p.onCall(ctx, name, args)
}

// ConvertTools converts OpenAI-format tools to MCP tools.
func ConvertTools(tools []Tool) []Tool {
	return tools
}
