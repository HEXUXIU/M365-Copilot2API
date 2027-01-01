package web

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"m365-copilot2api/internal/auth"
	"m365-copilot2api/internal/chathub"
	"m365-copilot2api/internal/mcp"
	"m365-copilot2api/internal/outbound"
	"net"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

type pendingPKCE struct {
	Verifier      string
	Created       time.Time
	Status        string
	Account       any
	Error         string
	RedirectURI   string
	AccountType   string
	ClientID      string
	Scope         string
	TokenEndpoint string
}

// configuredLogLevel is the process-wide verbosity. It starts from
// M365_LOG_LEVEL (default info) and is updated whenever settings are loaded or
// saved from the admin UI, so changing the level at runtime takes effect.
// Per-request timing/trace lines go through logDebugf so a busy gateway does not
// emit log volume proportional to its QPS, while error, warning and per-request
// summary lines keep using log.Printf.
var (
	logLevelMu         sync.RWMutex
	configuredLogLevel = debugLevelRank(firstNonEmpty(os.Getenv("M365_LOG_LEVEL"), "info"))
)

func logDebugf(format string, args ...any) {
	if currentLogLevelRank() > debugLevelRank("debug") {
		return
	}
	log.Printf(format, args...)
}

// streamDelta, streamChoice and streamChunk mirror the OpenAI streaming chunk
// shape with fields declared in the same order encoding/json emits map keys, so
// the serialized frame is byte-identical to the previous nested-map form.
type streamDelta struct {
	Content          *string `json:"content,omitempty"`
	ReasoningContent *string `json:"reasoning_content,omitempty"`
	Role             string  `json:"role,omitempty"`
}

type streamChoice struct {
	Delta        streamDelta `json:"delta"`
	FinishReason *string     `json:"finish_reason"`
	Index        int         `json:"index"`
}

type streamChunk struct {
	Choices []streamChoice `json:"choices"`
	Created int64          `json:"created"`
	ID      string         `json:"id"`
	Model   string         `json:"model"`
	Object  string         `json:"object"`
}

// failoverContext derives the context of one failover attempt. Every attempt
// hangs off the same parent context, so the whole failover chain shares one
// total deadline instead of each attempt getting a fresh ChatTimeoutSeconds.
func (s *Server) failoverContext(parent context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(parent, time.Duration(s.settings.get().ChatTimeoutSeconds)*time.Second)
}

func (s *Server) getRateLimitCooldown() time.Duration {
	secs := s.settings.get().RateLimitCooldownSeconds
	if secs < 5 {
		secs = 30
	}
	return time.Duration(secs) * time.Second
}

func (s *Server) featureFlags() chathub.FeatureFlags {
	cfg := s.settings.get()
	return chathub.FeatureFlags{
		MemoryV2:             cfg.EnableMemoryV2,
		DeepWork:             cfg.EnableDeepWork,
		ComputerUse:          cfg.EnableComputerUse,
		RealtimeVoice:        cfg.EnableRealtimeVoice,
		SystemPromptOverride: cfg.EnableSystemPromptOverride,
		DesignerImageGen4o:   cfg.EnableDesignerImageGen4o,
		CodeCanvas:           cfg.EnableCodeCanvas,
		SydneyReconnect:      cfg.EnableSydneyReconnect,
	}
}

const maxAccountProbe = 16

const rateLimitProbePrompt = "Reply with exactly: OK"

func (s *Server) logThrottlingWarning(accountID string, throttling any) {
	maxMsgs := s.settings.get().MaxConversationMessages
	if maxMsgs <= 0 {
		return
	}
	t, ok := throttling.(map[string]any)
	if !ok {
		return
	}
	num, ok := t["numUserMessagesInConversation"]
	if !ok {
		return
	}
	n, ok := num.(float64)
	if !ok {
		return
	}
	if n > float64(maxMsgs)*0.8 {
		log.Printf("[throttling-warning] account=%s messages=%.0f/%d approaching limit", accountID, n, maxMsgs)
	}
}

func (s *Server) markAccountResult(accountID string, err error) {
	if s == nil || s.accountPool == nil || accountID == "" {
		return
	}
	if err != nil {
		s.accountPool.MarkFailure(accountID, err, s.getRateLimitCooldown())
		return
	}
	s.accountPool.MarkSuccess(accountID)
}

// confirmRateLimitNotice verifies a text-channel rate-limit notice with a
// separate, fresh ChatHub conversation. A single notice is not enough to cool
// down an account because the upstream can occasionally emit a false positive.
func (s *Server) confirmRateLimitNotice(ctx context.Context, acc auth.AccountToken, noticeErr error) (bool, error) {
	if !errors.Is(noticeErr, chathub.ErrRateLimitNotice) {
		return IsRateLimited(noticeErr), noticeErr
	}

	probeCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	probeSettings := s.settings.get()
	_, probeErr := s.chatWithAccount(probeCtx, acc.ID, chathub.Account{
		AccessToken: acc.AccessToken,
		OID:         acc.OID,
		TID:         acc.TID,
	}, chathub.Request{
		Text:         rateLimitProbePrompt,
		Tone:         "magic",
		Started:      true,
		LicenseType:  probeSettings.LicenseType,
		Scenario:     probeSettings.Scenario,
		FeatureFlags: s.featureFlags(),
	})
	if probeErr == nil {
		return false, nil
	}
	if errors.Is(probeErr, chathub.ErrRateLimitNotice) || IsRateLimited(probeErr) {
		return true, &UpstreamHTTPError{
			Status:     http.StatusTooManyRequests,
			RetryAfter: int(s.getRateLimitCooldown().Seconds()),
		}
	}
	return false, probeErr
}

type Server struct {
	mu                   sync.Mutex
	tokens               *auth.Store
	accountPool          *accountHealth
	accountConcurrency   *accountConcurrency
	pkce                 map[string]pendingPKCE
	chat                 *chathub.Client
	proxyClients         sync.Map
	sessions             *sessionStore
	userSessions         *userSessionStore
	sessionResolver      *sessionResolver
	conversationManager  *conversationManager
	adminPassword        string
	adminPasswordHistory []string
	adminSessions        map[string]time.Time
	mustChangePassword   bool
	loginAttempts        map[string]loginAttempt
	apiKeys              *apiKeyStore
	debug                *debugStore
	settings             *settingsStore
	responseMu           sync.Mutex
	responseMessages     map[string]map[string]*RespNode
	usage                *usageLog
	generatedImages      map[string]generatedImage
	convCache            *conversationCache
	lastHealthyAccount   string
	contextAffinity      *contextAffinity
	poolWarmMu           sync.Mutex
	poolWarmRound        uint64
	poolWarmSucceeded    map[string]uint64
	poolWarmDials        uint64
	poolWarmSkippedCool  uint64
}

const maxResponsesPerTenant = 256

func (s *Server) clientForProxy(proxyURL string) *chathub.Client {
	if proxyURL == "" {
		return s.chat
	}
	if v, ok := s.proxyClients.Load(proxyURL); ok {
		return v.(*chathub.Client)
	}
	clients, err := outbound.New(proxyURL)
	if err != nil {
		log.Printf("[bound-proxy] invalid proxy %q: %v", proxyURL, err)
		return s.chat
	}
	c := &chathub.Client{
		HTTPHeader: make(http.Header),
		HTTPClient: clients.HTTP,
		Dialer:     clients.WebSocket,
		Pool:       chathub.NewConnPool(clients.WebSocket, make(http.Header)),
		Trace:      s.chat.Trace,
	}
	c.HTTPHeader.Set("Origin", "https://m365.cloud.microsoft")
	c.HTTPHeader.Set("User-Agent", chromeUA)
	actual, _ := s.proxyClients.LoadOrStore(proxyURL, c)
	return actual.(*chathub.Client)
}

type ToolCallRecord struct {
	CallID    string `json:"call_id"`
	Name      string `json:"name,omitempty"`
	Arguments string `json:"arguments,omitempty"`
	Type      string `json:"type,omitempty"`
}

type RespNode struct {
	At        time.Time                  `json:"at"`
	Messages  []oaiMsg                   `json:"messages"`
	ToolCalls map[string]*ToolCallRecord `json:"tool_calls,omitempty"`
	Version   int64                      `json:"version"`
	Consumed  bool                       `json:"consumed"`
	ParentID  string                     `json:"parent_id,omitempty"`
	Tenant    string                     `json:"tenant,omitempty"`
	SessionID string                     `json:"session_id,omitempty"`
}

// respHistory is kept as an alias so older code or tests referencing the old
// name continue to compile; the new canonical type is RespNode.
type respHistory = RespNode

func New() (*Server, error) {
	store, err := auth.OpenStore("")
	if err != nil {
		return nil, err
	}
	password, mustChange, err := loadAdminPassword()
	if err != nil {
		return nil, err
	}
	var history []string
	if data, ok := readPersistedAdminData(); ok {
		history = data.History
	}
	sessionTTL := 30 * time.Minute
	if v := os.Getenv("M365_USER_SESSION_TTL_MINUTES"); v != "" {
		if d, err := time.ParseDuration(v + "m"); err == nil {
			sessionTTL = d
		}
	}
	return &Server{
		tokens:             store,
		accountPool:        newAccountHealth(),
		accountConcurrency: newAccountConcurrency(),
		pkce:               map[string]pendingPKCE{},
		chat: func() *chathub.Client {
			c := chathub.NewClient()
			c.Trace = func(meta map[string]any) {
				if currentLogLevelRank() > debugLevelRank("debug") {
					return
				}
				log.Printf("[multimodal-trace] %s", mustJSON(meta))
			}
			return c
		}(),
		sessions:             openSessionStore(),
		userSessions:         openUserSessionStore(sessionTTL),
		sessionResolver:      openSessionResolver(),
		conversationManager:  openConversationManager(),
		adminPassword:        password,
		adminPasswordHistory: history,
		adminSessions:        map[string]time.Time{},
		mustChangePassword:   mustChange,
		loginAttempts:        map[string]loginAttempt{},
		apiKeys:              openAPIKeys(),
		debug:                openDebugStore(),
		settings:             openSettingsStore(),
		responseMessages:     map[string]map[string]*RespNode{},
		usage:                openUsageLog(),
		generatedImages:      map[string]generatedImage{},
		convCache:            newConversationCache(),
		contextAffinity:      newContextAffinity(),
	}, nil
}

func (s *Server) StartConvCacheGC() {
	go func() {
		for {
			time.Sleep(2 * time.Minute)
			s.convCache.GC()
		}
	}()
}

func (s *Server) PreheatPool() {
	if s.chat == nil || s.chat.Pool == nil {
		return
	}
	accounts := s.tokens.List()
	cfg := s.settings.get()
	for _, acc := range accounts {
		if acc.OID == "" || acc.TID == "" {
			oid, tid := extractOIDTID(acc.AccessToken)
			acc.OID, acc.TID = oid, tid
		}
		if acc.OID == "" || acc.AccountType == "consumer" {
			continue
		}
		// Warm through the account's own client so a proxy-bound account warms
		// its proxy pool instead of leaking a direct connection past the proxy.
		client := s.accountClient(acc.ID)
		if client == nil || client.Pool == nil {
			continue
		}
		for i := 0; i < 2; i++ {
			go func(a auth.AccountToken, cl *chathub.Client) {
				ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
				defer cancel()
				reqID := uuid.NewString()
				sid := uuid.NewString()
				cid := uuid.NewString()
				wsURL, err := chathub.BuildWSURL(chathub.Account{AccessToken: a.AccessToken, OID: a.OID, TID: a.TID}, sid, cid, reqID, cfg.LicenseType, cfg.Scenario)
				if err != nil {
					return
				}
				cl.Pool.Warm(ctx, chathub.Account{AccessToken: a.AccessToken, OID: a.OID, TID: a.TID}, wsURL)
			}(acc, client)
		}
	}
}

func (s *Server) InitM365CloudClient() {
	accounts := s.tokens.List()
	// The company cloud-conversation API uses a work-account scope.
	// Do not redeem a consumer refresh token against that endpoint.
	var acc auth.AccountToken
	for _, candidate := range accounts {
		if candidate.AccountType != "consumer" && !auth.IsConsumerTenant(candidate.TID) && candidate.RefreshToken != "" {
			acc = candidate
			break
		}
	}
	if acc.ID == "" {
		return
	}
	clientID := os.Getenv("M365_CLIENT_ID")
	if clientID == "" {
		clientID = acc.ClientID
	}
	if clientID == "" {
		clientID = auth.DefaultClientID
	}
	InitM365CloudClient(clientID, acc.TID, acc.RefreshToken)
	log.Printf("[m365-cloud] client initialized for account %s", acc.Email)
}

// keepPoolWarm re-warms the accounts most likely to serve the next requests,
// in least-recently-warmed order, skipping cooled-down and picked-over ones.
// Each account holds at most maxPoolPerKey*concurrency shed-load margin of
// warmed sockets, but never more than it can actually use before a pooled
// socket goes stale.
func (s *Server) keepPoolWarm() {
	if s.chat == nil || s.chat.Pool == nil {
		return
	}
	accounts := s.tokens.List()
	if len(accounts) == 0 {
		return
	}
	cands := make([]auth.AccountToken, 0, len(accounts))
	now := time.Now()
	s.poolWarmMu.Lock()
	s.poolWarmRound++
	s.poolWarmMu.Unlock()
	cfg := s.settings.get()
	for _, a := range accounts {
		if a.AccountType == "consumer" || auth.IsConsumerTenant(a.TID) {
			continue
		}
		if a.OID == "" || a.TID == "" {
			oid, tid := extractOIDTID(a.AccessToken)
			a.OID, a.TID = oid, tid
		}
		// Skip accounts unavailable for scheduling, already cooling down, about
		// to be cooled, or whose token is expired: warming them either cannot
		// serve traffic or keeps hammering an upstream that just said back off.
		if a.OID == "" || a.TID == "" ||
			!s.tokens.ScheduleEnabled(a.ID) ||
			!s.accountPool.Available(a.ID) ||
			(!a.ExpiresAt.IsZero() && a.ExpiresAt.Before(now)) {
			continue
		}
		if attempts, limited, _ := s.accountPool.QuotaDetail(a.ID); limited || attempts > 0 {
			s.poolWarmMu.Lock()
			s.poolWarmSkippedCool++
			s.poolWarmMu.Unlock()
			continue
		}
		client := s.accountClient(a.ID)
		if client == nil || client.Pool == nil {
			continue
		}
		cands = append(cands, a)
	}
	if len(cands) == 0 {
		return
	}
	sort.Slice(cands, func(i, j int) bool {
		return s.warmGeneration(cands[i].ID) < s.warmGeneration(cands[j].ID)
	})
	// Refill only the neediest accounts, capped so a cold start does not dump
	// dozens of handshakes at once; the keeper runs every poolKeeperInterval
	// and tops up again.
	budget := 8
	for _, acc := range cands {
		if budget <= 0 {
			break
		}
		if acc.AccountType == "consumer" {
			continue
		}
		need := s.poolRefillNeed(acc)
		if need <= 0 {
			continue
		}
		if need > budget {
			need = budget
		}
		budget -= need
		for i := 0; i < need; i++ {
			go func(a auth.AccountToken, cl *chathub.Client) {
				ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
				defer cancel()
				wsURL, err := chathub.BuildWSURL(chathub.Account{AccessToken: a.AccessToken, OID: a.OID, TID: a.TID}, uuid.NewString(), uuid.NewString(), uuid.NewString(), cfg.LicenseType, cfg.Scenario)
				if err != nil {
					return
				}
				ok := cl.Pool.Warm(ctx, chathub.Account{AccessToken: a.AccessToken, OID: a.OID, TID: a.TID}, wsURL)
				s.noteWarmResult(a.ID, ok)
			}(acc, s.accountClient(acc.ID))
		}
	}
}

// warmGeneration returns how many keeper rounds have already refilled this
// account, so keepPoolWarm always serves the stalest accounts first.
func (s *Server) warmGeneration(accountID string) uint64 {
	s.poolWarmMu.Lock()
	defer s.poolWarmMu.Unlock()
	if s.poolWarmSucceeded == nil {
		s.poolWarmSucceeded = map[string]uint64{}
	}
	return s.poolWarmSucceeded[accountID]
}

// noteWarmResult records one keeper dial so the next round prefers accounts
// that have not been warmed yet, and publishes keeper counters for the admin
// dashboard.
func (s *Server) noteWarmResult(accountID string, ok bool) {
	if !ok || accountID == "" {
		return
	}
	s.poolWarmMu.Lock()
	if s.poolWarmSucceeded == nil {
		s.poolWarmSucceeded = map[string]uint64{}
	}
	s.poolWarmSucceeded[accountID]++
	s.poolWarmDials++
	s.poolWarmMu.Unlock()
}

// PoolWarmStats snapshots the keeper counters for admin visibility.
func (s *Server) PoolWarmStats() map[string]any {
	s.poolWarmMu.Lock()
	defer s.poolWarmMu.Unlock()
	byAccount := make(map[string]uint64, len(s.poolWarmSucceeded))
	for k, v := range s.poolWarmSucceeded {
		byAccount[k] = v
	}
	return map[string]any{
		"refills":       s.poolWarmDials,
		"skipped_cool":  s.poolWarmSkippedCool,
		"rounds":        s.poolWarmRound,
		"by_account_id": byAccount,
	}
}

// poolRefillNeed returns how many sockets this account still needs so that it
// can serve in-flight plus queued demand from the pool instead of dialing.
// It is intentionally conservative: at most maxPoolPerKey*concurrency shed-load
// slots, and never more than the account can plausibly consume before a pooled
// socket goes stale.
func (s *Server) poolRefillNeed(acc auth.AccountToken) int {
	client := s.accountClient(acc.ID)
	if client == nil || client.Pool == nil {
		return 0
	}
	have := client.Pool.Idle(acc.OID, acc.TID)
	want := chathub.MaxPoolPerKey
	need := want - have
	if need < 0 {
		need = 0
	}
	return need
}

// poolKeeperInterval must stay below chathub.PoolIdleTTL: a warmed socket is
// evicted once it has been idle that long, so a slower keeper would always find
// the pool empty again and every request would pay a fresh dial.
const poolKeeperInterval = 20 * time.Second

// StartPoolKeeper keeps a small set of pooled WebSocket connections warm so the
// first request of a session does not pay a fresh dial. It stops when ctx is
// cancelled during shutdown.
func (s *Server) StartPoolKeeper(ctx context.Context) {
	go func() {
		t := time.NewTicker(poolKeeperInterval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				s.keepPoolWarm()
			}
		}
	}()
}

func (s *Server) RefreshExpiredTokens() {
	results := s.tokens.RefreshAllExpired()
	for _, r := range results {
		if r.Success {
			log.Printf("[token-refresh] account=%s refreshed, expires=%s", r.Email, r.ExpiresAt.Format(time.RFC3339))
		} else {
			log.Printf("[token-refresh] account=%s failed: %s", r.Email, r.Error)
		}
	}
}

