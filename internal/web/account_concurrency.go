package web

import (
	"context"
	"errors"
	"os"
	"strconv"
	"strings"
	"sync"

	"m365-copilot2api/internal/auth"
	"m365-copilot2api/internal/chathub"
)

const defaultAccountConcurrency = 8

type accountConcurrency struct {
	mu       sync.Mutex
	limit    int
	inflight map[string]int
	changed  chan struct{}
}

func newAccountConcurrency() *accountConcurrency {
	limit := defaultAccountConcurrency
	if raw := strings.TrimSpace(os.Getenv("M365_ACCOUNT_DEFAULT_CONCURRENCY")); raw != "" {
		if parsed, err := strconv.Atoi(raw); err == nil && parsed > 0 {
			limit = parsed
		}
	}
	return &accountConcurrency{limit: limit, inflight: map[string]int{}, changed: make(chan struct{})}
}

func (c *accountConcurrency) Available(accountID string) bool {
	if c == nil || accountID == "" {
		return true
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.inflight[accountID] < c.limit
}

func (c *accountConcurrency) Acquire(ctx context.Context, accountID string) (func(), error) {
	if c == nil || accountID == "" {
		return func() {}, nil
	}
	for {
		c.mu.Lock()
		if c.inflight[accountID] < c.limit {
			c.inflight[accountID]++
			c.mu.Unlock()
			var once sync.Once
			return func() {
				once.Do(func() {
					c.mu.Lock()
					if c.inflight[accountID] <= 1 {
						delete(c.inflight, accountID)
					} else {
						c.inflight[accountID]--
					}
					close(c.changed)
					c.changed = make(chan struct{})
					c.mu.Unlock()
				})
			}, nil
		}
		changed := c.changed
		c.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-changed:
		}
	}
}

