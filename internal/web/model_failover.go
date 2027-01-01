package web

import (
	"context"
	"errors"
	"strings"

	"m365-copilot2api/internal/auth"
	"m365-copilot2api/internal/chathub"
)

// Cache only the exact effective model, license and scenario. A denial must
// never cool down the whole account or another model.
func modelRequestScope(req chathub.Request) string {
	if strings.TrimSpace(req.Tone) == "" {
		return ""
	}
	return strings.Join([]string{req.Tone, req.LicenseType, req.Scenario}, "\x00")
}

func (s *Server) recordModelDenial(id string, req chathub.Request, err error) {
	if s.accountPool == nil {
		return
	}
	scope := modelRequestScope(req)
	if errors.Is(err, chathub.ErrModelNotEntitled) {
		s.accountPool.MarkModelNotEntitled(id, scope)
	} else if err == nil {
		s.accountPool.ClearModelNotEntitled(id, scope)
	}
}

func modelFailoverSafe(req chathub.Request) bool {
	return req.ConversationID == "" && req.SessionID == "" &&
		req.ConversationSignature == "" && len(req.Attachments) == 0 &&
		len(req.PreviousMessages) == 0 && len(req.ConnectedFederatedIDs) == 0
}

func accountForToken(a auth.AccountToken) chathub.Account {
	return chathub.Account{AccessToken: a.AccessToken, OID: a.OID, TID: a.TID}
}

func modelFailoverCompatible(a, b auth.AccountToken) bool {
	ac := a.AccountType == "consumer" || auth.IsConsumerTenant(a.TID)
	bc := b.AccountType == "consumer" || auth.IsConsumerTenant(b.TID)
	return ac == bc && a.SystemPrompt == b.SystemPrompt && a.WebSearchDisabled == b.WebSearchDisabled
}

// Retry at the request owner, never inside a transport wrapper returning only
// Result. The caller receives the account that actually produced the result.
// Explicit accounts, bound sessions, uploaded resources and emitted output
// are ineligible. Non-entitlement exhaustion remains a 403, not a 429.
func (s *Server) chatWithModelFailover(ctx context.Context, acc auth.AccountToken, req chathub.Request, eligible bool, canRetry func() bool, attempt func(context.Context, auth.AccountToken) (chathub.Result, error)) (auth.AccountToken, chathub.Result, error) {
	eligible = eligible && modelFailoverSafe(req) && s.accountPool != nil
	if !eligible {
		res, err := attempt(ctx, acc)
		return acc, res, err
	}
	request := req
	account := accountForToken(acc)
	s.applyAccountDefaults(acc.ID, &account, &request)
	scope := modelRequestScope(request)
	var res chathub.Result
	var err error
	if scope != "" && s.accountPool.IsModelDenied(acc.ID, scope) {
		err = chathub.ErrModelNotEntitled
	} else {
		res, err = attempt(ctx, acc)
	}
	if !errors.Is(err, chathub.ErrModelNotEntitled) {
		return acc, res, err
	}
	for _, candidate := range s.tokens.List() {
		if ctx.Err() != nil || !canRetry() {
			break
		}
		if candidate.ID == acc.ID || !modelFailoverCompatible(acc, candidate) ||
			!s.accountAvailable(candidate.ID) || s.accountPool.IsModelDenied(candidate.ID, scope) {
			continue
		}
		next, tokenErr := s.tokens.EnsureValid(candidate.ID)
		if tokenErr != nil || next.ID != candidate.ID || next.OID == "" || next.TID == "" {
			continue
		}
		if !modelFailoverCompatible(acc, next) {
			continue
		}
		result, retryErr := attempt(ctx, next)
		if !errors.Is(retryErr, chathub.ErrModelNotEntitled) {
			return next, result, retryErr
		}
		if !canRetry() {
			return next, result, retryErr
		}
	}
	return acc, res, err
}