func (s *Server) Routes() http.Handler {
	mcp.APIKeyValidator = s.validAPIKey
	mcp.TenantResolver = resolveMCPTenant
	m := http.NewServeMux()
	m.HandleFunc("/api/admin/login", s.adminLogin)
	m.HandleFunc("/api/admin/logout", s.adminLogout)
	m.HandleFunc("/api/admin/session", s.adminSession)
	m.HandleFunc("/api/admin/change-password", s.adminChangePassword)
	m.HandleFunc("/api/admin/keys", s.adminKeys)
	m.HandleFunc("/api/admin/models", s.adminModels)
	m.HandleFunc("/api/admin/models/test", s.adminModelTest)
	m.HandleFunc("/api/admin/models/sync", s.adminModelSync)
	m.HandleFunc("/api/admin/settings", s.adminSettings)
	m.HandleFunc("/api/metrics", s.adminMetrics)
	m.HandleFunc("/api/admin/proxy-pool", s.proxyPool)
	m.HandleFunc("/api/admin/deployments", s.deployments)
	m.HandleFunc("/api/admin/deployment", s.deploymentAction)
	m.HandleFunc("/api/admin/deployment/check", s.deploymentCheck)
	m.HandleFunc("/api/admin/debug/logs", s.debugList)
	m.HandleFunc("/api/admin/debug/detail", s.debugDetail)
	m.HandleFunc("/api/health", s.health)
	m.HandleFunc("/api/version", s.version)
	m.HandleFunc("/api/update", s.update)
	m.HandleFunc("/api/accounts", s.accounts)
	m.HandleFunc("/api/accounts/refresh", s.refreshAccount)
	m.HandleFunc("/api/accounts/schedule", s.scheduleAccount)
	m.HandleFunc("/api/accounts/batch", s.batchAccounts)
	m.HandleFunc("/api/accounts/token-health", s.tokenHealth)
	m.HandleFunc("/api/accounts/clear-cooldown", s.clearCooldown)
	m.HandleFunc("/api/accounts/delete", s.deleteAccount)
	m.HandleFunc("/api/accounts/provision", s.provisionAccount)
	m.HandleFunc("/api/accounts/bind-proxy", s.bindProxy)
	m.HandleFunc("/api/auth/start", s.startPKCE)
	m.HandleFunc("/api/auth/status", s.pkceStatus)
	m.HandleFunc("/api/auth/callback", s.callbackPKCE)
	m.HandleFunc("/api/chat", s.chatOnce)
	m.HandleFunc("/api/chat/stream", s.chatStream)
	m.HandleFunc("/api/conversations", s.conversations)
	m.HandleFunc("/api/conversations/delete", s.deleteConversation)
	m.HandleFunc("/api/conversations/cleanup", s.conversationCleanup)
	m.HandleFunc("/api/conversations/whitelist", s.conversationWhitelist)
	m.HandleFunc("/v1/sessions", s.handleSessions)
	m.HandleFunc("/v1/sessions/", s.handleSessionDelete)
	m.HandleFunc("/api/m365/conversations", s.handleM365Conversations)
	m.HandleFunc("/api/m365/conversations/detail", s.handleM365ConversationDetail)
	m.HandleFunc("/api/m365/conversations/delete", s.handleM365Delete)
	m.HandleFunc("/api/m365/conversations/cleanup", s.handleM365Cleanup)
	m.HandleFunc("/api/stats", s.handleCacheStats)
	m.HandleFunc("/api/stats/reset", s.handleCacheStatsReset)
	m.HandleFunc("/api/usage", s.adminUsage)
	m.HandleFunc("/api/usage/logs", s.adminUsageLogs)
	m.HandleFunc("/api/plugins", s.plugins)
	m.HandleFunc("/v1/models", s.openaiModels)
	m.HandleFunc("/v1/chat/completions", s.openaiChat)
	m.HandleFunc("/v1/responses", s.responses)
	m.HandleFunc("/v1/mcp/sse", mcp.HandleSSE)
	m.HandleFunc("/v1/mcp/message", mcp.HandleMessage)
	m.HandleFunc("/v1/mcp/tools", mcp.HandleToolsList)
	m.HandleFunc("/v1/messages", s.anthropicMessages)
	m.HandleFunc("/v1/images/generations", s.imageGenerations)
	m.HandleFunc("/v1/images/edits", s.imageEdits)
	m.HandleFunc("/v1/images/files/", s.generatedImageFile)
	m.HandleFunc("/v1/memory/flags", s.handleMemoryFlags)
	m.HandleFunc("/v1/memory/instructions", s.handleMemoryInstructions)
	m.HandleFunc("/v1/memory/instructions/", s.handleMemoryInstructionsID)
	m.HandleFunc("/v1/memory/settings", s.handleMemorySettings)
	// React SPA bundle (Vite output lives under web/webapp inside the embed).
	m.HandleFunc("/webapp/", s.serveWebApp)
	m.HandleFunc("/", s.rootPage)
	return recoverPanics(requestID(httpTrace(securityHeaders(s.adminMiddleware(s.debugMiddleware(m))))))
}

func (s *Server) adminMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/v1/images/files/") {
			next.ServeHTTP(w, r)
			return
		}
		// The SPA shell and its hashed assets are public: authentication is
		// enforced by the app itself against the admin session APIs.
		if strings.HasPrefix(r.URL.Path, "/webapp/") {
			next.ServeHTTP(w, r)
			return
		}
		if r.URL.Path == "/api/admin/login" || r.URL.Path == "/api/admin/session" || r.URL.Path == "/api/admin/change-password" || r.URL.Path == "/api/admin/logout" || r.URL.Path == "/api/auth/start" || r.URL.Path == "/api/auth/status" || r.URL.Path == "/api/auth/callback" || r.URL.Path == "/" || r.URL.Path == "/login" {
			next.ServeHTTP(w, r)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/v1/") {
			if !s.validAPIKey(r) {
				writeOpenAIError(w, http.StatusUnauthorized, "auth_error", "valid API key required")
				return
			}
			next.ServeHTTP(w, r)
			return
		}
		if s.adminPassword == "" {
			writeOpenAIError(w, http.StatusServiceUnavailable, "configuration_error", "administrator password is not configured")
			return
		}
		if !s.validAdminSession(r) {
			writeOpenAIError(w, http.StatusUnauthorized, "auth_error", "administrator login required")
			return
		}
		s.mu.Lock()
		mustChange := s.mustChangePassword
		s.mu.Unlock()
		if mustChange && r.URL.Path != "/api/admin/change-password" && r.URL.Path != "/api/admin/logout" {
			writeOpenAIError(w, http.StatusForbidden, "password_change_required", "administrator password must be changed before using the console")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func secureAdminCookie(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	// Only trust X-Forwarded-Proto from a loopback reverse proxy.
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return false
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}
	return ip.IsLoopback() && strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
}

func (s *Server) validAdminSession(r *http.Request) bool {
	c, err := r.Cookie("m365_admin_session")
	if err != nil || c.Value == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	expires, ok := s.adminSessions[c.Value]
	if !ok || time.Now().After(expires) {
		delete(s.adminSessions, c.Value)
		return false
	}
	return true
}

const maxAdminSessions = 4096

// pruneAdminSessions drops expired entries; callers must hold s.mu.
func pruneAdminSessions(m map[string]time.Time, now time.Time) {
	for k, exp := range m {
		if now.After(exp) {
			delete(m, k)
		}
	}
}

func (s *Server) adminLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method not allowed")
		return
	}
	ip, now := clientIP(r), time.Now()
	if ok, wait := s.loginAllowed(ip, now); !ok {
		seconds := int(wait.Seconds()) + 1
		w.Header().Set("Retry-After", fmt.Sprint(seconds))
		auditLog(r, "admin_login_locked", fmt.Sprintf("locked wait=%ds", seconds))
		writeOpenAIError(w, http.StatusTooManyRequests, "rate_limit_error", "too many failed login attempts; try again later")
		return
	}
	var body struct {
		Password string `json:"password"`
	}
	decodeErr := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&body)
	s.mu.Lock()
	passwordHash := s.adminPassword
	mustChange := s.mustChangePassword
	s.mu.Unlock()
	if decodeErr != nil || body.Password == "" || !checkPassword(passwordHash, body.Password) {
		s.recordLoginFailure(ip, now)
		auditLog(r, "admin_login_failed", "invalid password")
		writeOpenAIError(w, http.StatusUnauthorized, "auth_error", "invalid administrator password")
		return
	}
	s.clearLoginFailures(ip)
	auditLog(r, "admin_login_success", "")
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		writeOpenAIError(w, 500, "internal_error", "session failure")
		return
	}
	token := base64.RawURLEncoding.EncodeToString(b)
	s.mu.Lock()
	pruneAdminSessions(s.adminSessions, now)
	if len(s.adminSessions) >= maxAdminSessions {
		// Evict the oldest entry to keep the map bounded.
		var oldest string
		var oldestExp time.Time
		for k, exp := range s.adminSessions {
			if oldest == "" || exp.Before(oldestExp) {
				oldest, oldestExp = k, exp
			}
		}
		delete(s.adminSessions, oldest)
	}
	s.adminSessions[token] = now.Add(24 * time.Hour)
	s.mu.Unlock()
	http.SetCookie(w, &http.Cookie{Name: "m365_admin_session", Value: token, Path: "/", HttpOnly: true, Secure: secureAdminCookie(r), SameSite: http.SameSiteLaxMode, MaxAge: 86400})
	jsonOut(w, map[string]any{"status": "authenticated", "must_change_password": mustChange})
}
func (s *Server) adminLogout(w http.ResponseWriter, r *http.Request) {
	if c, e := r.Cookie("m365_admin_session"); e == nil {
		s.mu.Lock()
		delete(s.adminSessions, c.Value)
		s.mu.Unlock()
	}
	http.SetCookie(w, &http.Cookie{Name: "m365_admin_session", Path: "/", HttpOnly: true, Secure: secureAdminCookie(r), SameSite: http.SameSiteLaxMode, MaxAge: -1})
	jsonOut(w, map[string]string{"status": "logged_out"})
}
func (s *Server) adminSession(w http.ResponseWriter, r *http.Request) {
	authenticated := s.validAdminSession(r)
	s.mu.Lock()
	mustChange := s.mustChangePassword
	s.mu.Unlock()
	jsonOut(w, map[string]bool{"authenticated": authenticated, "must_change_password": authenticated && mustChange})
}

func (s *Server) adminKeys(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		jsonOut(w, map[string]any{"keys": s.apiKeys.list()})
	case http.MethodPost:
		var b struct {
			Name string `json:"name"`
		}
		if json.NewDecoder(r.Body).Decode(&b) != nil {
			writeOpenAIError(w, 400, "invalid_request_error", "bad json")
			return
		}
		if strings.TrimSpace(b.Name) == "" {
			b.Name = "API key"
		}
		rec, raw, e := s.apiKeys.create(b.Name)
		if e != nil {
			writeOpenAIError(w, 500, "internal_error", e.Error())
			return
		}
		jsonOut(w, map[string]any{"key": raw, "record": rec})
	case http.MethodDelete:
		id := r.URL.Query().Get("id")
		deleted, e := s.apiKeys.delete(id)
		if e != nil {
			writeOpenAIError(w, http.StatusInternalServerError, "internal_error", e.Error())
			return
		}
		if !deleted {
			writeOpenAIError(w, 404, "not_found", "key not found")
			return
		}
		jsonOut(w, map[string]string{"status": "deleted"})
	case http.MethodPut:
		var b struct {
			ID      string `json:"id"`
			Name    string `json:"name"`
			Revoked *bool  `json:"revoked"`
		}
		if json.NewDecoder(r.Body).Decode(&b) != nil || b.ID == "" {
			writeOpenAIError(w, 400, "invalid_request_error", "bad json")
			return
		}
		updated, e := s.apiKeys.update(b.ID, b.Name, b.Revoked)
		if e != nil {
			writeOpenAIError(w, http.StatusInternalServerError, "internal_error", e.Error())
			return
		}
		if !updated {
			writeOpenAIError(w, 404, "not_found", "key not found")
			return
		}
		jsonOut(w, map[string]string{"status": "updated"})
	default:
		writeOpenAIError(w, 405, "invalid_request_error", "method not allowed")
	}
}

// rawAPIKey returns the full API key presented by the caller (X-API-Key or
// Authorization: Bearer), or "" when none is present. Unlike extractAPIKey it
// does not truncate: callers that use the key as a tenant/isolation identity
// need the complete secret so distinct keys never collide on a shared prefix.
func rawAPIKey(r *http.Request) string {
	raw := strings.TrimSpace(r.Header.Get("X-API-Key"))
	if raw == "" {
		v := r.Header.Get("Authorization")
		if strings.HasPrefix(strings.ToLower(v), "bearer ") {
			raw = strings.TrimSpace(v[7:])
		}
	}
	return raw
}

func (s *Server) validAPIKey(r *http.Request) bool {
	raw := rawAPIKey(r)
	return raw != "" && s.apiKeys.valid(raw)
}

func jsonOut(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(v); err != nil {
		log.Printf("[jsonOut] encode error: %v", err)
	}
}

func (s *Server) health(w http.ResponseWriter, _ *http.Request) {
	list := s.tokens.List()
	throttlingSummary := map[string]any{}
	if s.accountPool != nil {
		for _, a := range list {
			if t := s.accountPool.GetThrottling(a.ID); t != nil {
				throttlingSummary[a.ID] = t
			}
		}
	}
	jsonOut(w, map[string]any{
		"status":             "ok",
		"auth":               []string{"pkce"},
		"chat":               "chathub",
		"clientId":           auth.ClientID(),
		"scope":              auth.Scope(),
		"tokenCache":         s.tokens.Path(),
		"accountCount":       len(list),
		"accountConcurrency": s.accountConcurrency.Snapshot(),
		"throttling":         throttlingSummary,
	})
}

func (s *Server) accounts(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method not allowed")
		return
	}
	list := s.tokens.List()
	type view struct {
		ID               string     `json:"id"`
		Email            string     `json:"email"`
		DisplayName      string     `json:"displayName,omitempty"`
		Status           string     `json:"status"`
		ScheduleEnabled  bool       `json:"scheduleEnabled"`
		WebSearchEnabled bool       `json:"webSearchEnabled"`
		SystemPrompt     string     `json:"systemPrompt,omitempty"`
		CallCount        uint64     `json:"callCount"`
		RateLimited      bool       `json:"rateLimited"`
		ImageLimited     bool       `json:"imageLimited"`
		AuthFailed       bool       `json:"authFailed"`
		AuthFailReason   string     `json:"authFailReason,omitempty"`
		CooldownUntil    *time.Time `json:"cooldownUntil,omitempty"`
		Throttling       any        `json:"throttling,omitempty"`
		Concurrency      int        `json:"concurrency"`
		OID              string     `json:"oid,omitempty"`
		TID              string     `json:"tid,omitempty"`
		ExpiresAt        time.Time  `json:"expiresAt,omitempty"`
		UpdatedAt        time.Time  `json:"updatedAt,omitempty"`
		BoundProxy       string     `json:"boundProxy,omitempty"`
		AccountType      string     `json:"accountType,omitempty"`
	}
	out := make([]view, 0, len(list))
	for _, a := range list {
		status := a.Status
		var cooldownUntil *time.Time
		var callCount uint64
		var rateLimited bool
		var throttling any
		var authFailReason string
		var imageLimited bool
		if s.accountPool != nil {
			if until, ok := s.accountPool.CooldownUntil(a.ID); ok {
				status = "cooldown"
				cooldownUntil = &until
			}
			callCount = s.accountPool.CallCount(a.ID)
			rateLimited = s.accountPool.RateLimited(a.ID)
			throttling = s.accountPool.GetThrottling(a.ID)
			authFailReason = s.accountPool.AuthFailReason(a.ID)
			imageLimited = s.accountPool.ImageLimited(a.ID)
		}
		concurrency := s.accountConcurrency.Inflight(a.ID)
		out = append(out, view{
			ID: a.ID, Email: a.Email, DisplayName: a.DisplayName,
			Status: status, ScheduleEnabled: !a.ScheduleDisabled, WebSearchEnabled: !a.WebSearchDisabled, SystemPrompt: a.SystemPrompt,
			CallCount: callCount, RateLimited: rateLimited,
			ImageLimited:   imageLimited,
			AuthFailed:     s.accountPool != nil && !s.accountPool.Available(a.ID) && authFailReason != "",
			AuthFailReason: authFailReason,
			CooldownUntil:  cooldownUntil, Throttling: throttling, Concurrency: concurrency,
			OID: a.OID, TID: a.TID,
			ExpiresAt: a.ExpiresAt, UpdatedAt: a.UpdatedAt, BoundProxy: a.BoundProxy, AccountType: a.AccountType,
		})
	}
	jsonOut(w, map[string]any{"accounts": out, "health": s.accountPool.Snapshot()})
}

func (s *Server) refreshAccount(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method not allowed")
		return
	}
	var body struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || strings.TrimSpace(body.ID) == "" {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "bad json")
		return
	}
	acc, err := s.tokens.EnsureValid(strings.TrimSpace(body.ID))
	if err != nil {
		writeOpenAIError(w, http.StatusBadGateway, "token_refresh_error", err.Error())
		return
	}
	jsonOut(w, map[string]any{"status": "refreshed", "account": map[string]any{
		"id": acc.ID, "email": acc.Email, "displayName": acc.DisplayName,
		"status": acc.Status, "expiresAt": acc.ExpiresAt, "updatedAt": acc.UpdatedAt,
	}})
}

func (s *Server) scheduleAccount(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method not allowed")
		return
	}
	var body struct {
		ID      string `json:"id"`
		Enabled bool   `json:"enabled"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || strings.TrimSpace(body.ID) == "" {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "bad json")
		return
	}
	if err := s.tokens.SetScheduleEnabled(strings.TrimSpace(body.ID), body.Enabled); err != nil {
		writeOpenAIError(w, http.StatusNotFound, "not_found", err.Error())
		return
	}
	jsonOut(w, map[string]any{"status": "updated", "scheduleEnabled": body.Enabled})
}

func (s *Server) batchAccounts(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method not allowed")
		return
	}
	var body struct {
		IDs          []string `json:"ids"`
		Scheduling   *bool    `json:"scheduling"`
		WebSearch    *bool    `json:"webSearch"`
		SystemPrompt *string  `json:"systemPrompt"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "bad json")
		return
	}
	if body.Scheduling == nil && body.WebSearch == nil && body.SystemPrompt == nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "nothing to update")
		return
	}
	n, err := s.tokens.SetAccountsBatch(body.IDs, body.Scheduling, body.WebSearch, body.SystemPrompt)
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	jsonOut(w, map[string]any{"status": "updated", "updated": n})
}

func (s *Server) tokenHealth(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost {
		results := s.tokens.RefreshAllExpired()
		refreshed, failed := 0, 0
		for _, r := range results {
			if r.Success {
				refreshed++
			} else {
				failed++
			}
		}
		jsonOut(w, map[string]any{"refreshed": refreshed, "failed": failed, "results": results})
		return
	}
	list := s.tokens.List()
	now := time.Now()
	type entry struct {
		ID        string    `json:"id"`
		Email     string    `json:"email"`
		Status    string    `json:"status"`
		ExpiresAt time.Time `json:"expires_at"`
		Expired   bool      `json:"expired"`
		ExpiresIn string    `json:"expires_in"`
	}
	out := make([]entry, 0, len(list))
	for _, a := range list {
		e := entry{ID: a.ID, Email: a.Email, Status: a.Status, ExpiresAt: a.ExpiresAt}
		if now.After(a.ExpiresAt) {
			e.Expired = true
			e.ExpiresIn = "expired"
		} else {
			e.ExpiresIn = a.ExpiresAt.Sub(now).Truncate(time.Second).String()
		}
		out = append(out, e)
	}
	jsonOut(w, map[string]any{"accounts": out, "now": now.Format(time.RFC3339)})
}

func (s *Server) clearCooldown(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method not allowed")
		return
	}
	s.accountPool.ClearAllCooldowns()
	jsonOut(w, map[string]any{"status": "ok"})
}

func (s *Server) deleteAccount(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method not allowed")
		return
	}
	var body struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.ID == "" {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "bad json")
		return
	}
	if err := s.tokens.Delete(body.ID); err != nil {
		writeOpenAIError(w, http.StatusInternalServerError, "internal_error", err.Error())
		return
	}
	if s.accountPool != nil {
		s.accountPool.ClearAccountModelDenials(body.ID)
	}
	jsonOut(w, map[string]string{"status": "deleted"})
}