func (c *accountConcurrency) Snapshot() map[string]any {
	if c == nil {
		return map[string]any{"limit": defaultAccountConcurrency, "inflight": map[string]int{}}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	inflight := make(map[string]int, len(c.inflight))
	for accountID, count := range c.inflight {
		inflight[accountID] = count
	}
	return map[string]any{"limit": c.limit, "inflight": inflight}
}

func (c *accountConcurrency) Inflight(accountID string) int {
	if c == nil || accountID == "" {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.inflight[accountID]
}

// Limit reports the configured per-account in-flight ceiling.
func (c *accountConcurrency) Limit() int {
	if c == nil {
		return defaultAccountConcurrency
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.limit <= 0 {
		return defaultAccountConcurrency
	}
	return c.limit
}

func (s *Server) accountAvailable(accountID string) bool {
	if s.tokens != nil && !s.tokens.ScheduleEnabled(accountID) {
		return false
	}
	return s.accountPool.Available(accountID) && s.accountConcurrency.Available(accountID)
}

// accountUsable reports whether an account can be used at all, ignoring the
// transient concurrency limit. A busy account is still the correct owner of its
// sticky conversation, so this is the predicate to use when deciding whether a
// sticky binding is worth keeping.
func (s *Server) accountUsable(accountID string) bool {
	if s.tokens != nil && !s.tokens.ScheduleEnabled(accountID) {
		return false
	}
	return s.accountPool.Available(accountID)
}

func (s *Server) accountClient(accountID string) *chathub.Client {
	if acc, ok := s.tokens.Get(accountID); ok && acc.BoundProxy != "" {
		return s.clientForProxy(acc.BoundProxy)
	}
	return s.chat
}

func (s *Server) nextEligibleForTone(tried map[string]bool, tone string) (auth.AccountToken, bool) {
	for _, a := range s.tokens.List() {
		if tried[a.ID] || !s.tokens.ScheduleEnabled(a.ID) || !s.accountAvailable(a.ID) {
			continue
		}
		if s.accountPool != nil && s.accountPool.IsModelDenied(a.ID, tone) {
			continue
		}
		if tok, err := s.tokens.EnsureValid(a.ID); err == nil {
			return tok, true
		}
	}
	return auth.AccountToken{}, false
}

func (s *Server) chatWithAccount(ctx context.Context, accountID string, account chathub.Account, request chathub.Request) (chathub.Result, error) {
	tried := map[string]bool{}
	curID, curAcc := accountID, account
	if s.accountPool != nil && request.Tone != "" && s.accountPool.IsModelDenied(curID, request.Tone) {
		tried[curID] = true
		if next, ok := s.nextEligibleForTone(tried, request.Tone); ok {
			curID = next.ID
			curAcc = chathub.Account{AccessToken: next.AccessToken, OID: next.OID, TID: next.TID}
		}
	}
	for {
		tried[curID] = true
		reqCopy := request
		accCopy := curAcc
		release, err := s.accountConcurrency.Acquire(ctx, curID)
		if err != nil {
			return chathub.Result{}, err
		}
		if s.accountPool != nil {
			s.accountPool.MarkCall(curID)
		}
		result, err := s.accountClient(curID).Chat(ctx, accCopy, reqCopy)
		release()
		s.markAccountResult(curID, err)
		if errors.Is(err, chathub.ErrModelNotEntitled) && s.accountPool != nil && request.Tone != "" {
			s.accountPool.MarkModelNotEntitled(curID, request.Tone)
			if next, ok := s.nextEligibleForTone(tried, request.Tone); ok {
				curID = next.ID
				curAcc = chathub.Account{AccessToken: next.AccessToken, OID: next.OID, TID: next.TID}
				continue
			}
		} else if err == nil && s.accountPool != nil && request.Tone != "" {
			s.accountPool.ClearModelNotEntitled(curID, request.Tone)
		}
		return result, err
	}
}

func (s *Server) chatWithAccountEvents(ctx context.Context, accountID string, account chathub.Account, request chathub.Request, onEvent func(chathub.StreamEvent) error) (chathub.Result, error) {
	tried := map[string]bool{}
	curID, curAcc := accountID, account
	if s.accountPool != nil && request.Tone != "" && s.accountPool.IsModelDenied(curID, request.Tone) {
		tried[curID] = true
		if next, ok := s.nextEligibleForTone(tried, request.Tone); ok {
			curID = next.ID
			curAcc = chathub.Account{AccessToken: next.AccessToken, OID: next.OID, TID: next.TID}
		}
	}
	for {
		tried[curID] = true
		reqCopy := request
		accCopy := curAcc
		release, err := s.accountConcurrency.Acquire(ctx, curID)
		if err != nil {
			return chathub.Result{}, err
		}
		if s.accountPool != nil {
			s.accountPool.MarkCall(curID)
		}
		emitted := false
		wrapped := onEvent
		if onEvent != nil {
			wrapped = func(ev chathub.StreamEvent) error {
				if ev.Text != "" || ev.ToolName != "" || len(ev.Arguments) > 0 {
					emitted = true
				}
				return onEvent(ev)
			}
		}
		result, err := s.accountClient(curID).ChatWithEvents(ctx, accCopy, reqCopy, wrapped)
		release()
		s.markAccountResult(curID, err)
		if !emitted && errors.Is(err, chathub.ErrModelNotEntitled) && s.accountPool != nil && request.Tone != "" {
			s.accountPool.MarkModelNotEntitled(curID, request.Tone)
			if next, ok := s.nextEligibleForTone(tried, request.Tone); ok {
				curID = next.ID
				curAcc = chathub.Account{AccessToken: next.AccessToken, OID: next.OID, TID: next.TID}
				continue
			}
		} else if err == nil && s.accountPool != nil && request.Tone != "" {
			s.accountPool.ClearModelNotEntitled(curID, request.Tone)
		}
		return result, err
	}
}

func (s *Server) chatWithAccountReasoning(ctx context.Context, accountID string, account chathub.Account, request chathub.Request, onDelta, onReasoning func(string) error) (chathub.Result, error) {
	tried := map[string]bool{}
	curID, curAcc := accountID, account
	if s.accountPool != nil && request.Tone != "" && s.accountPool.IsModelDenied(curID, request.Tone) {
		tried[curID] = true
		if next, ok := s.nextEligibleForTone(tried, request.Tone); ok {
			curID = next.ID
			curAcc = chathub.Account{AccessToken: next.AccessToken, OID: next.OID, TID: next.TID}
		}
	}
	for {
		tried[curID] = true
		reqCopy := request
		accCopy := curAcc
		release, err := s.accountConcurrency.Acquire(ctx, curID)
		if err != nil {
			return chathub.Result{}, err
		}
		if s.accountPool != nil {
			s.accountPool.MarkCall(curID)
		}
		emitted := false
		var wrapDelta, wrapReason func(string) error
		if onDelta != nil {
			wrapDelta = func(d string) error {
				if d != "" {
					emitted = true
				}
				return onDelta(d)
			}
		}
		if onReasoning != nil {
			wrapReason = func(r string) error {
				if r != "" {
					emitted = true
				}
				return onReasoning(r)
			}
		}
		result, err := s.accountClient(curID).ChatWithReasoning(ctx, accCopy, reqCopy, wrapDelta, wrapReason)
		release()
		s.markAccountResult(curID, err)
		if !emitted && errors.Is(err, chathub.ErrModelNotEntitled) && s.accountPool != nil && request.Tone != "" {
			s.accountPool.MarkModelNotEntitled(curID, request.Tone)
			if next, ok := s.nextEligibleForTone(tried, request.Tone); ok {
				curID = next.ID
				curAcc = chathub.Account{AccessToken: next.AccessToken, OID: next.OID, TID: next.TID}
				continue
			}
		} else if err == nil && s.accountPool != nil && request.Tone != "" {
			s.accountPool.ClearModelNotEntitled(curID, request.Tone)
		}
		return result, err
	}
}