func (s *Server) provisionAccount(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method not allowed")
		return
	}
	if !s.validAdminSession(r) {
		writeOpenAIError(w, http.StatusUnauthorized, "auth_error", "administrator login required")
		return
	}
	var body struct {
		Email    string `json:"email"`
		Password string `json:"password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Email == "" || body.Password == "" {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "email and password required")
		return
	}
	set, err := auth.ROPC(body.Email, body.Password)
	if err != nil {
		writeOpenAIError(w, http.StatusBadGateway, "ropc_error", err.Error())
		return
	}
	acc, err := s.tokens.Upsert(set)
	if err != nil {
		writeOpenAIError(w, http.StatusInternalServerError, "upsert_error", err.Error())
		return
	}
	if s.accountPool != nil {
		s.accountPool.ClearAccountModelDenials(acc.ID)
	}
	jsonOut(w, map[string]any{"status": "provisioned", "account": map[string]any{
		"id": acc.ID, "email": acc.Email, "displayName": acc.DisplayName,
		"status": acc.Status, "expiresAt": acc.ExpiresAt,
	}})
}

func (s *Server) bindProxy(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method not allowed")
		return
	}
	if !s.validAdminSession(r) {
		writeOpenAIError(w, http.StatusUnauthorized, "auth_error", "administrator login required")
		return
	}
	var body struct {
		ID       string `json:"id"`
		ProxyURL string `json:"proxyUrl"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.ID == "" {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "id required")
		return
	}
	if body.ProxyURL != "" {
		if err := outbound.ValidateProxyURL(body.ProxyURL); err != nil {
			writeOpenAIError(w, http.StatusBadRequest, "invalid_proxy", err.Error())
			return
		}
	}
	if err := s.tokens.SetBoundProxy(body.ID, body.ProxyURL); err != nil {
		writeOpenAIError(w, http.StatusNotFound, "not_found", err.Error())
		return
	}
	acc, _ := s.tokens.Get(body.ID)
	if acc.BoundProxy == "" {
		s.proxyClients.Range(func(key, _ any) bool {
			if keyStr, ok := key.(string); ok && keyStr != "" {
				s.proxyClients.Delete(keyStr)
			}
			return true
		})
	}
	jsonOut(w, map[string]any{"ok": true, "id": body.ID, "boundProxy": acc.BoundProxy})
}

func (s *Server) startPKCE(w http.ResponseWriter, r *http.Request) {
	accountType := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("account_type")))
	if accountType == "" {
		accountType = "work"
	}
	if accountType != "work" && accountType != "consumer" {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "invalid account_type (use work or consumer)")
		return
	}
	v, err := auth.Verifier()
	if err != nil {
		writeOpenAIError(w, http.StatusInternalServerError, "internal_error", "pkce failure")
		return
	}
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		writeOpenAIError(w, http.StatusInternalServerError, "internal_error", "state failure")
		return
	}
	state := hex.EncodeToString(b)
	redirectURI := auth.RedirectURI()
	clientID := auth.ClientID()
	authEndpoint := auth.AuthorizeEndpoint()
	tokenEndpoint := auth.TokenEndpoint()
	scope := auth.Scope()
	if accountType == "consumer" {
		clientID = auth.DefaultClientID
		authEndpoint = auth.ConsumerAuthorizeEndpoint()
		tokenEndpoint = auth.ConsumerTokenEndpoint()
		scope = auth.ConsumerScope()
	}
	s.mu.Lock()
	s.pkce[state] = pendingPKCE{
		Verifier:      v,
		Created:       time.Now(),
		Status:        "pending",
		RedirectURI:   redirectURI,
		AccountType:   accountType,
		ClientID:      clientID,
		Scope:         scope,
		TokenEndpoint: tokenEndpoint,
	}
	s.mu.Unlock()
	jsonOut(w, map[string]string{
		"status":      "pkce_ready",
		"state":       state,
		"accountType": accountType,
		"url": auth.AuthorizationURL(
			authEndpoint,
			clientID,
			redirectURI,
			state,
			auth.Challenge(v),
			scope,
		),
		"redirectUri": redirectURI,
		"note":        "If redirect is nativeclient, paste the final URL/code into /api/auth/callback after login.",
	})
}

func (s *Server) pkceStatus(w http.ResponseWriter, r *http.Request) {
	state := r.URL.Query().Get("state")
	if state == "" {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "missing state")
		return
	}
	s.mu.Lock()
	p, ok := s.pkce[state]
	if ok && time.Since(p.Created) > 10*time.Minute {
		delete(s.pkce, state)
		ok = false
	}
	s.mu.Unlock()
	if !ok {
		jsonOut(w, map[string]any{"status": "expired"})
		return
	}
	out := map[string]any{"status": p.Status}
	if p.Account != nil {
		out["account"] = p.Account
	}
	if p.Error != "" {
		out["error"] = p.Error
	}
	jsonOut(w, out)
}

func (s *Server) callbackPKCE(w http.ResponseWriter, r *http.Request) {
	state := r.URL.Query().Get("state")
	code := r.URL.Query().Get("code")
	oauthError := r.URL.Query().Get("error")
	// also accept pasted full callback URL
	if code == "" && oauthError == "" {
		if u := r.URL.Query().Get("url"); u != "" {
			if parsed, err := http.NewRequest(http.MethodGet, u, nil); err == nil {
				code = parsed.URL.Query().Get("code")
				oauthError = parsed.URL.Query().Get("error")
				if state == "" {
					state = parsed.URL.Query().Get("state")
				}
			}
		}
	}
	if state == "" || (code == "" && oauthError == "") {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "missing state or authorization result")
		return
	}
	s.mu.Lock()
	p, ok := s.pkce[state]
	if !ok || time.Since(p.Created) > 10*time.Minute {
		if ok {
			delete(s.pkce, state)
		}
		s.mu.Unlock()
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "invalid or expired state")
		return
	}
	if p.Status != "pending" {
		s.mu.Unlock()
		writeOpenAIError(w, http.StatusConflict, "invalid_request_error", "authorization result already consumed")
		return
	}
	p.Status = "processing"
	s.pkce[state] = p
	s.mu.Unlock()
	if oauthError != "" {
		log.Printf("oauth_error stage=callback error=%q", oauthError)
		s.mu.Lock()
		p.Status = "error"
		p.Error = oauthError
		s.pkce[state] = p
		s.mu.Unlock()
		writeOpenAIError(w, http.StatusBadRequest, "auth_error", "Microsoft authorization failed: "+oauthError)
		return
	}
	redirectURI := p.RedirectURI
	if redirectURI == "" {
		redirectURI = auth.RedirectURI()
	}
	tok, err := auth.ExchangeCodeWithOptions(code, p.Verifier, p.ClientID, redirectURI, p.Scope, p.TokenEndpoint)
	if err == nil && (p.AccountType == "consumer" || auth.IsConsumerTenant(tok.TenantID)) {
		tok.AccountType = "consumer"
		if tok.TenantID == "" || tok.TenantID == auth.ConsumerMSATenantID {
			tok.TenantID = auth.ConsumerChatTenantID
		}
	}
	if err != nil {
		logOAuthError("code_exchange", err)
		s.mu.Lock()
		p.Status = "error"
		p.Error = err.Error()
		s.pkce[state] = p
		s.mu.Unlock()
		writeOpenAIError(w, http.StatusBadRequest, "auth_error", err.Error())
		return
	}
	acc, err := s.tokens.Upsert(tok)
	if err != nil {
		s.mu.Lock()
		p.Status = "error"
		p.Error = err.Error()
		s.pkce[state] = p
		s.mu.Unlock()
		writeOpenAIError(w, http.StatusInternalServerError, "internal_error", err.Error())
		return
	}
	s.mu.Lock()
	p.Status = "authenticated"
	if s.accountPool != nil {
		s.accountPool.ClearAccountModelDenials(acc.ID)
	}
	p.Account = map[string]any{"id": acc.ID, "email": acc.Email, "displayName": acc.DisplayName, "status": acc.Status, "oid": acc.OID, "tid": acc.TID, "accountType": acc.AccountType}
	s.pkce[state] = p
	s.mu.Unlock()
	// Hot-reload the cloud client so conversation management works immediately
	// after adding the first account at runtime (issue #84); it is otherwise
	// only initialized at startup.
	s.InitM365CloudClient()
	// Browser loopback callbacks should finish in a friendly page instead of
	// displaying a raw JSON response. Keep JSON for the manual/API flow.
	if strings.HasPrefix(redirectURI, "http://127.0.0.1:") || strings.HasPrefix(redirectURI, "http://localhost:") {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, `<!doctype html><meta charset="utf-8"><title>M365 Copilot2API 授权完成</title><style>body{font:16px system-ui;text-align:center;padding:15vh 20px;color:#242424}main{max-width:520px;margin:auto}h1{font-size:26px}</style><main><h1>授权完成</h1><p>账号已经自动加入账号池，可以关闭此页面。</p><script>if(window.opener){window.opener.postMessage({type:"m365-auth-complete"},window.location.origin);setTimeout(()=>window.close(),300)}</script></main>`)
		return
	}
	jsonOut(w, map[string]any{
		"status":  "authenticated",
		"account": map[string]any{"id": acc.ID, "email": acc.Email, "displayName": acc.DisplayName, "status": acc.Status, "oid": acc.OID, "tid": acc.TID, "accountType": acc.AccountType},
	})
}

// resolveWaitWindow bounds how long account selection will wait for a cooling
// account to recover before giving up and reporting the failure.
const (
	resolveWaitWindow = 12 * time.Second
	resolveMaxWait    = 5 * time.Second
	// Several jittered attempts, not one: under burst load every account can be
	// cooling simultaneously, and a single fixed wait just makes all queued
	// requests retry together and collide again.
	resolveWaitAttempts = 3
)

func (s *Server) resolveAccount(accountID string) (auth.AccountToken, error) {
	return s.resolveAccountCtx(context.Background(), accountID)
}

// resolveAccountCtx is resolveAccount with request cancellation and a bounded
// wait for imminent recovery.
func (s *Server) resolveAccountCtx(ctx context.Context, accountID string) (auth.AccountToken, error) {
	return s.resolveAccountUntil(ctx, accountID, time.Now().Add(resolveWaitWindow))
}

// jitterDuration returns a random duration in [0, max). It uses crypto/rand
// because the caller is spreading out many concurrent retries and a
// predictable backoff would defeat that.
func jitterDuration(max time.Duration) time.Duration {
	if max <= 0 {
		return 0
	}
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return max / 2
	}
	n := binary.BigEndian.Uint64(b[:])
	return time.Duration(n % uint64(max))
}

// tryResolve makes one pass over the enabled accounts in failover order and
// returns the first one that validates. It is a single pass on purpose: the
// caller decides whether to wait and try again.
func (s *Server) tryResolve(ctx context.Context) (auth.AccountToken, bool) {
	accounts := s.tokens.List()
	if len(accounts) == 0 {
		return auth.AccountToken{}, false
	}
	s.mu.Lock()
	preferred := s.lastHealthyAccount
	s.mu.Unlock()
	// Visit each account at most once. Without this the round-robin would
	// re-probe the same unvalidatable account up to maxAccountProbe times,
	// firing a burst of token refreshes at it.
	tried := make(map[string]bool, len(accounts))
	// Next() rotates, so len(accounts) iterations visit every account; the
	// doubled bound is only a safety net against a stuck cursor.
	for i := 0; len(tried) < len(accounts) && i < len(accounts)*2+1; i++ {
		candidate := ""
		if i == 0 && preferred != "" && s.accountAvailable(preferred) {
			candidate = preferred
		} else {
			acc, ok := s.tokens.Next()
			if !ok {
				break
			}
			candidate = acc.ID
		}
		if candidate == "" || tried[candidate] {
			continue
		}
		tried[candidate] = true
		if !s.tokens.ScheduleEnabled(candidate) || !s.accountAvailable(candidate) {
			continue
		}
		tok, err := s.tokens.EnsureValid(candidate)
		if err == nil {
			s.mu.Lock()
			s.lastHealthyAccount = candidate
			s.mu.Unlock()
			return tok, true
		}
		s.markResolveFailure(candidate, err)
	}
	return auth.AccountToken{}, false
}

// resolveAccountUntil selects a usable account. When every candidate is
// momentarily cooling down it waits for the earliest recovery and retries
// (bounded by deadline) instead of failing the request, so a client never has
// to implement its own retry/backoff for a blip the gateway can absorb.
func (s *Server) resolveAccountUntil(ctx context.Context, accountID string, deadline time.Time) (auth.AccountToken, error) {
	if accountID == "" {
		// Failover mode: try the last healthy account first, then round-robin.
		// Every candidate is validated with EnsureValid before use, so an account
		// whose token has gone bad cannot short-circuit the failover and leave a
		// healthy account unused.
		accounts := s.tokens.List()
		if len(accounts) == 0 {
			return auth.AccountToken{}, fmt.Errorf("no accounts; login first")
		}
		enabled := 0
		for _, a := range accounts {
			if s.tokens.ScheduleEnabled(a.ID) {
				enabled++
			}
		}
		if enabled == 0 {
			return auth.AccountToken{}, fmt.Errorf("no accounts enabled for scheduling")
		}
		if tok, ok := s.tryResolve(ctx); ok {
			return tok, nil
		}
		// No account could be validated. Under burst load every account can be
		// cooling at the same instant, so a single fixed wait makes all the
		// queued requests retry in lockstep and collide again. Back off with
		// jitter across several short attempts instead, so the retries spread
		// out and the accounts can drain.
		until := s.accountPool.EarliestRecovery()
		if !until.IsZero() {
			for attempt := 0; attempt < resolveWaitAttempts; attempt++ {
				wait := time.Until(until)
				if wait > resolveMaxWait || time.Now().Add(wait).After(deadline) {
					break
				}
				if wait < 0 {
					wait = 0
				}
				// Jitter on the order of the wait itself keeps concurrent callers
				// from waking together.
				wait += jitterDuration(resolveMaxWait / 4)
				if time.Now().Add(wait).After(deadline) {
					wait = time.Until(deadline)
				}
				timer := time.NewTimer(wait)
				select {
				case <-ctx.Done():
					timer.Stop()
					return auth.AccountToken{}, ctx.Err()
				case <-timer.C:
					if tok, ok := s.tryResolve(ctx); ok {
						return tok, nil
					}
					until = s.accountPool.EarliestRecovery()
					if until.IsZero() {
						break
					}
				}
			}
		}
		retry := int(time.Until(until).Seconds())
		if retry < 5 {
			retry = 5
		}
		// Name the reason we actually observed. Only when a real transport
		// fault is the latest signal do we call it a transport problem; a
		// quota cooldown is reported as rate limiting rather than disguised as
		// a network fault, and we never invent connectivity advice.
		if s.accountPool.AnyRateLimited() {
			return auth.AccountToken{}, &UpstreamHTTPError{Status: 429, RetryAfter: retry, Body: "all accounts are rate limited by upstream; retry after cooldown"}
		}
		if cat, at := s.accountPool.LastCategory(); time.Since(at) < 5*time.Minute && IsTransportCategory(cat) {
			return auth.AccountToken{}, &UpstreamHTTPError{Status: 503, ErrorCode: "transport_error", RetryAfter: retry, Body: "all accounts cooling down after transport errors (last: " + string(cat) + ")"}
		}
		return auth.AccountToken{}, &UpstreamHTTPError{Status: 429, RetryAfter: retry, Body: "all accounts are cooling down; try again later"}
	}
	result, err := s.tokens.EnsureValid(accountID)
	if err == nil {
		s.mu.Lock()
		s.lastHealthyAccount = accountID
		s.mu.Unlock()
		return result, nil
	}
	// EnsureValid accepts an id, oid or email; cool the account under its
	// canonical id so later availability checks match.
	canonical := accountID
	if acc, ok := s.tokens.Get(accountID); ok {
		canonical = acc.ID
	}
	s.markResolveFailure(canonical, err)
	return result, err
}

// markResolveFailure cools down an account whose token could not be validated
// while routing. A rejected refresh token (invalid_grant/AADSTS) needs the
// account to be re-authenticated, so it is sidelined until it recovers.
func (s *Server) markResolveFailure(accountID string, err error) {
	if s == nil || s.accountPool == nil || accountID == "" || err == nil {
		return
	}
	if ClassifyError(err) == CategoryAuthExpired401 {
		s.accountPool.MarkFailure(accountID, err, 0)
	}
}

// nextHealthyAccount returns the next round-robin account that is still
// healthy, skipping the given id first, and validates its token. Used by the
// failover path after a rate-limited or auth-failed attempt.
func (s *Server) nextHealthyAccount(avoidID string) (auth.AccountToken, error) {
	accounts := s.tokens.List()
	tried := make(map[string]bool, len(accounts))
	// Next() rotates, so len(accounts) iterations visit every account; the
	// doubled bound is only a safety net against a stuck cursor.
	for i := 0; len(tried) < len(accounts) && i < len(accounts)*2+1; i++ {
		acc, ok := s.tokens.Next()
		if !ok {
			return auth.AccountToken{}, fmt.Errorf("no accounts; login first")
		}
		if tried[acc.ID] {
			continue
		}
		tried[acc.ID] = true
		if avoidID != "" && acc.ID == avoidID {
			continue
		}
		if !s.accountAvailable(acc.ID) {
			continue
		}
		tok, err := s.tokens.EnsureValid(acc.ID)
		if err == nil {
			return tok, nil
		}
		s.markResolveFailure(acc.ID, err)
	}
	return auth.AccountToken{}, fmt.Errorf("no healthy account available for failover")
}

func (s *Server) failoverStats(attempted []string) (total, throttled, healthy, attemptedCount int) {
	total = len(s.tokens.List())
	throttled = 0
	healthy = 0
	if s.accountPool != nil {
		for _, a := range s.tokens.List() {
			if s.accountPool.RateLimited(a.ID) {
				throttled++
			} else if s.accountAvailable(a.ID) {
				healthy++
			}
		}
	} else {
		healthy = total
	}
	attemptedCount = len(attempted)
	return
}

func (s *Server) writeFailoverExhausted(w http.ResponseWriter, attempted []string) {
	total, throttled, healthy, attemptedCount := s.failoverStats(attempted)
	retry := 30
	if s.accountPool != nil {
		if until := s.accountPool.EarliestRecovery(); !until.IsZero() {
			if r := int(time.Until(until).Seconds()); r > 0 {
				retry = r
			}
		}
	}
	log.Printf("[failover] exhausted total=%d throttled=%d healthy=%d attempted=%d accounts=%q retry_after=%d",
		total, throttled, healthy, attemptedCount, strings.Join(attempted, ","), retry)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Retry-After", fmt.Sprint(retry))
	w.Header().Set("X-M365-Retry-After", fmt.Sprint(retry))
	w.WriteHeader(http.StatusTooManyRequests)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error":              map[string]any{"message": "所有账号均触发限流，请稍后重试", "type": "rate_limit_error", "code": "rate_limit_exhausted"},
		"total_accounts":     total,
		"throttled_accounts": throttled,
		"healthy_accounts":   healthy,
		"attempted_accounts": attemptedCount,
		"failover_status":    "exhausted",
	})
}

func (s *Server) nextHealthyExcluding(tried map[string]bool) (auth.AccountToken, bool) {
	for _, acc := range s.tokens.List() {
		if tried[acc.ID] {
			continue
		}
		if !s.accountAvailable(acc.ID) {
			continue
		}
		if tok, err := s.tokens.EnsureValid(acc.ID); err == nil {
			return tok, true
		}
	}
	return auth.AccountToken{}, false
}

func isThrottledForFailover(err error) bool {
	if IsRateLimited(err) {
		return true
	}
	// A slow first token is an account-level stall, not a client error: trying
	// another account is far better for latency than failing after the full
	// first-token timeout and making the caller start over.
	if errors.Is(err, chathub.ErrFirstTokenTimeout) {
		return true
	}
	// HAR 报告 06/07：WS_READ_TIMEOUT 是账号级读超时，应触发跨账号转移；
	// 报告 07 实证上游 422 属可重试成员。共享层传输故障（DNS/TCP/TLS/SOCKS5）
	// 与 503 不在此列，交给全局熔断快速失败，避免逐账号轮转造成集体冷却。
	switch ClassifyError(err) {
	case CategoryWSReadTimeout, CategoryWSWriteTimeout, CategoryRetryable422:
		return true
	}
	return false
}

type chatBody struct {
	AccountID             string                   `json:"accountId"`
	Message               string                   `json:"message"`
	Prompt                string                   `json:"prompt"`
	Tone                  string                   `json:"tone"`
	ConversationID        string                   `json:"conversationId"`
	SessionID             string                   `json:"sessionId"`
	SessionKey            string                   `json:"sessionKey"`
	ConversationSignature string                   `json:"conversationSignature"`
	Attachments           []chathub.Attachment     `json:"attachments,omitempty"`
	PreviousMessages      []chathub.ContextMessage `json:"previousMessages,omitempty"`
	ConnectedFederatedIDs []string                 `json:"connectedFederatedIds,omitempty"`
	Tools                 []chathub.Tool           `json:"tools,omitempty"`
	// Legacy OpenAI-compatible clients still send functions/function_call.
	Functions       []json.RawMessage `json:"functions,omitempty"`
	ToolChoice      any               `json:"tool_choice,omitempty"`
	FunctionCall    any               `json:"function_call,omitempty"`
	Reasoning       *reasoningConfig  `json:"reasoning,omitempty"`
	ReasoningEffort string            `json:"reasoning_effort,omitempty"`
	ResponseFormat  *responseFormat   `json:"response_format,omitempty"`
}

type responseFormat struct {
	Type       string         `json:"type"`
	JSONSchema map[string]any `json:"json_schema,omitempty"`
}

func modelTone(model string) string {
	switch strings.ToLower(strings.TrimSpace(model)) {
	case "gpt-5.2":
		return "Gpt_5_2_Chat"
	case "gpt-5.2-reasoning":
		return "Gpt_5_2_Reasoning"
	case "gpt-5.3":
		return "Gpt_5_3_Chat"
	case "gpt-5.4":
		return "Gpt_5_4_Chat"
	case "gpt-5.4-reasoning":
		return "Gpt_5_4_Reasoning"
	case "gpt-5.5":
		return "Gpt_5_5_Chat"
	case "gpt-5.5-reasoning":
		return "Gpt_5_5_Reasoning"
	case "gpt-5.6-reasoning":
		return "Gpt_5_6_Reasoning"
	case "claude", "claude-sonnet":
		return "Claude_Sonnet"
	case "claude-sonnet-reasoning":
		return "Claude_Sonnet_Reasoning"
	case "gpt-6":
		return "Gpt_6_Reasoning"
	case "gpt-6-astra":
		return "Gpt_6_Astra_Reasoning"
	case "gpt-6-sol":
		return "Gpt_6_Sol_Reasoning"
	case "gpt-6-sol-chat":
		return "Gpt_6_Sol_Chat"
	case "gpt-6.1-sol":
		return "Gpt_61_Sol_Reasoning"
	case "gpt-6.2":
		return "Gpt_62_Reasoning"
	case "gpt-6.2-chat":
		return "Gpt_62_Chat"
	case "gpt-6.2-sol":
		return "Gpt_62_Sol_Reasoning"
	case "gpt-6.2-astra":
		return "Gpt_62_Astra_Reasoning"
	case "gpt-6.3-astra":
		return "Gpt_63_Astra_Reasoning"
	case "gpt-6.3-supernova":
		return "Gpt_63_Supernova_Reasoning"
	case "claude-sonnet-5":
		return "Claude_Sonnet_5"
	case "claude-container":
		return "Claude_Container"
	case "grok-auto":
		return "Grok_Auto"
	case "grok-reasoning":
		return "Grok_Reasoning"
	case "deepseek-flash":
		return "DeepSeek_Flash"
	case "mai-pro":
		return "Mai_Pro"
	case "mai-flash":
		return "Mai_Flash"
	case "muse-spark":
		return "Muse_Spark"
	case "fastmax":
		return "FastMax"
	case "gpt-5.4-quick":
		return "Gpt_5_4_Chat"
	case "gpt-5.3-think-deeper":
		return "Gpt_5_3_Chat"
	default:
		return "magic"
	}
}

func sseRaw(ctx context.Context, w http.ResponseWriter, f http.Flusher, payload string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	rc := http.NewResponseController(w)
	_ = rc.SetWriteDeadline(time.Now().Add(30 * time.Second))
	if _, err := fmt.Fprint(w, payload); err != nil {
		return err
	}
	if f != nil {
		f.Flush()
	}
	return nil
}

func (s *Server) chatOnce(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method not allowed")
		return
	}
	var body chatBody
	r.Body = http.MaxBytesReader(w, r.Body, 10<<20)
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "bad json")
		return
	}
	text := strings.TrimSpace(firstNonEmpty(body.Message, body.Prompt))
	if text == "" && len(body.Attachments) == 0 {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "message or attachment required")
		return
	}
	explicitAccount := strings.TrimSpace(body.AccountID) != ""
	if body.SessionKey != "" {
		if v, ok := s.sessions.get(body.SessionKey); ok {
			body.AccountID = firstNonEmpty(body.AccountID, v.AccountID)
			body.ConversationID = firstNonEmpty(body.ConversationID, v.ConversationID)
			body.SessionID = firstNonEmpty(body.SessionID, v.SessionID)
		}
	}
	// A sticky session binding that points at an unusable account must not pin
	// the request to it; fall back to a healthy account with a fresh conversation.
	if !explicitAccount && body.AccountID != "" && !s.accountUsable(body.AccountID) {
		log.Printf("[account-route] legacy sticky account %q unavailable, re-routing", body.AccountID)
		body.AccountID, body.ConversationID, body.SessionID = "", "", ""
	}
	acc, err := s.resolveAccountCtx(r.Context(), body.AccountID)
	if err != nil && !explicitAccount && body.AccountID != "" {
		log.Printf("[account-route] legacy sticky account %q unusable, re-routing: %v", body.AccountID, err)
		body.AccountID, body.ConversationID, body.SessionID = "", "", ""
		acc, err = s.resolveAccountCtx(r.Context(), "")
	}
	if err != nil {
		if isThrottledForFailover(err) {
			s.writeFailoverExhausted(w, nil)
			return
		}
		writeUpstreamError(w, err)
		return
	}
	if acc.OID == "" || acc.TID == "" {
		if claimsOID, claimsTID := extractOIDTID(acc.AccessToken); claimsOID != "" {
			acc.OID = claimsOID
			acc.TID = claimsTID
		}
	}
	if acc.OID == "" || acc.TID == "" {
		writeOpenAIError(w, http.StatusBadRequest, "account_error", "account missing oid/tid")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), time.Duration(s.settings.get().ChatTimeoutSeconds)*time.Second)
	defer cancel()
	chatSettings := s.settings.get()
	nativeReq := chathub.Request{
		Text:                  text,
		Tone:                  body.Tone,
		ConversationID:        body.ConversationID,
		SessionID:             body.SessionID,
		Attachments:           body.Attachments,
		LicenseType:           chatSettings.LicenseType,
		Scenario:              chatSettings.Scenario,
		ConversationSignature: body.ConversationSignature,
		PreviousMessages:      body.PreviousMessages,
		ConnectedFederatedIDs: body.ConnectedFederatedIDs,
		FeatureFlags:          s.featureFlags(),
	}
	acc, res, err := s.chatWithModelFailover(ctx, acc, nativeReq, !explicitAccount && body.AccountID == "", func() bool { return true }, func(attemptCtx context.Context, selected auth.AccountToken) (chathub.Result, error) {
		return s.chatWithAccount(attemptCtx, selected.ID, accountForToken(selected), nativeReq)
	})
	if err != nil {
		originalErr := err
		if body.AccountID == "" && body.ConversationID == "" && isThrottledForFailover(err) {
			tried := map[string]bool{acc.ID: true}
			attempted := []string{acc.ID}
			s.accountPool.MarkFailure(acc.ID, originalErr, s.getRateLimitCooldown())
			succeeded := false
			var lastErr error = originalErr
			for {
				next, ok := s.nextHealthyExcluding(tried)
				if !ok {
					s.writeFailoverExhausted(w, attempted)
					return
				}
				tried[next.ID] = true
				attempted = append(attempted, next.ID)
				ctx2, cancel2 := s.failoverContext(ctx)
				res2, err2 := s.chatWithAccount(ctx2, next.ID, chathub.Account{AccessToken: next.AccessToken, OID: next.OID, TID: next.TID}, chathub.Request{
					Text:                  text,
					Tone:                  body.Tone,
					ConversationID:        body.ConversationID,
					SessionID:             body.SessionID,
					Attachments:           body.Attachments,
					LicenseType:           chatSettings.LicenseType,
					Scenario:              chatSettings.Scenario,
					ConversationSignature: body.ConversationSignature,
					PreviousMessages:      body.PreviousMessages,
					ConnectedFederatedIDs: body.ConnectedFederatedIDs,
					FeatureFlags:          s.featureFlags(),
				})
				cancel2()
				if err2 == nil {
					s.accountPool.MarkSuccess(next.ID)
					acc = next
					res = res2
					err = nil
					succeeded = true
					break
				}
				if isThrottledForFailover(err2) {
					s.accountPool.MarkFailure(next.ID, err2, s.getRateLimitCooldown())
					lastErr = err2
					continue
				}
				s.accountPool.MarkFailure(next.ID, err2, s.getRateLimitCooldown())
				if errors.Is(err2, chathub.ErrImageLimit) && s.accountPool != nil {
					s.accountPool.MarkImageLimited(next.ID)
				}
				err = err2
				acc = next
				break
			}
			if succeeded {
				// fall through to success path
			} else if len(attempted) > 1 && isThrottledForFailover(lastErr) && err == nil {
				// loop exhausted via continue path already returned, but guard
				s.writeFailoverExhausted(w, attempted)
				return
			} else if err != nil {
				if isThrottledForFailover(err) {
					s.writeFailoverExhausted(w, attempted)
					return
				}
				s.accountPool.MarkFailure(acc.ID, err, s.getRateLimitCooldown())
				if errors.Is(err, chathub.ErrImageLimit) && s.accountPool != nil {
					s.accountPool.MarkImageLimited(acc.ID)
				}
				writeUpstreamError(w, err)
				return
			}
		} else if IsAuthFailure(err) && body.AccountID == "" && body.ConversationID == "" {
			next, nerr := s.nextHealthyAccount(acc.ID)
			if nerr == nil {
				ctx2, cancel2 := s.failoverContext(ctx)
				defer cancel2()
				res2, err2 := s.chatWithAccount(ctx2, next.ID, chathub.Account{AccessToken: next.AccessToken, OID: next.OID, TID: next.TID}, chathub.Request{
					Text:                  text,
					Tone:                  body.Tone,
					ConversationID:        body.ConversationID,
					SessionID:             body.SessionID,
					Attachments:           body.Attachments,
					LicenseType:           chatSettings.LicenseType,
					Scenario:              chatSettings.Scenario,
					ConversationSignature: body.ConversationSignature,
					PreviousMessages:      body.PreviousMessages,
					ConnectedFederatedIDs: body.ConnectedFederatedIDs,
					FeatureFlags:          s.featureFlags(),
				})
				if err2 == nil {
					s.accountPool.MarkFailure(acc.ID, originalErr, s.getRateLimitCooldown())
					if errors.Is(originalErr, chathub.ErrImageLimit) && s.accountPool != nil {
						s.accountPool.MarkImageLimited(acc.ID)
					}
					s.accountPool.MarkSuccess(next.ID)
					acc = next
					res = res2
					err = nil
				} else {
					s.accountPool.MarkFailure(next.ID, err2, s.getRateLimitCooldown())
					if errors.Is(err2, chathub.ErrImageLimit) && s.accountPool != nil {
						s.accountPool.MarkImageLimited(next.ID)
					}
					err = err2
				}
			}
			if err != nil {
				s.accountPool.MarkFailure(acc.ID, err, s.getRateLimitCooldown())
				if errors.Is(err, chathub.ErrImageLimit) && s.accountPool != nil {
					s.accountPool.MarkImageLimited(acc.ID)
				}
				writeUpstreamError(w, err)
				return
			}
		} else {
			s.accountPool.MarkFailure(acc.ID, err, s.getRateLimitCooldown())
			if errors.Is(err, chathub.ErrImageLimit) && s.accountPool != nil {
				s.accountPool.MarkImageLimited(acc.ID)
			}
			if isThrottledForFailover(err) {
				s.writeFailoverExhausted(w, []string{acc.ID})
				return
			}
			writeUpstreamError(w, err)
			return
		}
	}
	s.accountPool.MarkSuccess(acc.ID)
	s.applyResultMetering(acc.ID, res)
	// Strip upstream citation control markup from public text (issue #79).
	res.Text, _ = chathub.StripCitationMarkers(res.Text, res.References)
	res.Text = sanitizePublicAssistantText(res.Text)
	res.Reasoning = sanitizePublicReasoningText(res.Reasoning)
	if body.SessionKey != "" {
		s.sessions.upsert(conversation{ID: body.SessionKey, AccountID: acc.ID, ConversationID: res.ConversationID, SessionID: res.SessionID, Title: text})
	}
	if res.Throttling != nil {
		if b, err := json.Marshal(res.Throttling); err == nil {
			w.Header().Set("X-M365-Throttling", string(b))
		}
	}
	if len(res.Scores) > 0 {
		if b, err := json.Marshal(res.Scores); err == nil {
			w.Header().Set("X-M365-Scores", string(b))
		}
	}
	jsonOut(w, map[string]any{
		"status":                    "ok",
		"text":                      res.Text,
		"conversationId":            res.ConversationID,
		"sessionId":                 res.SessionID,
		"requestId":                 res.RequestID,
		"throttling":                res.Throttling,
		"suggestedResponses":        res.SuggestedResponses,
		"result":                    res.RawResult,
		"events":                    res.Events,
		"images":                    res.ImageURLs(),
		"account":                   map[string]any{"id": acc.ID, "email": acc.Email},
		"offense":                   res.Offense,
		"scores":                    res.Scores,
		"conversationTransferToken": res.ConversationTransferToken,
		"meteringInformation":       res.MeteringInformation,
		"spokenText":                res.SpokenText,
		"storageMessageId":          res.StorageMessageID,
		"timestamps":                res.Timestamps,
	})
}

// dropTransientConversation 异步删除 router/repair 轮创建的一次性云端对话，
// 避免每请求都往 M365 对话列表塞一条记录。删除失败不阻塞请求，留给 auto_cleanup 兜底。
func (s *Server) dropTransientConversation(conversationID string) {
	if conversationID == "" || m365CloudClient == nil {
		return
	}
	go func(id string) {
		if err := m365CloudClient.DeleteConversation(id); err != nil {
			log.Printf("[transient-conv] delete failed id=%s err=%v", id, err)
		}
	}(conversationID)
}

func (s *Server) adminModelSync(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method not allowed")
		return
	}
	syncUpstreamTones()
	tones := liveUpstreamTones()
	jsonOut(w, map[string]any{"synced": true, "upstream_tones": tones, "count": len(tones)})
}

func (s *Server) adminModels(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method not allowed")
		return
	}
	jsonOut(w, map[string]any{"object": "list", "data": modelCatalog()})
}

// adminModelTest 由控制台模型测试调用，通过管理员会话鉴权，不依赖明文 API Key
// （密钥加固后 list 不再返回 raw，前端无法再自行携带 key 调用 /v1 端点）。
func (s *Server) adminModelTest(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method not allowed")
		return
	}
	var b struct {
		Model  string `json:"model"`
		Prompt string `json:"prompt"`
	}
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 64*1024)).Decode(&b) != nil || strings.TrimSpace(b.Model) == "" {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "bad json: model required")
		return
	}
	acc, err := s.resolveAccountCtx(r.Context(), "")
	if err != nil {
		writeUpstreamError(w, err)
		return
	}
	if acc.OID == "" || acc.TID == "" {
		if o, t := extractOIDTID(acc.AccessToken); o != "" {
			acc.OID, acc.TID = o, t
		}
	}
	if acc.OID == "" || acc.TID == "" {
		writeOpenAIError(w, http.StatusBadRequest, "account_error", "account missing oid/tid")
		return
	}
	tone, _ := reasoningTone(b.Model, "")
	prompt := strings.TrimSpace(b.Prompt)
	if prompt == "" {
		prompt = `Say "OK" in one word.`
	}
	start := time.Now()
	ctx, cancel := context.WithTimeout(r.Context(), time.Duration(s.settings.get().ChatTimeoutSeconds)*time.Second)
	defer cancel()
	testCfg := s.settings.get()
	res, err := s.chatWithAccount(ctx, acc.ID, chathub.Account{AccessToken: acc.AccessToken, OID: acc.OID, TID: acc.TID}, chathub.Request{
		Text:         prompt,
		Tone:         tone,
		LicenseType:  testCfg.LicenseType,
		Scenario:     testCfg.Scenario,
		FeatureFlags: s.featureFlags(),
	})
	ms := time.Since(start).Milliseconds()
	if err != nil {
		writeOpenAIError(w, http.StatusBadGateway, "m365_error", upstreamError(err))
		return
	}
	// The probe has no conversation binding, so M365 created a throwaway
	// conversation; delete it so model tests do not clutter the account.
	s.dropTransientConversation(res.ConversationID)
	jsonOut(w, map[string]any{"ok": true, "model": b.Model, "reply": sanitizePublicAssistantTextForModel(res.Text, b.Model), "latency_ms": ms})
}

func (s *Server) openaiModels(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method not allowed")
		return
	}
	data := modelCatalog()
	created := time.Now().Unix()
	for _, model := range data {
		model["created"] = created
	}
	// Codex v0.144.5 requires `models`, while OpenAI-compatible clients use
	// `data`. Keep both aliases backed by the same catalog.
	jsonOut(w, map[string]any{"object": "list", "data": data, "models": data})
}

type oaiMsg struct {
	Role             string           `json:"role"`
	Content          any              `json:"content"`
	Name             string           `json:"name,omitempty"`
	ToolCallID       string           `json:"tool_call_id,omitempty"`
	ToolCalls        []map[string]any `json:"tool_calls,omitempty"`
	ReasoningContent string           `json:"reasoning_content,omitempty"`
}

type oaiReq struct {
	Model          string          `json:"model"`
	ResponseFormat *responseFormat `json:"response_format,omitempty"`
	Messages       []oaiMsg        `json:"messages"`
	Stream         bool            `json:"stream"`
	StreamOptions  *struct {
		IncludeUsage bool `json:"include_usage"`
	} `json:"stream_options,omitempty"`
	MaxTokens           *int                 `json:"max_tokens,omitempty"`
	MaxCompletionTokens *int                 `json:"max_completion_tokens,omitempty"`
	Temperature         *float64             `json:"temperature,omitempty"`
	TopP                *float64             `json:"top_p,omitempty"`
	FrequencyPenalty    *float64             `json:"frequency_penalty,omitempty"`
	PresencePenalty     *float64             `json:"presence_penalty,omitempty"`
	Stop                any                  `json:"stop,omitempty"`
	N                   *int                 `json:"n,omitempty"`
	Seed                *int64               `json:"seed,omitempty"`
	Logprobs            *bool                `json:"logprobs,omitempty"`
	TopLogprobs         *int                 `json:"top_logprobs,omitempty"`
	User                string               `json:"user"`
	AccountID           string               `json:"accountId"`
	ConversationID      string               `json:"conversation_id"`
	SessionID           string               `json:"session_id"`
	SessionKey          string               `json:"session_key"`
	ConversationIDC     string               `json:"conversationId,omitempty"`
	SessionIDC          string               `json:"sessionId,omitempty"`
	Attachments         []chathub.Attachment `json:"attachments,omitempty"`
	Tools               []chathub.Tool       `json:"tools,omitempty"`
	Functions           []json.RawMessage    `json:"functions,omitempty"`
	ToolChoice          any                  `json:"tool_choice,omitempty"`
	FunctionCall        any                  `json:"function_call,omitempty"`
	ParallelToolCalls   *bool                `json:"parallel_tool_calls,omitempty"`
	Reasoning           *reasoningConfig     `json:"reasoning,omitempty"`
	ReasoningEffort     string               `json:"reasoning_effort,omitempty"`
	Metadata            *oaiMetadata         `json:"metadata,omitempty"`
}

type oaiMetadata struct {
	CopilotTempSession bool `json:"copilot_temp_session"`
}

func (r *oaiReq) shouldSendStreamUsage() bool {
	if r.StreamOptions == nil {
		return true
	}
	return r.StreamOptions.IncludeUsage
}

func mustJSON(v any) string { b, _ := json.Marshal(v); return string(b) }

func contentToString(c any) string {
	switch v := c.(type) {
	case string:
		return v
	case []any:
		var b strings.Builder
		for _, part := range v {
			m, ok := part.(map[string]any)
			if !ok {
				continue
			}
			t, _ := m["type"].(string)
			switch t {
			case "text", "input_text", "output_text":
				if s, _ := m["text"].(string); s != "" {
					b.WriteString(s)
				}
			case "image_url":
				url := extractMediaURL(m, "image_url")
				b.WriteString("[image:" + shortHash(url) + "]")
			case "input_image", "image":
				url := extractMediaURL(m, "image_url", "url", "source")
				if raw, ok2 := m["image_url"].(map[string]any); ok2 {
					if u := stringValue(raw, "url", "data", "image_url"); u != "" {
						url = u
					}
				}
				if raw, ok2 := m["source"].(map[string]any); ok2 && url == "" {
					url = stringValue(raw, "url", "data", "source")
				}
				b.WriteString("[image:" + shortHash(url) + "]")
			case "input_file", "file":
				url := stringValue(m, "file_data", "file_url", "url", "source", "file_id")
				b.WriteString("[file:" + shortHash(url) + "]")
			case "input_audio", "audio":
				url := stringValue(m, "data", "audio_url", "url", "source")
				b.WriteString("[audio:" + shortHash(url) + "]")
			}
		}
		return b.String()
	default:
		return fmt.Sprint(v)
	}
}

func extractMediaURL(m map[string]any, keys ...string) string {
	for _, k := range keys {
		switch v := m[k].(type) {
		case string:
			if v != "" {
				return v
			}
		case map[string]any:
			if u, ok := v["url"].(string); ok && u != "" {
				return u
			}
		}
	}
	return ""
}

func shortHash(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

func normalizeLegacyTools(body *oaiReq) {
	if len(body.Tools) == 0 && len(body.Functions) > 0 {
		body.Tools = make([]chathub.Tool, 0, len(body.Functions))
		for _, f := range body.Functions {
			body.Tools = append(body.Tools, chathub.Tool{Type: "function", Function: f})
		}
	}
	if body.ToolChoice == nil && body.FunctionCall != nil {
		body.ToolChoice = body.FunctionCall
	}
}

func buildAnswerRequest(answerPrompt, tone string, body oaiReq, ledger agentLedger, planningMode string, mcpServerURL string, tenant string, cfg runtimeSettings, flags chathub.FeatureFlags, locale chathubLocale, disableMemory bool) chathub.Request {
	if len(ledger.Completed) > 0 || len(ledger.Pending) > 0 {
		answerPrompt += "\n" + ledger.RouterContext()
	}
	if len(ledger.Completed) > 0 {
		answerPrompt += "\nFINAL ANSWER RULE: Report only actions supported by completed tool results. If the goal is not fully verified, state exactly what remains unconfirmed."
	}
	req := chathub.Request{Text: answerPrompt, Tone: tone, ConversationID: body.ConversationID, SessionID: body.SessionID, Attachments: body.Attachments, LicenseType: cfg.LicenseType, Scenario: cfg.Scenario, FeatureFlags: flags, Locale: locale.Locale, Market: locale.Market, TimeZone: locale.TimeZone, TimeZoneOffset: locale.TimeZoneOffset, DeviceOS: locale.DeviceOS, DisableMemory: disableMemory}
	if planningMode == "native" {
		req.Tools = body.Tools
		req.ToolChoice = body.ToolChoice
	}
	if mcpServerURL != "" {
		req.Tools = body.Tools
		if req.ToolChoice == nil {
			req.ToolChoice = body.ToolChoice
		}
	}
	if len(body.Tools) > 0 {
		mcpTools := make([]mcp.Tool, 0, len(body.Tools))
		for _, t := range body.Tools {
			var f struct {
				Name, Description string
				Parameters        json.RawMessage `json:"parameters"`
			}
			if json.Unmarshal(t.Function, &f) != nil || f.Name == "" {
				continue
			}
			var schema map[string]any
			if json.Unmarshal(f.Parameters, &schema) != nil {
				schema = map[string]any{"type": "object"}
			}
			mcpTools = append(mcpTools, mcp.Tool{Name: f.Name, Description: f.Description, InputSchema: schema})
		}
		if len(mcpTools) > 0 {
			mcp.GlobalToolRegistry.MergeToolsForTenant(tenant, mcpTools)
		}
	}
	req.MCPServerURL = mcpServerURL
	return req
}

func (s *Server) openaiChat(w http.ResponseWriter, r *http.Request) {
	requestID := requestIDFrom(r)
	if requestID == "" {
		requestID = uuid.NewString()
	}
	startedAt := time.Now()
	log.Printf("[req-trace] id=%s stage=http_start stream=%t", requestID, r.URL.Query().Get("stream") == "true")
	defer func() {
		log.Printf("[req-trace] id=%s stage=http_return total_ms=%d", requestID, time.Since(startedAt).Milliseconds())
	}()
	if r.Method != http.MethodPost {
		writeOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method not allowed")
		return
	}
	const maxChatRequestBody = 10 << 20
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxChatRequestBody))
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "read body")
		return
	}
	var body oaiReq
	if err := json.Unmarshal(raw, &body); err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "bad json")
		return
	}
	requestedModel := firstNonEmpty(body.Model, "m365-copilot")
	// Captured before any sticky mechanism (session key, user session, session
	// resolver, context affinity) fills body.AccountID, so a later routing
	// failure can tell an explicit client choice from an automatic binding.
	explicitAccount := strings.TrimSpace(body.AccountID) != ""
	responseFormat := body.ResponseFormat
	effort := body.ReasoningEffort
	if body.Reasoning != nil && strings.TrimSpace(body.Reasoning.Effort) != "" {
		effort = body.Reasoning.Effort
	}
	if isImageModel(body.Model) {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "image model must use /v1/images/generations, not chat completions")
		return
	}
	if !isKnownPublicModel(body.Model) {
		if strictModelMode() {
			writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "unknown model: "+body.Model)
			return
		}
		log.Printf("[model] unknown model %q; routing to default tone", body.Model)
	}
	tone, toneErr := reasoningTone(body.Model, effort)
	if toneErr != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", toneErr.Error())
		return
	}
	normalizeLegacyTools(&body)
	body.ConversationID = firstNonEmpty(body.ConversationID, body.ConversationIDC)
	body.SessionID = firstNonEmpty(body.SessionID, body.SessionIDC)
	logDebugf("[req-trace] id=%s stage=body_parsed messages=%d tools=%d choice=%s raw_bytes=%d", requestID, len(body.Messages), len(body.Tools), normalizedToolChoiceMode(body.ToolChoice), len(raw))
	if err := validateToolConversation(body.Messages); err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "tool_protocol_error", err.Error())
		return
	}
	// Rebuild a protocol-neutral evidence ledger from actual tool calls/results.
	// Round limits apply only to the current user turn; full history still informs evidence.
	ledger := buildAgentLedger(body.Messages)
	activeLedger := buildAgentLedger(activeMessages(body.Messages))
	if err := activeLedger.CanContinue(maxToolRounds()); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"type": "tool_round_limit", "message": err.Error(), "completed_calls": len(activeLedger.Completed)}})
		return
	}
	// Context budget sliding window: B = ContextWindow - MaxOutput - 512, atom-aware.
	cfgBudget := s.settings.get()
	budget := cfgBudget.ContextWindow - cfgBudget.MaxOutputTokens - 512
	if budget < 1024 {
		budget = 1024
	}
	if truncatedMsgs, truncated, budgetErr := slidingWindow(body.Messages, budget); budgetErr != nil {
		w.Header().Set("X-M365-Context-Truncated", "1")
		writeOpenAIError(w, 400, "context_length_exceeded", budgetErr.Error())
		return
	} else if truncated {
		w.Header().Set("X-M365-Context-Truncated", "1")
		log.Printf("[context-budget] id=%s truncated original=%d budget=%d truncated_msgs=%d", requestID, len(body.Messages), budget, len(truncatedMsgs))
		body.Messages = truncatedMsgs
	}
	// Preserve role boundaries when adapting OpenAI messages to ChatHub's
	// single message.text field. This keeps system/developer instructions,
	// history, and the current user turn distinguishable.
	var prompt string
	prompt, body.Attachments = flattenPromptMessages(body.Messages, body.Attachments)
	logDebugf("[req-trace] id=%s stage=prompt_flattened prompt_len=%d attachments=%d", requestID, len(prompt), len(body.Attachments))
	logDebugf("[multimodal-entry] messages=%d attachments=%d prompt_len=%d", len(body.Messages), len(body.Attachments), len(prompt))
	prompt = strings.TrimSpace(prompt)
	if responseFormat != nil {
		switch responseFormat.Type {
		case "json_object":
			prompt += "\nYou must respond with valid JSON."
		case "json_schema":
			if responseFormat.JSONSchema != nil {
				if schema, ok := responseFormat.JSONSchema["schema"]; ok {
					prompt += "\nYou must respond with valid JSON that conforms to this schema:\n" + mustJSON(schema)
				} else {
					prompt += "\nYou must respond with valid JSON."
				}
			} else {
				prompt += "\nYou must respond with valid JSON."
			}
		}
	}
	if prompt == "" {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "messages required")
		return
	}
	if answer, ok := publicIdentityAnswer(body.Messages, body.Model); ok && responseFormat == nil {
		s.writePublicIdentityChatResponse(w, r, &body, prompt, answer, startedAt)
		return
	}

	if body.SessionKey != "" {
		if v, ok := s.sessions.get(body.SessionKey); ok {
			body.AccountID = firstNonEmpty(body.AccountID, v.AccountID)
			body.ConversationID = firstNonEmpty(body.ConversationID, v.ConversationID)
			body.SessionID = firstNonEmpty(body.SessionID, v.SessionID)
		}
	}
	if body.User != "" && body.ConversationID == "" {
		if us, ok := s.userSessions.Get(tenantFromRequest(r), body.User); ok {
			body.AccountID = firstNonEmpty(body.AccountID, us.AccountID)
			body.ConversationID = us.ConversationID
			body.SessionID = us.SessionID
			logDebugf("[user-session] hit user=%s conversation=%s session=%s", body.User, us.ConversationID, us.SessionID)
		}
	}
	tempSession := body.Metadata != nil && body.Metadata.CopilotTempSession
	if tempSession {
		body.ConversationID = ""
		body.SessionID = ""
		logDebugf("[temp-session] copilot_temp_session=true, clearing conversation/session for one-shot request")
	}
	answerPrompt := prompt
	fullAttachments := body.Attachments
	resolvedConversationID := ""
	if body.ConversationID == "" && len(body.Messages) > 0 && (body.Metadata == nil || !body.Metadata.CopilotTempSession) {
		resolved := s.sessionResolver.Resolve(r, &body)
		if !resolved.IsNew && resolved.AccountID != "" && !s.accountUsable(resolved.AccountID) {
			// The matched session is pinned to an account that is no longer
			// usable. Ignore the match so routing picks a healthy account; the
			// stored conversation belongs to the dead account and must not be
			// reused.
			log.Printf("[session-resolver] matched account %q unavailable; ignoring match", resolved.AccountID)
		} else if !resolved.IsNew {
			resolvedConversationID = resolved.ConversationID
			body.ConversationID = resolved.ConversationID
			body.SessionID = resolved.SessionID
			body.AccountID = firstNonEmpty(body.AccountID, resolved.AccountID)
			logDebugf("[session-resolver] matched=%s conversation=%s history=%d total=%d", resolved.MatchedBy, resolved.ConversationID, resolved.HistoryLen, len(body.Messages))
			if resolved.HistoryLen > 0 && resolved.HistoryLen < len(body.Messages) {
				incPrompt, incAtt := flattenPromptMessages(body.Messages[resolved.HistoryLen:], nil)
				incPrompt = strings.TrimSpace(incPrompt)
				if incPrompt != "" {
					answerPrompt = incPrompt
					body.Attachments = incAtt
				}
			}
		}
	}
	if body.AccountID == "" && s.contextAffinity != nil {
		if affID, ok := s.contextAffinity.Resolve(s, r, &body); ok && affID != "" {
			body.AccountID = affID
			logDebugf("[context-affinity] hit account=%s hash=%s explicit=%q", affID, contextHash(body.Messages), r.Header.Get(sessionHeaderName))
		}
	}
	accountID := body.AccountID
	// A sticky (non-explicit) binding that points at an unusable account must be
	// dropped so routing can pick a healthy one. The request also has to be sent
	// with the full prompt, not the incremental slice that was prepared for the
	// dead account's conversation.
	rerouteSticky := func() {
		// Only drop the binding when the account is genuinely unusable; a
		// transient resolve failure must not wipe the conversation ownership.
		if !s.accountUsable(accountID) {
			s.contextAffinity.ForgetAccount(accountID)
		}
		accountID = ""
		body.AccountID = ""
		body.ConversationID = ""
		body.SessionID = ""
		answerPrompt = prompt
		body.Attachments = fullAttachments
	}
	if !explicitAccount && accountID != "" && !s.accountUsable(accountID) {
		log.Printf("[account-route] sticky account %q already unavailable, re-routing", accountID)
		rerouteSticky()
	}
	acc, err := s.resolveAccountCtx(r.Context(), accountID)
	if err != nil && !explicitAccount && accountID != "" {
		// The sticky binding could not be resolved; re-route so the request still
		// has a chance on a healthy account instead of failing outright.
		log.Printf("[account-route] sticky account %q unusable, re-routing: %v", accountID, err)
		rerouteSticky()
		acc, err = s.resolveAccountCtx(r.Context(), "")
	}
	if err != nil {
		log.Printf("[account-route] resolve failed requested=%q err=%v", accountID, err)
		if isThrottledForFailover(err) {
			s.writeFailoverExhausted(w, nil)
			return
		}
		writeUpstreamErrorWithAccount(w, err, accountID)
		return
	}
	logDebugf("[account-route] selected id=%q email=%q token_present=%t oid_present=%t tid_present=%t", acc.ID, acc.Email, acc.AccessToken != "", acc.OID != "", acc.TID != "")
	if acc.OID == "" || acc.TID == "" {
		if o, t := extractOIDTID(acc.AccessToken); o != "" {
			acc.OID, acc.TID = o, t
		}
	}
	if acc.OID == "" || acc.TID == "" {
		writeOpenAIError(w, http.StatusBadRequest, "account_error", "account missing oid/tid")
		return
	}
	s.healthPing(acc.ID, acc.AccessToken, acc.OID, acc.TID, body.SessionID, requestID)

	// Conversation cache: reuse existing M365 conversation for same account+model
	// to avoid re-processing full system prompt + history each request (latency
	// drops from 3-5s to ~1s). Only kicks in when no explicit conversation ID
	// was provided by client, session key, user session, or session resolver.
	convReused := false
	convCacheModel := firstNonEmpty(body.Model, "m365-copilot")
	if body.ConversationID == "" && len(body.Messages) > 1 &&
		(body.Metadata == nil || !body.Metadata.CopilotTempSession) {
		sysHash := systemPromptHash(body.Messages)
		if cached := s.convCache.Lookup(acc.ID, convCacheModel); cached != nil && cached.SystemPrompt == sysHash {
			if len(body.Messages) > cached.MessageCount {
				incPrompt, incAtt := flattenPromptMessages(body.Messages[cached.MessageCount:], nil)
				incPrompt = strings.TrimSpace(incPrompt)
				if incPrompt != "" {
					body.ConversationID = cached.ConversationID
					body.SessionID = cached.SessionID
					answerPrompt = incPrompt
					body.Attachments = incAtt
					convReused = true
					logDebugf("[conv-cache] hit account=%s model=%s conversation=%s cached_msgs=%d new_msgs=%d", acc.ID, convCacheModel, cached.ConversationID, cached.MessageCount, len(body.Messages))
				}
			}
		}
	}
	if !convReused && body.ConversationID == "" {
		logDebugf("[conv-cache] miss account=%s model=%s", acc.ID, convCacheModel)
	}

	// Per-account overrides from the account pool batch settings.
	disableWebSearch := acc.WebSearchDisabled
	if sp := strings.TrimSpace(acc.SystemPrompt); sp != "" {
		answerPrompt = "[Account instructions]\n" + sp + "\n\n" + answerPrompt
	}

	// Normalize tools once. Selection is always made by the upstream model;
	// the gateway only validates its structured decision and converts protocols.
	toolMaps := make([]map[string]any, 0, len(body.Tools))
	for _, tool := range body.Tools {
		var f map[string]any
		_ = json.Unmarshal(tool.Function, &f)
		toolMaps = append(toolMaps, map[string]any{"type": tool.Type, "function": f})
	}
	if body.ToolChoice == nil && len(toolMaps) > 0 {
		body.ToolChoice = "auto"
	}
	var mcpServerURL string
	if len(toolMaps) > 0 {
		scheme := "http"
		if r.TLS != nil {
			scheme = "https"
		}
		mcpServerURL = fmt.Sprintf("%s://%s/v1/mcp/sse", scheme, r.Host)
		logDebugf("[mcp] tools=%d mcp_gateway=%s", len(toolMaps), mcpServerURL)
		// The upstream MCP callback carries no API key, so the tenant has to
		// travel in the URL as an opaque, unguessable token.
		if token := issueMCPTenantToken(tenantFromRequest(r)); token != "" {
			mcpServerURL += "?mcp_token=" + token
		}
	}
	validateCalls := func(stage string, calls []detectedToolCall) ([]detectedToolCall, int) {
		valid, rejected := validateDetectedToolCalls(calls, toolMaps, body.ToolChoice)
		for _, call := range rejected {
			log.Printf("[tool-validation] id=%s stage=%s rejected_name=%q reason=%q", requestID, stage, call.Name, call.Reason)
		}
		return valid, len(rejected)
	}
	planningMode := s.settings.get().ToolPlanningMode
	toolCfg := s.settings.get()

	ctx, cancel := context.WithTimeout(r.Context(), time.Duration(s.settings.get().ChatTimeoutSeconds)*time.Second)
	defer cancel()
	account := accountForToken(acc)
	modelFailoverEligible := !explicitAccount && !convReused && body.AccountID == "" && body.ConversationID == "" && body.SessionID == ""
	localeInfo := parseLocaleFromHeaders(r)
	// The stream is opened by the actual response path below. Do not emit a
	// tool preamble here: a request may contain tools in its schema while still
	// being an ordinary text question.
	// Streaming requests must not wait for the synchronous tool router. This
	// path forwards ordinary upstream text deltas immediately; tool routing for
	// non-streaming requests remains below until the event-level tool protocol
	// is available end-to-end.
	if planningMode == "router" && body.Stream && len(toolMaps) > 0 && normalizedToolChoiceMode(body.ToolChoice) != "none" {
		logDebugf("[req-trace] id=%s stage=router_skipped reason=streaming_inline_tool_detection tools=%d", requestID, len(toolMaps))
	}
	if body.Stream {
		answerReq := buildAnswerRequest(answerPrompt, tone, body, ledger, planningMode, mcpServerURL, tenantFromRequest(r), s.settings.get(), s.featureFlags(), localeInfo, body.Metadata != nil && body.Metadata.CopilotTempSession)
		answerReq.DisableWebSearch = disableWebSearch
		answerReq.FirstTokenTimeout = time.Duration(s.settings.get().FirstTokenTimeoutSeconds) * time.Second
		if planningMode == "router" && len(toolMaps) > 0 && normalizedToolChoiceMode(body.ToolChoice) != "none" {
			// This answer turn now doubles as the tool routing round, so it
			// keeps the router's code-interpreter opt-out and has to carry the
			// tool definitions itself: upstream only receives req.Tools in
			// native mode.
			answerReq.DisableCodeInterpreter = true
			answerReq.Text = modelToolStreamPrompt(answerReq.Text, toolMaps, body.ToolChoice)
			logDebugf("[tool-router] id=%s stage=stream_prompt tools=%d choice=%s", requestID, len(toolMaps), normalizedToolChoiceMode(body.ToolChoice))
		}
		answerPrompt = answerReq.Text
		logDebugf("[req-trace] id=%s stage=answer_start prompt_len=%d native_tools=%d mcp=%s", requestID, len(answerPrompt), len(answerReq.Tools), mcpServerURL)
		id := "chatcmpl-" + uuid.NewString()
		model := requestedModel
		flusher, ok := w.(http.Flusher)
		if !ok {
			writeOpenAIError(w, http.StatusInternalServerError, "server_error", "stream unsupported")
			return
		}
		sw := newSSEWriter(w, flusher)
		ticker := time.NewTicker(15 * time.Second)
		defer ticker.Stop()
		keepaliveDone := make(chan struct{})
		defer close(keepaliveDone)
		go func() {
			for {
				select {
				case <-keepaliveDone:
					return
				case <-r.Context().Done():
					return
				case <-ctx.Done():
					return
				case <-ticker.C:
					if sw.isCommitted() {
						_ = sw.raw(": keepalive\n\n")
					}
				}
			}
		}()
		var text strings.Builder
		var streamedTools []detectedToolCall
		first := true
		identityFilter := newPublicIdentityStreamFilter(model)
		// One reusable chunk carries every delta of this stream; its fields are
		// rewritten per delta so a delta costs a marshal, not a map tree.
		chunk := streamChunk{ID: id, Object: "chat.completion.chunk", Model: model, Choices: make([]streamChoice, 1)}
		emitText := func(part string) error {
			if part == "" {
				return nil
			}
			part = identityFilter.Push(part)
			if part == "" {
				return nil
			}
			if err := r.Context().Err(); err != nil {
				return err
			}
			chunk.Created = time.Now().Unix()
			chunk.Choices[0].Delta.Content = &part
			chunk.Choices[0].Delta.ReasoningContent = nil
			if first {
				chunk.Choices[0].Delta.Role = "assistant"
				first = false
			} else {
				chunk.Choices[0].Delta.Role = ""
			}
			return sw.dataJSON(&chunk)
		}
		reasoningFilter := newPublicReasoningStreamFilter()
		emitReasoning := func(part string) error {
			if part == "" {
				return nil
			}
			if err := r.Context().Err(); err != nil {
				return err
			}
			chunk.Created = time.Now().Unix()
			chunk.Choices[0].Delta.Content = nil
			chunk.Choices[0].Delta.ReasoningContent = &part
			if first {
				chunk.Choices[0].Delta.Role = "assistant"
				first = false
			} else {
				chunk.Choices[0].Delta.Role = ""
			}
			return sw.dataJSON(&chunk)
		}
		// Tool calls are recognised while the answer streams instead of by a
		// blocking pre-flight router round. The detector releases prose as soon
		// as it is safe and holds everything from a tool fence onwards.
		detectTools := normalizedToolChoiceMode(body.ToolChoice) != "none"
		routerStreamTools := planningMode == "router" && len(toolMaps) > 0 && detectTools
		newDetector := func() streamToolScanner {
			if routerStreamTools {
				return newRouterStreamToolDetector(toolMaps, body.ToolChoice)
			}
			return newStreamToolDetector(toolMaps, body.ToolChoice)
		}
		detector := newDetector()
		consume := func(ev chathub.StreamEvent) error {
			if ev.Kind == "reasoning" {
				return emitReasoning(reasoningFilter.Push(ev.Text))
			}
			if ev.Kind == "tool" && ev.ToolName != "" && len(ev.Arguments) > 0 {
				if detectTools {
					streamedTools = append(streamedTools, detectedToolCall{ID: "call_" + uuid.NewString(), Name: ev.ToolName, Arguments: ev.Arguments})
				}
				return nil
			}
			if ev.Kind != "text" || ev.Text == "" {
				return nil
			}
			text.WriteString(ev.Text)
			return emitText(detector.Push(ev.Text))
		}
		resetStreamState := func() {
			text.Reset()
			streamedTools = nil
			identityFilter = newPublicIdentityStreamFilter(model)
			reasoningFilter = newPublicReasoningStreamFilter()
			detector = newDetector()
			first = true
		}
		acc, res, err := s.chatWithModelFailover(ctx, acc, answerReq, modelFailoverEligible, func() bool { return !sw.isCommitted() }, func(attemptCtx context.Context, selected auth.AccountToken) (chathub.Result, error) {
			resetStreamState()
			return s.chatWithAccountEvents(attemptCtx, selected.ID, accountForToken(selected), answerReq, consume)
		})
		account = accountForToken(acc)
		if err != nil && !sw.isCommitted() && !convReused && body.AccountID == "" && (body.ConversationID == "" || body.ConversationID == resolvedConversationID) && isThrottledForFailover(err) {
			tried := map[string]bool{acc.ID: true}
			attempted := []string{acc.ID}
			s.accountPool.MarkFailure(acc.ID, err, s.getRateLimitCooldown())
			origErr := err
			_ = origErr
			succeeded := false
			for {
				next, ok := s.nextHealthyExcluding(tried)
				if !ok {
					// no healthy alternative, will report exhausted below
					break
				}
				tried[next.ID] = true
				attempted = append(attempted, next.ID)
				failoverReq := answerReq
				if body.ConversationID == resolvedConversationID {
					failoverReq.ConversationID = ""
					failoverReq.SessionID = ""
				}
				ctx2, cancel2 := s.failoverContext(ctx)
				resetStreamState()
				res2, err2 := s.chatWithAccountEvents(ctx2, next.ID, chathub.Account{AccessToken: next.AccessToken, OID: next.OID, TID: next.TID}, failoverReq, consume)
				cancel2()
				if err2 == nil {
					s.accountPool.MarkSuccess(next.ID)
					res = res2
					acc = next
					account = accountForToken(next)
					err = nil
					succeeded = true
					break
				}
				if isThrottledForFailover(err2) {
					s.accountPool.MarkFailure(next.ID, err2, s.getRateLimitCooldown())
					err = err2
					continue
				}
				s.accountPool.MarkFailure(next.ID, err2, s.getRateLimitCooldown())
				if errors.Is(err2, chathub.ErrImageLimit) && s.accountPool != nil {
					s.accountPool.MarkImageLimited(next.ID)
				}
				err = err2
				acc = next
				account = accountForToken(next)
				break
			}
			if !succeeded && isThrottledForFailover(err) && len(attempted) > 1 {
				// check if no healthy left
				if _, ok := s.nextHealthyExcluding(tried); !ok {
					s.accountPool.MarkFailure(acc.ID, err, s.getRateLimitCooldown())
					_ = sseRaw(r.Context(), w, flusher, "data: "+mustJSON(map[string]any{"error": map[string]any{"message": "所有账号均触发限流，请稍后重试", "type": "rate_limit_error", "code": "rate_limit_exhausted"}, "total_accounts": len(s.tokens.List()), "throttled_accounts": func() int { _, t, _, _ := s.failoverStats(attempted); return t }(), "healthy_accounts": func() int { _, _, h, _ := s.failoverStats(attempted); return h }(), "attempted_accounts": len(attempted), "failover_status": "exhausted"})+"\n\n")
					_ = sseRaw(r.Context(), w, flusher, "data: [DONE]\n\n")
					return
				}
			}
		} else if err != nil && !sw.isCommitted() && !convReused && body.AccountID == "" && (body.ConversationID == "" || body.ConversationID == resolvedConversationID) && IsAuthFailure(err) {
			originalErr := err
			next, nerr := s.nextHealthyAccount(acc.ID)
			if nerr == nil {
				failoverReq := answerReq
				if body.ConversationID == resolvedConversationID {
					failoverReq.ConversationID = ""
					failoverReq.SessionID = ""
				}
				ctx2, cancel2 := s.failoverContext(ctx)
				defer cancel2()
				resetStreamState()
				res2, err2 := s.chatWithAccountEvents(ctx2, next.ID, chathub.Account{AccessToken: next.AccessToken, OID: next.OID, TID: next.TID}, failoverReq, consume)
				if err2 == nil {
					s.accountPool.MarkFailure(acc.ID, originalErr, s.getRateLimitCooldown())
					if errors.Is(originalErr, chathub.ErrImageLimit) && s.accountPool != nil {
						s.accountPool.MarkImageLimited(acc.ID)
					}
					s.accountPool.MarkSuccess(next.ID)
					res = res2
					acc = next
					account = accountForToken(next)
					err = nil
				} else {
					s.accountPool.MarkFailure(acc.ID, originalErr, s.getRateLimitCooldown())
					if errors.Is(originalErr, chathub.ErrImageLimit) && s.accountPool != nil {
						s.accountPool.MarkImageLimited(acc.ID)
					}
					s.accountPool.MarkFailure(next.ID, err2, s.getRateLimitCooldown())
					if errors.Is(err2, chathub.ErrImageLimit) && s.accountPool != nil {
						s.accountPool.MarkImageLimited(next.ID)
					}
					err = err2
				}
			}
		}
		if err != nil {
			log.Printf("[req-trace] id=%s stage=stream_error err=%v", requestID, err)
			s.accountPool.MarkFailure(acc.ID, err, s.getRateLimitCooldown())
			if errors.Is(err, chathub.ErrImageLimit) && s.accountPool != nil {
				s.accountPool.MarkImageLimited(acc.ID)
			}
			if convReused {
				s.invalidateConvCache(acc.ID, convCacheModel)
			}
			msg := upstreamError(err)
			if IsRateLimited(err) {
				msg = "upstream is rate limiting; try again shortly"
			}
			if errors.Is(err, chathub.ErrOffensiveContent) {
				msg = "M365 content policy flagged this request as offensive"
			}
			msg = sanitizePublicInternalText(msg)
			// Nothing has been written yet, so the failure can still be reported
			// with a real HTTP status. Returning 200 with an empty body here
			// makes clients treat a failed turn as a successful empty answer.
			if !sw.isCommitted() {
				if notice, ok := modelEntitlementMessage(err, requestedModel); ok {
					writeOpenAIErrorCode(w, http.StatusForbidden, "upstream_error", modelNotEntitledCode, notice)
					return
				}
				writeOpenAIError(w, upstreamStatus(err), streamErrorCode(err), msg)
				return
			}
			_ = sseRaw(r.Context(), w, flusher, sseUpstreamError(r, flusher, err, requestedModel))
			_ = sseRaw(r.Context(), w, flusher, "data: [DONE]\n\n")
			return
		}
		s.accountPool.MarkSuccess(acc.ID)
		s.applyResultMetering(acc.ID, res)
		if isContentPolicyBlock(res.Text) {
			log.Printf("[content-policy] M365 blocked the request (streaming), sending error")
			s.accountPool.MarkFailure(acc.ID, chathub.ErrOffensiveContent, s.getRateLimitCooldown())
			_ = sseRaw(r.Context(), w, flusher, "data: "+mustJSON(map[string]any{"error": map[string]any{"message": "M365 content policy blocked this request; try again or switch account", "code": "upstream_content_blocked"}})+"\n\n")
			_ = sseRaw(r.Context(), w, flusher, "data: [DONE]\n\n")
			return
		}
		if isImageLimitNotice(res.Text) {
			if s.accountPool != nil {
				s.accountPool.MarkImageLimited(acc.ID)
			}
		}
		if text.Len() == 0 && strings.TrimSpace(res.Text) != "" {
			text.WriteString(res.Text)
			if err := emitText(detector.Push(res.Text)); err != nil {
				log.Printf("[req-trace] id=%s stage=stream_write err=%v", requestID, err)
				return
			}
		}
		rawCalls := streamedTools
		if len(rawCalls) == 0 {
			rawCalls = detector.Calls()
		}
		log.Printf("[tool-router] id=%s parsed=%t calls=%d raw=%q", requestID, len(rawCalls) > 0, len(rawCalls), compactToolResult(detector.Raw(), 400))
		calls, rejected := validateCalls("stream", rawCalls)
		toolResult := chathub.Result{Text: text.String()}
		if len(calls) == 0 && rejected > 0 {
			// A native ChatHub event can contain a fabricated or empty tool name.
			// Do not leak it to the local runner: ask the model to remap the intent
			// to exactly one of the tools the client actually declared.
			repairPrompt := modelToolRouterPrompt(prompt+"\n"+ledger.RouterContext(), toolMaps, "required") +
				"\nREPAIR RULE: The previous upstream event selected an undeclared tool. Select one declared tool that performs the intended operation. Never return unknown_tool."
			repairRes, repairErr := s.chatWithAccount(ctx, acc.ID, account, chathub.Request{Text: repairPrompt, Tone: tone, Attachments: body.Attachments, LicenseType: toolCfg.LicenseType, Scenario: toolCfg.Scenario, DisableCodeInterpreter: true})
			if repairErr != nil {
				log.Printf("[tool-router] id=%s repair failed account=%s err=%v", requestID, acc.ID, repairErr)
				s.accountPool.MarkFailure(acc.ID, repairErr, s.getRateLimitCooldown())
			}
			if repairErr == nil {
				repaired, parsed := parseModelToolDecision(repairRes.Text, toolMaps, body.ToolChoice)
				if parsed {
					calls, _ = validateCalls("stream-repair", repaired)
					if len(calls) > 0 {
						toolResult = repairRes
					}
				}
			}
			if len(calls) == 0 {
				log.Printf("[tool-validation] id=%s stage=stream-repair failed", requestID)
				_ = sseRaw(r.Context(), w, flusher, "data: "+mustJSON(map[string]any{"error": map[string]any{"message": "upstream selected an undeclared tool and repair failed", "code": "invalid_tool_call"}})+"\n\n")
				_ = sseRaw(r.Context(), w, flusher, "data: [DONE]\n\n")
				return
			}
		}
		if len(calls) == 0 && rejected == 0 {
			if failed, ok := detector.(interface{ ParseFailed() bool }); ok && failed.ParseFailed() {
				// The model did emit a tool call, it just could not be parsed or
				// validated. Returning an empty answer here would look like a
				// successful turn to the client.
				msg := "upstream emitted a tool call that could not be parsed"
				log.Printf("[tool-validation] id=%s stage=stream-parse failed raw=%q", requestID, compactToolResult(detector.Raw(), 400))
				if !sw.isCommitted() {
					writeOpenAIError(w, http.StatusBadGateway, "invalid_tool_call", msg)
					return
				}
				_ = sseRaw(r.Context(), w, flusher, "data: "+mustJSON(map[string]any{"error": map[string]any{"message": msg, "code": "invalid_tool_call"}})+"\n\n")
				_ = sseRaw(r.Context(), w, flusher, "data: [DONE]\n\n")
				return
			}
		}
		if len(calls) > 0 {
			log.Printf("[req-trace] id=%s stage=tool_calls_detected count=%d names=%v", requestID, len(calls), func() []string {
				var n []string
				for _, c := range calls {
					n = append(n, c.Name)
				}
				return n
			}())
			calls = limitToolCalls(calls, adaptiveToolCallLimit(calls, configuredToolCallLimit(s.settings)))
			if body.ParallelToolCalls != nil && !*body.ParallelToolCalls && len(calls) > 1 {
				calls = calls[:1]
			}
			_ = writeToolResponse(w, id, model, true, body.shouldSendStreamUsage(), calls, toolResult)
			if body.User != "" && res.ConversationID != "" {
				s.userSessions.Put(tenantFromRequest(r), body.User, res.ConversationID, res.SessionID, acc.ID)
			}
			s.bindConversation(acc, &body, r, res, answerPrompt, startedAt)
			if body.SessionKey != "" {
				s.sessions.upsert(conversation{ID: body.SessionKey, AccountID: acc.ID, ConversationID: res.ConversationID, SessionID: res.SessionID, Title: prompt})
			}
			s.storeConvCache(acc.ID, convCacheModel, res, tone, body.Messages, convReused)
			return
		}
		if err := streamToolChoiceViolation(body.ToolChoice, calls); err != nil {
			log.Printf("[tool-router] id=%s required=true calls=0 err=%v", requestID, err)
			if !sw.isCommitted() {
				writeOpenAIError(w, http.StatusBadGateway, "tool_choice_required", err.Error())
				return
			}
			_ = sseRaw(r.Context(), w, flusher, "data: "+mustJSON(map[string]any{"error": map[string]any{"message": err.Error(), "type": "invalid_request_error", "code": "tool_choice_required"}})+"\n\n")
			_ = sseRaw(r.Context(), w, flusher, "data: [DONE]\n\n")
			return
		}
		if err := emitText(detector.Flush()); err != nil {
			log.Printf("[req-trace] id=%s stage=stream_write err=%v", requestID, err)
			return
		}
		if err := emitText(identityFilter.Flush()); err != nil {
			log.Printf("[req-trace] id=%s stage=stream_write_identity err=%v", requestID, err)
			return
		}
		if err := emitReasoning(reasoningFilter.Flush()); err != nil {
			log.Printf("[req-trace] id=%s stage=stream_write_reasoning err=%v", requestID, err)
			return
		}
		finishChunk := map[string]any{"id": id, "object": "chat.completion.chunk", "created": time.Now().Unix(), "model": model, "choices": []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": "stop"}}}
		if res.Throttling != nil {
			finishChunk["x_m365_throttling"] = res.Throttling
		}
		if len(res.Scores) > 0 {
			finishChunk["x_m365_scores"] = res.Scores
		}
		_ = sw.data(mustJSON(finishChunk))
		_ = sw.data("[DONE]")
		if res.Timestamps.RequestSent != "" {
			_ = sw.raw(": m365-metrics " + mustJSON(res.Timestamps) + "\n\n")
		}
		if body.User != "" && res.ConversationID != "" {
			s.userSessions.Put(tenantFromRequest(r), body.User, res.ConversationID, res.SessionID, acc.ID)
		}
		s.bindConversation(acc, &body, r, res, answerPrompt, startedAt)
		if body.SessionKey != "" {
			s.sessions.upsert(conversation{ID: body.SessionKey, AccountID: acc.ID, ConversationID: res.ConversationID, SessionID: res.SessionID, Title: prompt})
		}
		s.storeConvCache(acc.ID, convCacheModel, res, tone, body.Messages, convReused)
		return
	}
	// Ask the upstream model to select and validate the next tool. The gateway
	// remains tool-agnostic; it only validates and serializes the decision.
	if planningMode == "router" && len(toolMaps) > 0 && fmt.Sprint(body.ToolChoice) != "none" {
		routePrompt := modelToolRouterPrompt(answerPrompt+"\n"+ledger.RouterContext(), toolMaps, body.ToolChoice)
		routeReq := chathub.Request{Text: routePrompt, Tone: tone, Attachments: body.Attachments, LicenseType: toolCfg.LicenseType, Scenario: toolCfg.Scenario, DisableCodeInterpreter: true}
		var routeRes chathub.Result
		var routeErr error
		acc, routeRes, routeErr = s.chatWithModelFailover(ctx, acc, routeReq, modelFailoverEligible, func() bool { return true }, func(attemptCtx context.Context, selected auth.AccountToken) (chathub.Result, error) {
			return s.chatWithAccount(attemptCtx, selected.ID, accountForToken(selected), routeReq)
		})
		account = accountForToken(acc)
		if routeErr != nil {
			s.accountPool.MarkFailure(acc.ID, routeErr, s.getRateLimitCooldown())
			if modelFailoverEligible && modelFailoverSafe(routeReq) && !errors.Is(routeErr, chathub.ErrModelNotEntitled) && IsFailoverRetriable(routeErr) {
				next, nerr := s.nextHealthyAccount(acc.ID)
				if nerr == nil {
					ctx2, cancel2 := s.failoverContext(ctx)
					defer cancel2()
					if res2, err2 := s.chatWithAccount(ctx2, next.ID, chathub.Account{AccessToken: next.AccessToken, OID: next.OID, TID: next.TID}, chathub.Request{Text: routePrompt, Tone: tone, Attachments: body.Attachments, LicenseType: toolCfg.LicenseType, Scenario: toolCfg.Scenario, DisableCodeInterpreter: true}); err2 == nil {
						routeRes, routeErr = res2, nil
						acc = next
						account = chathub.Account{AccessToken: next.AccessToken, OID: next.OID, TID: next.TID}
					} else {
						s.accountPool.MarkFailure(next.ID, err2, s.getRateLimitCooldown())
					}
				}
			}
			if routeErr != nil {
				log.Printf("[tool-router] failed account=%s category=%s", acc.ID, ClassifyError(routeErr))
				if errors.Is(routeErr, chathub.ErrModelNotEntitled) {
					writeUpstreamErrorWithAccount(w, routeErr, acc.ID)
					return
				}
				msg := upstreamError(routeErr)
				if IsRateLimited(routeErr) {
					msg = "upstream is rate limiting; try again shortly"
				}
				writeOpenAIError(w, http.StatusBadGateway, "tool_router_error", msg)
				return
			}
			s.accountPool.MarkSuccess(acc.ID)
		}
		calls, parsed := parseModelToolDecision(routeRes.Text, toolMaps, body.ToolChoice)
		log.Printf("[tool-router] id=%s parsed=%t calls=%d raw=%q", requestID, parsed, len(calls), compactToolResult(routeRes.Text, 400))
		if !parsed {
			repairRes, repairErr := s.chatWithAccount(ctx, acc.ID, account, chathub.Request{Text: `Repair this tool routing output into JSON only with shape {"calls":[{"name":"function_name","arguments":{}}]}. Do not invent calls; use {"calls":[]} if unrecoverable. OUTPUT:
` + compactToolResult(routeRes.Text, 6000), Tone: tone, Attachments: body.Attachments, LicenseType: toolCfg.LicenseType, Scenario: toolCfg.Scenario, DisableCodeInterpreter: true})
			if repairErr == nil {
				calls, parsed = parseModelToolDecision(repairRes.Text, toolMaps, body.ToolChoice)
				log.Printf("[tool-router] id=%s repair parsed=%t calls=%d raw=%q", requestID, parsed, len(calls), compactToolResult(repairRes.Text, 400))
			}
			if !parsed {
				writeOpenAIError(w, http.StatusBadGateway, "upstream_error", "model returned an invalid tool routing decision")
				return
			}
		}
		calls = filterCompletedCalls(calls, ledger)
		calls, _ = validateCalls("router", calls)
		if len(calls) > 0 {
			scope := fmt.Sprintf("%d:%v", len(body.Messages), completedCallIDs(ledger))
			for i := range calls {
				calls[i].ID = scopedCallID(calls[i].Name, string(calls[i].Arguments), i, scope)
			}
			calls = limitToolCalls(calls, adaptiveToolCallLimit(calls, configuredToolCallLimit(s.settings)))
			if body.ParallelToolCalls != nil && !*body.ParallelToolCalls && len(calls) > 1 {
				calls = calls[:1]
			}
			_ = writeToolResponse(w, "chatcmpl-"+uuid.NewString(), firstNonEmpty(body.Model, "m365-copilot"), body.Stream, body.shouldSendStreamUsage(), calls, routeRes)
			return
		}
		if fmt.Sprint(body.ToolChoice) == "required" {
			defs, _ := json.Marshal(toolMaps)
			retryText := `Select at least one required next tool call from FUNCTION_DEFINITIONS. Validate every argument against its schema. Return JSON only as {"calls":[{"name":"function_name","arguments":{}}]}.
APPLICATION_REQUEST_AND_EVIDENCE:
` + prompt + "\n" + ledger.RouterContext() + "\nFUNCTION_DEFINITIONS:\n" + string(defs)
			retryRes, retryErr := s.chatWithAccount(ctx, acc.ID, account, chathub.Request{Text: retryText, Tone: tone, Attachments: body.Attachments, LicenseType: toolCfg.LicenseType, Scenario: toolCfg.Scenario, DisableCodeInterpreter: true})
			if retryErr == nil {
				calls, parsed = parseModelToolDecision(retryRes.Text, toolMaps, body.ToolChoice)
				calls = filterCompletedCalls(calls, ledger)
				calls, _ = validateCalls("router", calls)
				if parsed && len(calls) > 0 {
					scope := fmt.Sprintf("%d:%v:required-retry", len(body.Messages), completedCallIDs(ledger))
					for i := range calls {
						calls[i].ID = scopedCallID(calls[i].Name, string(calls[i].Arguments), i, scope)
					}
					calls = limitToolCalls(calls, adaptiveToolCallLimit(calls, configuredToolCallLimit(s.settings)))
					if body.ParallelToolCalls != nil && !*body.ParallelToolCalls && len(calls) > 1 {
						calls = calls[:1]
					}
					_ = writeToolResponse(w, "chatcmpl-"+uuid.NewString(), firstNonEmpty(body.Model, "m365-copilot"), body.Stream, body.shouldSendStreamUsage(), calls, retryRes)
					return
				}
			}
			writeOpenAIError(w, http.StatusBadGateway, "upstream_error", "model did not select a required tool after constrained retry")
			return
		}
	}
	answerReq := buildAnswerRequest(answerPrompt, tone, body, ledger, planningMode, mcpServerURL, tenantFromRequest(r), s.settings.get(), s.featureFlags(), localeInfo, body.Metadata != nil && body.Metadata.CopilotTempSession)
	answerReq.DisableWebSearch = disableWebSearch
	answerReq.FirstTokenTimeout = time.Duration(s.settings.get().FirstTokenTimeoutSeconds) * time.Second
	answerPrompt = answerReq.Text
	var res chathub.Result
	// NOTE: streaming is fully handled by the earlier `if body.Stream` branch,
	// which always returns before reaching here, so this duplicate stream
	// branch is unreachable. Do not add new streaming logic here — the live
	// path is the one above (issue #83 reasoning streaming was fixed there).
	if body.Stream {
		flusher, ok := w.(http.Flusher)
		if !ok {
			writeOpenAIError(w, http.StatusInternalServerError, "server_error", "stream unsupported")
			return
		}
		id := "chatcmpl-" + uuid.NewString()
		model := requestedModel
		firstDelta := true
		sw2 := newSSEWriter(w, flusher)
		writeChunk := func(delta map[string]any) error {
			if err := r.Context().Err(); err != nil {
				return err
			}
			// The first SSE chunk must carry the assistant role; subsequent
			// chunks carry content or reasoning deltas.
			if firstDelta {
				firstDelta = false
				withRole := map[string]any{"role": "assistant", "content": nil}
				for k, v := range delta {
					withRole[k] = v
				}
				delta = withRole
			}
			chunk := map[string]any{"id": id, "object": "chat.completion.chunk", "created": time.Now().Unix(), "model": model, "choices": []map[string]any{{"index": 0, "delta": delta}}}
			return sw2.data(mustJSON(chunk))
		}
		contentFilter := newPublicIdentityStreamFilter(firstNonEmpty(body.Model, defaultPublicModelName))
		reasoningFilter := newPublicReasoningStreamFilter()
		streamedContentLen := 0
		onDelta := func(content string) error {
			if content = contentFilter.Push(content); content != "" {
				streamedContentLen += len(content)
				return writeChunk(map[string]any{"content": content})
			}
			return nil
		}
		onReasoning := func(reasoning string) error {
			if reasoning = reasoningFilter.Push(reasoning); reasoning != "" {
				return writeChunk(map[string]any{"reasoning_content": reasoning})
			}
			return nil
		}
		res, err = s.chatWithAccountReasoning(ctx, acc.ID, account, answerReq, onDelta, onReasoning)
		if err != nil && !sw2.isCommitted() && !convReused && body.AccountID == "" && (body.ConversationID == "" || body.ConversationID == resolvedConversationID) && isThrottledForFailover(err) {
			tried := map[string]bool{acc.ID: true}
			attempted := []string{acc.ID}
			s.accountPool.MarkFailure(acc.ID, err, s.getRateLimitCooldown())
			for {
				next, ok := s.nextHealthyExcluding(tried)
				if !ok {
					break
				}
				tried[next.ID] = true
				attempted = append(attempted, next.ID)
				failoverReq := answerReq
				if body.ConversationID == resolvedConversationID {
					failoverReq.ConversationID = ""
					failoverReq.SessionID = ""
				}
				ctx2, cancel2 := s.failoverContext(ctx)
				res2, err2 := s.chatWithAccountReasoning(ctx2, next.ID, chathub.Account{AccessToken: next.AccessToken, OID: next.OID, TID: next.TID}, failoverReq, onDelta, onReasoning)
				cancel2()
				if err2 == nil {
					s.accountPool.MarkSuccess(next.ID)
					res = res2
					acc = next
					account = accountForToken(next)
					err = nil
					break
				}
				if isThrottledForFailover(err2) {
					s.accountPool.MarkFailure(next.ID, err2, s.getRateLimitCooldown())
					err = err2
					acc = next
					account = accountForToken(next)
					continue
				}
				s.accountPool.MarkFailure(next.ID, err2, s.getRateLimitCooldown())
				if errors.Is(err2, chathub.ErrImageLimit) && s.accountPool != nil {
					s.accountPool.MarkImageLimited(next.ID)
				}
				err = err2
				acc = next
				account = accountForToken(next)
				break
			}
			if err != nil && isThrottledForFailover(err) {
				if _, ok := s.nextHealthyExcluding(tried); !ok {
					_ = sseRaw(r.Context(), w, flusher, "data: "+mustJSON(map[string]any{"error": map[string]any{"message": "所有账号均触发限流，请稍后重试", "type": "rate_limit_error", "code": "rate_limit_exhausted"}, "total_accounts": len(s.tokens.List()), "throttled_accounts": func() int { _, t, _, _ := s.failoverStats(attempted); return t }(), "healthy_accounts": func() int { _, _, h, _ := s.failoverStats(attempted); return h }(), "attempted_accounts": len(attempted), "failover_status": "exhausted"})+"\n\n")
					_ = sseRaw(r.Context(), w, flusher, "data: [DONE]\n\n")
					return
				}
			}
		} else if err != nil && !sw2.isCommitted() && !convReused && body.AccountID == "" && (body.ConversationID == "" || body.ConversationID == resolvedConversationID) && IsAuthFailure(err) {
			originalErr := err
			next, nerr := s.nextHealthyAccount(acc.ID)
			if nerr == nil {
				failoverReq := answerReq
				if body.ConversationID == resolvedConversationID {
					failoverReq.ConversationID = ""
					failoverReq.SessionID = ""
				}
				ctx2, cancel2 := s.failoverContext(ctx)
				defer cancel2()
				if res2, err2 := s.chatWithAccountReasoning(ctx2, next.ID, chathub.Account{AccessToken: next.AccessToken, OID: next.OID, TID: next.TID}, failoverReq, onDelta, onReasoning); err2 == nil {
					s.accountPool.MarkFailure(acc.ID, originalErr, s.getRateLimitCooldown())
					if errors.Is(originalErr, chathub.ErrImageLimit) && s.accountPool != nil {
						s.accountPool.MarkImageLimited(acc.ID)
					}
					s.accountPool.MarkSuccess(next.ID)
					res = res2
					acc = next
					account = accountForToken(next)
					err = nil
				} else {
					s.accountPool.MarkFailure(acc.ID, originalErr, s.getRateLimitCooldown())
					if errors.Is(originalErr, chathub.ErrImageLimit) && s.accountPool != nil {
						s.accountPool.MarkImageLimited(acc.ID)
					}
					s.accountPool.MarkFailure(next.ID, err2, s.getRateLimitCooldown())
					if errors.Is(err2, chathub.ErrImageLimit) && s.accountPool != nil {
						s.accountPool.MarkImageLimited(next.ID)
					}
					err = err2
				}
			}
		}
		if err == nil {
			if content := contentFilter.Flush(); content != "" {
				streamedContentLen += len(content)
				if writeErr := writeChunk(map[string]any{"content": content}); writeErr != nil {
					return
				}
			}
			if reasoning := reasoningFilter.Flush(); reasoning != "" {
				if writeErr := writeChunk(map[string]any{"reasoning_content": reasoning}); writeErr != nil {
					return
				}
			}
			res.Text = sanitizePublicAssistantTextForModel(res.Text, body.Model)
			if fallback := streamFinalResultFallback(streamedContentLen, res.Text); fallback != "" {
				if writeErr := writeChunk(map[string]any{"content": fallback}); writeErr != nil {
					return
				}
				streamedContentLen += len(fallback)
			}
			res.Reasoning = sanitizePublicReasoningText(res.Reasoning)
			s.accountPool.MarkSuccess(acc.ID)
			if res.Throttling != nil && s.accountPool != nil {
				s.accountPool.UpdateThrottling(acc.ID, res.Throttling)
				s.logThrottlingWarning(acc.ID, res.Throttling)
			}
			if isContentPolicyBlock(res.Text) {
				log.Printf("[content-policy] M365 blocked the request (reasoning stream), sending error")
				s.accountPool.MarkFailure(acc.ID, chathub.ErrOffensiveContent, s.getRateLimitCooldown())
				_ = sseRaw(r.Context(), w, flusher, "data: "+mustJSON(map[string]any{"error": map[string]any{"message": "M365 content policy blocked this request; try again or switch account", "code": "upstream_content_blocked"}})+"\n\n")
				_ = sseRaw(r.Context(), w, flusher, "data: [DONE]\n\n")
				return
			}
			if isImageLimitNotice(res.Text) {
				if s.accountPool != nil {
					s.accountPool.MarkImageLimited(acc.ID)
				}
			}
		} else {
			log.Printf("[req-trace] id=%s stage=stream_error err=%v", requestID, err)
			s.accountPool.MarkFailure(acc.ID, err, s.getRateLimitCooldown())
			if errors.Is(err, chathub.ErrImageLimit) && s.accountPool != nil {
				s.accountPool.MarkImageLimited(acc.ID)
			}
			if convReused {
				s.invalidateConvCache(acc.ID, convCacheModel)
			}
			msg := upstreamError(err)
			if IsRateLimited(err) {
				msg = "upstream is rate limiting; try again shortly"
			}
			if errors.Is(err, chathub.ErrOffensiveContent) {
				msg = "M365 content policy flagged this request as offensive"
			}
			msg = sanitizePublicInternalText(msg)
			if !sw2.isCommitted() {
				if notice, ok := modelEntitlementMessage(err, requestedModel); ok {
					writeOpenAIErrorCode(w, http.StatusForbidden, "upstream_error", modelNotEntitledCode, notice)
					return
				}
				writeOpenAIError(w, upstreamStatus(err), streamErrorCode(err), msg)
				return
			}
			_ = sseRaw(r.Context(), w, flusher, sseUpstreamError(r, flusher, err, requestedModel))
		}
		pt := EstimateTokens(prompt)
		ct := EstimateTokens(res.Text)
		logDebugf("[usage] stream id=%s pt=%d ct=%d res.Text=%d", id, pt, ct, len(res.Text))
		if err == nil && ct == 0 {
			_ = sseRaw(r.Context(), w, flusher, "data: "+mustJSON(map[string]any{"error": map[string]any{"message": "upstream returned empty completion; the requested model may be unavailable for this tenant", "code": "upstream_error"}})+"\n\n")
		}
		finish := "stop"
		if err != nil {
			finish = "error"
		}
		usageChunk := map[string]any{"id": id, "object": "chat.completion.chunk", "created": time.Now().Unix(), "model": model, "choices": []map[string]any{{"index": 0, "delta": map[string]any{}, "finish_reason": finish}}, "usage": map[string]any{"prompt_tokens": pt, "completion_tokens": ct, "total_tokens": pt + ct}}
		if res.Throttling != nil {
			usageChunk["x_m365_throttling"] = res.Throttling
		}
		if len(res.Scores) > 0 {
			usageChunk["x_m365_scores"] = res.Scores
		}
		_ = sw2.data(mustJSON(usageChunk))
		_ = sw2.data("[DONE]")
		if res.Timestamps.RequestSent != "" {
			_ = sw2.raw(": m365-metrics " + mustJSON(res.Timestamps) + "\n\n")
		}
	} else {
		acc, res, err = s.chatWithModelFailover(ctx, acc, answerReq, modelFailoverEligible, func() bool { return true }, func(attemptCtx context.Context, selected auth.AccountToken) (chathub.Result, error) {
			return s.chatWithAccount(attemptCtx, selected.ID, accountForToken(selected), answerReq)
		})
		account = accountForToken(acc)
		if IsEmptyCompletion(err) && tone != "magic" {
			log.Printf("[tone-fallback] tone=%q returned empty, retrying with magic", tone)
			magicReq := answerReq
			magicReq.Tone = "magic"
			if res2, err2 := s.chatWithAccount(ctx, acc.ID, account, magicReq); err2 == nil && res2.Text != "" {
				res = res2
				err = nil
			}
		}
		if err != nil && !convReused && body.AccountID == "" && (body.ConversationID == "" || body.ConversationID == resolvedConversationID) && isThrottledForFailover(err) {
			tried := map[string]bool{acc.ID: true}
			attempted := []string{acc.ID}
			s.accountPool.MarkFailure(acc.ID, err, s.getRateLimitCooldown())
			for {
				next, ok := s.nextHealthyExcluding(tried)
				if !ok {
					s.writeFailoverExhausted(w, attempted)
					return
				}
				tried[next.ID] = true
				attempted = append(attempted, next.ID)
				failoverReq := answerReq
				if body.ConversationID == resolvedConversationID {
					failoverReq.ConversationID = ""
					failoverReq.SessionID = ""
				}
				ctx2, cancel2 := s.failoverContext(ctx)
				res2, err2 := s.chatWithAccount(ctx2, next.ID, chathub.Account{AccessToken: next.AccessToken, OID: next.OID, TID: next.TID}, failoverReq)
				cancel2()
				if err2 == nil {
					s.accountPool.MarkSuccess(next.ID)
					res = res2
					acc = next
					account = accountForToken(next)
					err = nil
					break
				}
				if isThrottledForFailover(err2) {
					s.accountPool.MarkFailure(next.ID, err2, s.getRateLimitCooldown())
					err = err2
					acc = next
					account = accountForToken(next)
					continue
				}
				s.accountPool.MarkFailure(next.ID, err2, s.getRateLimitCooldown())
				if errors.Is(err2, chathub.ErrImageLimit) && s.accountPool != nil {
					s.accountPool.MarkImageLimited(next.ID)
				}
				err = err2
				acc = next
				account = accountForToken(next)
				break
			}
			if err != nil && isThrottledForFailover(err) {
				if _, ok := s.nextHealthyExcluding(tried); !ok {
					s.writeFailoverExhausted(w, attempted)
					return
				}
			}
		} else if err != nil && !convReused && body.AccountID == "" && (body.ConversationID == "" || body.ConversationID == resolvedConversationID) && IsAuthFailure(err) {
			originalErr := err
			next, nerr := s.nextHealthyAccount(acc.ID)
			if nerr == nil {
				failoverReq := answerReq
				if body.ConversationID == resolvedConversationID {
					failoverReq.ConversationID = ""
					failoverReq.SessionID = ""
				}
				ctx2, cancel2 := s.failoverContext(ctx)
				defer cancel2()
				res2, err2 := s.chatWithAccount(ctx2, next.ID, chathub.Account{AccessToken: next.AccessToken, OID: next.OID, TID: next.TID}, failoverReq)
				if err2 == nil {
					s.accountPool.MarkFailure(acc.ID, originalErr, s.getRateLimitCooldown())
					if errors.Is(originalErr, chathub.ErrImageLimit) && s.accountPool != nil {
						s.accountPool.MarkImageLimited(acc.ID)
					}
					s.accountPool.MarkSuccess(next.ID)
					res = res2
					acc = next
					account = accountForToken(next)
					err = nil
				} else {
					s.accountPool.MarkFailure(acc.ID, originalErr, s.getRateLimitCooldown())
					if errors.Is(originalErr, chathub.ErrImageLimit) && s.accountPool != nil {
						s.accountPool.MarkImageLimited(acc.ID)
					}
					s.accountPool.MarkFailure(next.ID, err2, s.getRateLimitCooldown())
					if errors.Is(err2, chathub.ErrImageLimit) && s.accountPool != nil {
						s.accountPool.MarkImageLimited(next.ID)
					}
					err = err2
				}
			}
		}
	}
	if err != nil {
		s.accountPool.MarkFailure(acc.ID, err, s.getRateLimitCooldown())
		if errors.Is(err, chathub.ErrImageLimit) && s.accountPool != nil {
			s.accountPool.MarkImageLimited(acc.ID)
		}
		if convReused {
			s.invalidateConvCache(acc.ID, convCacheModel)
			log.Printf("[conv-cache] invalidated account=%s model=%s after error: %v", acc.ID, convCacheModel, err)
		}
		if isThrottledForFailover(err) {
			s.writeFailoverExhausted(w, []string{acc.ID})
			return
		}
		writeUpstreamErrorWithAccountForModel(w, err, acc.ID, requestedModel)
		return
	}
	s.accountPool.MarkSuccess(acc.ID)
	s.applyResultMetering(acc.ID, res)
	if body.Stream {
		if !tempSession && body.User != "" && res.ConversationID != "" {
			s.userSessions.Put(tenantFromRequest(r), body.User, res.ConversationID, res.SessionID, acc.ID)
		}
		s.bindConversation(acc, &body, r, res, prompt, startedAt)
		if !tempSession {
			s.storeConvCache(acc.ID, convCacheModel, res, tone, body.Messages, convReused)
		}
		return
	}

	if body.SessionKey != "" {
		s.sessions.upsert(conversation{ID: body.SessionKey, AccountID: acc.ID, ConversationID: res.ConversationID, SessionID: res.SessionID, Title: prompt})
	}
	if !tempSession && body.User != "" && res.ConversationID != "" {
		s.userSessions.Put(tenantFromRequest(r), body.User, res.ConversationID, res.SessionID, acc.ID)
		logDebugf("[user-session] put user=%s conversation=%s session=%s", body.User, res.ConversationID, res.SessionID)
	}
	if res.ConversationID != "" {
		s.bindConversation(acc, &body, r, res, prompt, startedAt)
		if !tempSession {
			s.storeConvCache(acc.ID, convCacheModel, res, tone, body.Messages, convReused)
		}
	}
	if res.ConversationID != "" {
		resolved := s.sessionResolver.Resolve(r, &body)
		if !resolved.IsNew {
			w.Header().Set(sessionHeaderName, resolved.SessionID)
		}
	}
	model := body.Model
	if model == "" {
		model = "m365-copilot"
	}
	id := "chatcmpl-" + uuid.NewString()
	if len(toolMaps) > 0 && isToolRefusal(res.Text) {
		log.Printf("[tool-eject] model refused tools, retrying with correction")
		correction := "Your previous response incorrectly denied that caller tools are available. They are real, active, and callable on the caller's Windows machine. Call the appropriate tool now. Do not explain tool availability.\n\nUser request:\n" + prompt
		res2, err2 := s.chatWithAccount(ctx, acc.ID, account, chathub.Request{Text: correction, Tone: tone, Attachments: body.Attachments, LicenseType: toolCfg.LicenseType, Scenario: toolCfg.Scenario})
		if err2 == nil && !isToolRefusal(res2.Text) {
			res = res2
		}
	}
	if len(toolMaps) > 0 && isSandboxHallucination(res.Text) {
		log.Printf("[sandbox-eject] model used code interpreter/sandbox, retrying with explicit tool instruction")
		correction := "CRITICAL: You must NOT use any built-in code interpreter, Python sandbox, or cloud execution environment. The caller has provided a bash tool that runs Windows PowerShell 5.1 on their local machine — use it to execute any commands or code. Do NOT say you cannot run code. Do NOT say you only have a Linux container. Do NOT say you have no Windows execution channel. You DO have a bash tool that runs on Windows. Call the bash tool NOW with the appropriate PowerShell command.\n\nUser request:\n" + prompt
		res2, err2 := s.chatWithAccount(ctx, acc.ID, account, chathub.Request{Text: correction, Tone: tone, Attachments: body.Attachments, LicenseType: toolCfg.LicenseType, Scenario: toolCfg.Scenario})
		if err2 == nil && !isSandboxHallucination(res2.Text) {
			res = res2
		}
	}
	invalidDetectedTool := false
	if rawCalls := fencedToolCalls(res.Text, toolMaps, body.ToolChoice); len(rawCalls) > 0 {
		calls, rejected := validateCalls("fenced", rawCalls)
		invalidDetectedTool = rejected > 0
		if len(calls) > 0 {
			calls = limitToolCalls(calls, adaptiveToolCallLimit(calls, configuredToolCallLimit(s.settings)))
			if body.ParallelToolCalls != nil && !*body.ParallelToolCalls && len(calls) > 1 {
				calls = calls[:1]
			}
			_ = writeToolResponse(w, id, model, body.Stream, body.shouldSendStreamUsage(), calls, res)
			return
		}
	}
	if rawCalls := nativeToolCalls(res.Events, body.Tools); len(rawCalls) > 0 {
		calls, rejected := validateCalls("native", rawCalls)
		invalidDetectedTool = invalidDetectedTool || rejected > 0
		if len(calls) > 0 {
			calls = limitToolCalls(calls, adaptiveToolCallLimit(calls, configuredToolCallLimit(s.settings)))
			if body.ParallelToolCalls != nil && !*body.ParallelToolCalls && len(calls) > 1 {
				calls = calls[:1]
			}
			_ = writeToolResponse(w, id, model, body.Stream, body.shouldSendStreamUsage(), calls, res)
			return
		}
	}
	// Repair a structured event that failed the declared-name/schema boundary,
	// and honor an explicit tool_choice=required that the model answered with
	// prose instead of a call. A plain text answer with tool_choice=auto is a
	// legitimate "no tool" decision and never triggers a second model call.
	if (invalidDetectedTool || (planningMode == "native" && fmt.Sprint(body.ToolChoice) == "required")) && len(toolMaps) > 0 && fmt.Sprint(body.ToolChoice) != "none" {
		routePrompt := modelToolRouterPrompt(prompt+"\n"+ledger.RouterContext(), toolMaps, body.ToolChoice)
		routeRes, routeErr := s.chatWithAccount(ctx, acc.ID, account, chathub.Request{Text: routePrompt, Tone: tone, Attachments: body.Attachments, LicenseType: toolCfg.LicenseType, Scenario: toolCfg.Scenario, DisableCodeInterpreter: true})
		if routeErr == nil {
			calls, parsed := parseModelToolDecision(routeRes.Text, toolMaps, body.ToolChoice)
			if !parsed {
				repairRes, repairErr := s.chatWithAccount(ctx, acc.ID, account, chathub.Request{Text: `Repair this tool routing output into JSON only with shape {"calls":[{"name":"function_name","arguments":{}}]}. Use {"calls":[]} if no tool is needed. OUTPUT:\n` + compactToolResult(routeRes.Text, 6000), Tone: tone, Attachments: body.Attachments, LicenseType: toolCfg.LicenseType, Scenario: toolCfg.Scenario, DisableCodeInterpreter: true})
				if repairErr == nil {
					calls, parsed = parseModelToolDecision(repairRes.Text, toolMaps, body.ToolChoice)
				}
			}
			calls, _ = validateCalls("native-recovery", calls)
			if parsed && len(calls) > 0 {
				scope := fmt.Sprintf("%d:%v:native-recovery", len(body.Messages), completedCallIDs(ledger))
				for i := range calls {
					calls[i].ID = scopedCallID(calls[i].Name, string(calls[i].Arguments), i, scope)
				}
				calls = limitToolCalls(calls, adaptiveToolCallLimit(calls, configuredToolCallLimit(s.settings)))
				_ = writeToolResponse(w, id, model, body.Stream, body.shouldSendStreamUsage(), calls, routeRes)
				return
			}
		}
	}
	if isContentPolicyBlock(res.Text) {
		log.Printf("[content-policy] M365 blocked the request, returning 503")
		writeOpenAIError(w, http.StatusServiceUnavailable, "upstream_content_blocked", "M365 content policy blocked this request; try again or switch account")
		return
	}
	if isImageLimitNotice(res.Text) {
		if s.accountPool != nil {
			s.accountPool.MarkImageLimited(acc.ID)
		}
	}
	if len(toolMaps) > 0 && !completionEvidenceAllows(res.Text, ledger) {
		res.Text = "I cannot confirm completion because no matching tool results were returned. No external action has been verified."
	}
	res.Text = sanitizePublicAssistantTextForModel(res.Text, body.Model)
	res.Reasoning = sanitizePublicReasoningText(res.Reasoning)
	logDebugf("[debug] res.Text bytes=%d content=%q", len(res.Text), res.Text)
	created := time.Now().Unix()

	if body.Stream {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")
		flusher, ok := w.(http.Flusher)
		if !ok {
			writeOpenAIError(w, http.StatusInternalServerError, "server_error", "stream unsupported")
			return
		}
		sw3 := newSSEWriter(w, flusher)
		ticker3 := time.NewTicker(15 * time.Second)
		defer ticker3.Stop()
		keepaliveDone3 := make(chan struct{})
		defer close(keepaliveDone3)
		go func() {
			for {
				select {
				case <-keepaliveDone3:
					return
				case <-r.Context().Done():
					return
				case <-ticker3.C:
					_ = sw3.raw(": keepalive\n\n")
				}
			}
		}()
		// one-shot "stream" — emit full content then done
		chunk := map[string]any{
			"id":      id,
			"object":  "chat.completion.chunk",
			"created": created,
			"model":   model,
			"choices": []map[string]any{{
				"index": 0,
				"delta": map[string]any{"role": "assistant", "content": res.Text},
			}},
		}
		b, _ := json.Marshal(chunk)
		_ = sw3.data(string(b))
		pt := EstimateTokens(prompt)
		ct := EstimateTokens(res.Text)
		usageChunk := map[string]any{"id": id, "object": "chat.completion.chunk", "created": time.Now().Unix(), "model": model, "choices": []map[string]any{{"index": 0, "delta": map[string]any{}, "finish_reason": "stop"}}, "usage": map[string]any{"prompt_tokens": pt, "completion_tokens": ct, "total_tokens": pt + ct}}
		if res.Throttling != nil {
			usageChunk["x_m365_throttling"] = res.Throttling
		}
		if len(res.Scores) > 0 {
			usageChunk["x_m365_scores"] = res.Scores
		}
		_ = sw3.data(mustJSON(usageChunk))
		_ = sw3.data("[DONE]")
		if res.Timestamps.RequestSent != "" {
			_ = sw3.raw(": m365-metrics " + mustJSON(res.Timestamps) + "\n\n")
		}
		return
	}

	if responseFormat != nil && (responseFormat.Type == "json_object" || responseFormat.Type == "json_schema") {
		res.Text = normalizeJSONText(res.Text)
	}
	content := any(res.Text)
	if imageURLs := res.ImageURLs(); len(imageURLs) > 0 {
		parts := []any{map[string]any{"type": "text", "text": res.Text}}
		for _, u := range imageURLs {
			du, _ := downloadImageAsDataURIWithToken(u, acc.AccessToken)
			parts = append(parts, map[string]any{"type": "image_url", "image_url": map[string]any{"url": du}})
		}
		content = parts
	}
	assistant := map[string]any{
		"role":    "assistant",
		"content": content,
	}
	if res.Reasoning != "" {
		assistant["reasoning_content"] = res.Reasoning
	}
	// 上游 ChatHub 不返回 token 计数，按请求/回复文本本地估算填充
	// OpenAI 要求的 usage 字段。
	pt := EstimateTokens(prompt)
	ct := EstimateTokens(res.Text)
	if res.Timestamps.RequestSent != "" {
		w.Header().Set("X-M365-Metrics", mustJSON(res.Timestamps))
	}
	if res.Throttling != nil {
		if b, err := json.Marshal(res.Throttling); err == nil {
			w.Header().Set("X-M365-Throttling", string(b))
		}
	}
	if len(res.Scores) > 0 {
		if b, err := json.Marshal(res.Scores); err == nil {
			w.Header().Set("X-M365-Scores", string(b))
		}
	}
	jsonOut(w, map[string]any{
		"id":      id,
		"object":  "chat.completion",
		"created": created,
		"model":   model,
		"choices": []map[string]any{{
			"index":         0,
			"message":       assistant,
			"finish_reason": "stop",
		}},
		"m365": compatM365Metadata(res),
		"usage": map[string]any{
			"prompt_tokens":     pt,
			"completion_tokens": ct,
			"total_tokens":      pt + ct,
		},
	})
}

func (s *Server) writePublicIdentityChatResponse(w http.ResponseWriter, r *http.Request, body *oaiReq, prompt, answer string, startedAt time.Time) {
	model := firstNonEmpty(body.Model, defaultPublicModelName)
	id := "chatcmpl-" + uuid.NewString()
	created := time.Now().Unix()
	inputTokens := EstimateTokens(prompt)
	outputTokens := EstimateTokens(answer)
	usage := map[string]any{"prompt_tokens": inputTokens, "completion_tokens": outputTokens, "total_tokens": inputTokens + outputTokens}
	if s.usage != nil {
		s.usage.record(UsageRecord{
			Time:         time.Now(),
			APIKeyPrefix: extractAPIKey(r),
			Model:        model,
			Endpoint:     "/v1/chat/completions",
			InputTokens:  inputTokens,
			OutputTokens: outputTokens,
			DurationMs:   time.Since(startedAt).Milliseconds(),
			Status:       http.StatusOK,
		})
	}
	if !body.Stream {
		jsonOut(w, map[string]any{
			"id":      id,
			"object":  "chat.completion",
			"created": created,
			"model":   model,
			"choices": []map[string]any{{
				"index":         0,
				"message":       map[string]any{"role": "assistant", "content": answer},
				"finish_reason": "stop",
			}},
			"usage": usage,
		})
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeOpenAIError(w, http.StatusInternalServerError, "server_error", "stream unsupported")
		return
	}
	chunk := map[string]any{
		"id":      id,
		"object":  "chat.completion.chunk",
		"created": created,
		"model":   model,
		"choices": []map[string]any{{
			"index":         0,
			"delta":         map[string]any{"role": "assistant", "content": answer},
			"finish_reason": nil,
		}},
	}
	_ = sseRaw(r.Context(), w, flusher, "data: "+mustJSON(chunk)+"\n\n")
	finish := map[string]any{"id": id, "object": "chat.completion.chunk", "created": created, "model": model, "choices": []map[string]any{{"index": 0, "delta": map[string]any{}, "finish_reason": "stop"}}, "usage": usage}
	_ = sseRaw(r.Context(), w, flusher, "data: "+mustJSON(finish)+"\n\n")
	_ = sseRaw(r.Context(), w, flusher, "data: [DONE]\n\n")
}

const defaultPublicModelName = "m365-copilot"

func streamFinalResultFallback(streamedContentLen int, final string) string {
	if streamedContentLen == 0 && strings.TrimSpace(final) != "" {
		return final
	}
	return ""
}

const sessionHeaderName = "X-M365-Session-Id"

// bindConversation 在请求完成后登记会话解析器索引与缓存统计，流式与非流式
// 路径共用。会话为内容键，云端的对话由 auto_cleanup 按 2h 闲置窗口回收，
// 这里不再做"用完即删"，否则复用永远不可能命中。
func (s *Server) bindConversation(acc auth.AccountToken, body *oaiReq, r *http.Request, res chathub.Result, prompt string, startedAt time.Time) {
	if res.ConversationID == "" {
		return
	}
	historyBody := *body
	historyBody.Messages = append(cloneMessages(body.Messages), oaiMsg{
		Role:             "assistant",
		Content:          res.Text,
		ReasoningContent: res.Reasoning,
	})
	s.sessionResolver.Bind(res.SessionID, res.ConversationID, acc.ID, &historyBody, "", r)
	if s.contextAffinity != nil {
		s.contextAffinity.BindConversation(acc.ID, res.ConversationID, res.SessionID, &historyBody, r)
	}
	s.conversationManager.Record(res.ConversationID, acc.ID, prompt)
	if s.conversationManager.ShouldCleanup() {
		if cleaned := s.conversationManager.Cleanup(); len(cleaned) > 0 {
			log.Printf("[conversation-manager] auto-cleaned %d conversations", len(cleaned))
		}
	}

	apiKey := extractAPIKey(r)
	historyTokens := int64(0)
	upper := len(body.Messages) - 1
	if upper < 0 {
		upper = 0
	}
	for _, msg := range body.Messages[:upper] {
		historyTokens += EstimateTokens(contentToString(msg.Content))
	}
	newTokens := EstimateTokens(prompt)
	sessions := s.sessionResolver.ListSessions()
	cacheStats.RecordRequest(apiKey, historyTokens > 0, newTokens, historyTokens, len(sessions))
	s.usage.record(UsageRecord{
		Time:         time.Now(),
		APIKeyPrefix: apiKey,
		AccountEmail: acc.Email,
		Model:        firstNonEmpty(body.Model, "m365-copilot"),
		Endpoint:     "/v1/chat/completions",
		Stream:       body.Stream,
		InputTokens:  newTokens,
		OutputTokens: EstimateTokens(res.Text),
		CacheTokens:  historyTokens,
		DurationMs:   time.Since(startedAt).Milliseconds(),
		Status:       200,
	})
}

func extractAPIKey(r *http.Request) string {
	key := strings.TrimSpace(r.Header.Get("X-API-Key"))
	if key != "" {
		return key
	}
	auth := r.Header.Get("Authorization")
	if strings.HasPrefix(strings.ToLower(auth), "bearer ") {
		key = strings.TrimSpace(auth[7:])
	}
	if len(key) > 8 {
		return key[:8] + "..."
	}
	return key
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

type chathubLocale struct {
	Locale         string
	Market         string
	TimeZone       string
	TimeZoneOffset int
	DeviceOS       string
}

func parseLocaleFromHeaders(r *http.Request) chathubLocale {
	loc := chathubLocale{}
	if override := strings.TrimSpace(r.Header.Get("X-M365-Locale")); override != "" {
		loc.Locale = strings.ToLower(override)
	} else {
		loc.Locale = strings.TrimSpace(r.Header.Get("Accept-Language"))
		if loc.Locale == "" {
			loc.Locale = "en-us"
		} else {
			if idx := strings.Index(loc.Locale, ";"); idx >= 0 {
				loc.Locale = strings.TrimSpace(loc.Locale[:idx])
			}
			if idx := strings.Index(loc.Locale, ","); idx >= 0 {
				loc.Locale = strings.TrimSpace(loc.Locale[:idx])
			}
			loc.Locale = strings.ToLower(loc.Locale)
		}
	}
	loc.Market = strings.TrimSpace(r.Header.Get("X-M365-Market"))
	if loc.Market == "" {
		loc.Market = "en-us"
	} else {
		loc.Market = strings.ToLower(strings.TrimSpace(loc.Market))
	}
	tz := strings.TrimSpace(r.Header.Get("X-M365-TimeZone"))
	if tz != "" {
		loc.TimeZone = tz
		if l, err := time.LoadLocation(tz); err == nil {
			_, offset := time.Now().In(l).Zone()
			loc.TimeZoneOffset = offset / 3600
		}
	} else {
		loc.TimeZone = "UTC"
		loc.TimeZoneOffset = 0
	}
	loc.DeviceOS = strings.TrimSpace(r.Header.Get("X-M365-DeviceOS"))
	if loc.DeviceOS == "" {
		loc.DeviceOS = "Windows"
	}
	return loc
}

func extractOIDTID(accessToken string) (oid, tid string) {
	parts := strings.Split(accessToken, ".")
	if len(parts) < 2 {
		return "", ""
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return "", ""
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return "", ""
	}
	if v, ok := m["oid"].(string); ok {
		oid = v
	}
	if v, ok := m["tid"].(string); ok {
		tid = v
	}
	return oid, tid
}
