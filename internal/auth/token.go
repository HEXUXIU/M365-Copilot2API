package auth

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"m365-copilot2api/internal/outbound"
	"net/http"
	"net/url"
	"strings"
	"time"
)

type TokenSet struct {
	AccessToken  string    `json:"access_token"`
	RefreshToken string    `json:"refresh_token,omitempty"`
	IDToken      string    `json:"id_token,omitempty"`
	TokenType    string    `json:"token_type,omitempty"`
	Scope        string    `json:"scope,omitempty"`
	ExpiresIn    int       `json:"expires_in,omitempty"`
	ExpiresAt    time.Time `json:"expires_at"`
	Email        string    `json:"email,omitempty"`
	DisplayName  string    `json:"display_name,omitempty"`
	HomeOID      string    `json:"home_oid,omitempty"`
	TenantID     string    `json:"tenant_id,omitempty"`
	AccountType  string    `json:"account_type,omitempty"`
}

type tokenResponse struct {
	AccessToken   string `json:"access_token"`
	RefreshToken  string `json:"refresh_token"`
	IDToken       string `json:"id_token"`
	TokenType     string `json:"token_type"`
	Scope         string `json:"scope"`
	ExpiresIn     int    `json:"expires_in"`
	Error         string `json:"error"`
	ErrorDesc     string `json:"error_description"`
	CorrelationID string `json:"correlation_id"`
	TraceID       string `json:"trace_id"`
}

type OAuthError struct {
	Code          string
	AADSTS        string
	HTTPStatus    int
	CorrelationID string
	TraceID       string
}

func (e *OAuthError) Error() string {
	parts := []string{e.Code}
	if e.AADSTS != "" {
		parts = append(parts, e.AADSTS)
	}
	if e.HTTPStatus != 0 {
		parts = append(parts, fmt.Sprintf("HTTP %d", e.HTTPStatus))
	}
	return strings.Join(parts, ": ")
}

func (t TokenSet) Valid() bool {
	return t.AccessToken != "" && time.Now().Before(t.ExpiresAt.Add(-30*time.Second))
}

func ExchangeCode(code, verifier, redirect string) (TokenSet, error) {
	return ExchangeCodeWithOptions(code, verifier, ClientID(), redirect, Scope(), TokenEndpoint())
}

// ExchangeCodeWithOptions exchanges an authorization code against an explicit
// OAuth client/scope/token endpoint (used by both work/school and consumer MSA flows).
func ExchangeCodeWithOptions(code, verifier, clientID, redirect, scope, tokenEndpoint string) (TokenSet, error) {
	if clientID == "" {
		clientID = ClientID()
	}
	if scope == "" {
		scope = Scope()
	}
	if tokenEndpoint == "" {
		tokenEndpoint = TokenEndpoint()
	}
	form := url.Values{}
	form.Set("client_id", clientID)
	form.Set("grant_type", "authorization_code")
	form.Set("code", code)
	form.Set("redirect_uri", redirect)
	form.Set("code_verifier", verifier)
	form.Set("scope", scope)
	set, err := requestTokenTenant(form, tokenEndpoint, "ExchangeCode", "", "")
	if err != nil {
		return TokenSet{}, err
	}
	if IsConsumerTenant(set.TenantID) || strings.Contains(scope, "/sydney/v2/") {
		set.AccountType = "consumer"
		if set.TenantID == "" || set.TenantID == ConsumerMSATenantID {
			set.TenantID = ConsumerChatTenantID
		}
	}
	return set, nil
}

func Refresh(refreshToken, clientID, tokenEndpoint, oid, tid string) (TokenSet, error) {
	return RefreshWithOptions(refreshToken, clientID, Scope(), tokenEndpoint, oid, tid)
}

// RefreshWithOptions renews a token with an explicit scope and token endpoint.
func RefreshWithOptions(refreshToken, clientID, scope, tokenEndpoint, oid, tid string) (TokenSet, error) {
	form := url.Values{}
	if clientID == "" {
		clientID = ClientID()
	}
	if scope == "" {
		scope = Scope()
	}
	if tokenEndpoint == "" {
		tokenEndpoint = TokenEndpoint()
	}
	form.Set("client_id", clientID)
	form.Set("grant_type", "refresh_token")
	form.Set("refresh_token", refreshToken)
	form.Set("scope", scope)
	set, err := requestTokenTenant(form, tokenEndpoint, "Refresh", oid, tid)
	if err != nil {
		return TokenSet{}, err
	}
	if IsConsumerTenant(set.TenantID) || strings.Contains(scope, "/sydney/v2/") {
		set.AccountType = "consumer"
		if set.TenantID == "" || set.TenantID == ConsumerMSATenantID {
			set.TenantID = ConsumerChatTenantID
		}
	}
	return set, nil
}

// RefreshConsumer renews legacy broker-captured copilot.com MSA tokens that
// require Origin + brk_client_id + X-AnchorMailbox.
func RefreshConsumer(refreshToken, anchorMailbox, oid string) (TokenSet, error) {
	form := url.Values{}
	form.Set("client_id", DefaultClientID)
	form.Set("redirect_uri", ConsumerChatRedir)
	form.Set("scope", ConsumerScope())
	form.Set("grant_type", "refresh_token")
	form.Set("refresh_token", refreshToken)
	form.Set("client_info", "1")
	form.Set("brk_client_id", ConsumerBrokerID)
	form.Set("brk_redirect_uri", ConsumerBrokerRedir)
	if anchorMailbox != "" {
		form.Set("X-AnchorMailbox", anchorMailbox)
	}
	endpoint := ConsumerTokenEndpoint() + "?brk_client_id=" + ConsumerBrokerID
	req, err := http.NewRequest(http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return TokenSet{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", ConsumerOrigin)
	if anchorMailbox != "" {
		req.Header.Set("X-AnchorMailbox", anchorMailbox)
	}
	resp, err := outbound.HTTPClient().Do(req)
	if err != nil {
		return TokenSet{}, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return TokenSet{}, err
	}
	var tr tokenResponse
	if err := json.Unmarshal(body, &tr); err != nil {
		return TokenSet{}, fmt.Errorf("decode consumer token response: %w", err)
	}
	if tr.Error != "" {
		return TokenSet{}, fmt.Errorf("RefreshConsumer %s: %s", tr.Error, tr.ErrorDesc)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return TokenSet{}, fmt.Errorf("RefreshConsumer HTTP %d", resp.StatusCode)
	}
	if tr.AccessToken == "" {
		return TokenSet{}, fmt.Errorf("RefreshConsumer HTTP %d: empty access token", resp.StatusCode)
	}
	rt := tr.RefreshToken
	if rt == "" {
		rt = refreshToken
	}
	return TokenSet{
		AccessToken:  tr.AccessToken,
		RefreshToken: rt,
		IDToken:      tr.IDToken,
		TokenType:    tr.TokenType,
		Scope:        tr.Scope,
		ExpiresIn:    tr.ExpiresIn,
		ExpiresAt:    time.Now().Add(time.Duration(tr.ExpiresIn) * time.Second),
		HomeOID:      oid,
		TenantID:     ConsumerChatTenantID,
		AccountType:  "consumer",
	}, nil
}

// RefreshWithScope redeems the same account refresh token for a separately
// consented Microsoft resource, such as the Designer App Service used to
// download generated images. The caller must persist a rotated refresh token.
func RefreshWithScope(refreshToken, clientID, scope string) (TokenSet, error) {
	form := url.Values{}
	clientID = strings.TrimSpace(clientID)
	if clientID == "" {
		clientID = ClientID()
	}
	form.Set("client_id", clientID)
	form.Set("grant_type", "refresh_token")
	form.Set("refresh_token", refreshToken)
	form.Set("scope", scope)
	return requestToken(form)
}

func ROPC(username, password string) (TokenSet, error) {
	form := url.Values{}
	form.Set("client_id", ClientID())
	form.Set("grant_type", "password")
	form.Set("username", username)
	form.Set("password", password)
	form.Set("scope", Scope())
	return requestTokenTenant(form, Authority()+"/organizations/oauth2/v2.0/token", "ROPC", "", "")
}

func requestTokenTenant(form url.Values, endpoint string, caller string, oid, tid string) (TokenSet, error) {
	req, err := http.NewRequest(http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return TokenSet{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if oid != "" && tid != "" {
		req.Header.Set("X-AnchorMailbox", "Oid:"+oid+"@"+tid)
	}
	resp, err := outbound.HTTPClient().Do(req)
	if err != nil {
		return TokenSet{}, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return TokenSet{}, err
	}
	var tr tokenResponse
	if err := json.Unmarshal(body, &tr); err != nil {
		return TokenSet{}, fmt.Errorf("decode token response: %w", err)
	}
	if tr.Error != "" {
		return TokenSet{}, fmt.Errorf("%s %s: %s", caller, tr.Error, tr.ErrorDesc)
	}
	if tr.AccessToken == "" {
		return TokenSet{}, fmt.Errorf("%s HTTP %d: empty access token", caller, resp.StatusCode)
	}
	set := TokenSet{
		AccessToken:  tr.AccessToken,
		RefreshToken: tr.RefreshToken,
		IDToken:      tr.IDToken,
		TokenType:    tr.TokenType,
		Scope:        tr.Scope,
		ExpiresIn:    tr.ExpiresIn,
		ExpiresAt:    time.Now().Add(time.Duration(tr.ExpiresIn) * time.Second),
	}
	if claims, err := decodeJWTClaims(tr.AccessToken); err == nil {
		set.Email = firstNonEmpty(claims["unique_name"], claims["upn"], claims["preferred_username"], claims["email"])
		set.DisplayName = firstNonEmpty(claims["name"], set.Email)
		set.HomeOID = firstNonEmpty(claims["oid"], claims["sub"])
		set.TenantID = firstNonEmpty(claims["tid"], claims["tenant_id"])
	}
	// Consumer MSA access tokens are opaque, so fall back to id_token claims.
	if tr.IDToken != "" {
		if claims, err := decodeJWTClaims(tr.IDToken); err == nil {
			if set.Email == "" {
				set.Email = firstNonEmpty(claims["unique_name"], claims["upn"], claims["preferred_username"], claims["email"])
			}
			if set.DisplayName == "" {
				set.DisplayName = firstNonEmpty(claims["name"], set.Email)
			}
			if set.HomeOID == "" {
				set.HomeOID = firstNonEmpty(claims["oid"], claims["sub"])
			}
			if set.TenantID == "" {
				set.TenantID = firstNonEmpty(claims["tid"], claims["tenant_id"])
			}
		}
	}
	if exp, ok := jwtNumericClaim(tr.AccessToken, "exp"); ok {
		jwtExp := time.Unix(int64(exp), 0)
		diff := set.ExpiresAt.Sub(jwtExp)
		if diff < 0 {
			diff = -diff
		}
		if diff > 60*time.Second {
			log.Printf("[auth] ExpiresAt drift %.0fs from JWT exp; using JWT exp", diff.Seconds())
			set.ExpiresAt = jwtExp
		}
	}
	return set, nil
}

func requestToken(form url.Values) (TokenSet, error) {
	req, err := http.NewRequest(http.MethodPost, TokenEndpoint(), strings.NewReader(form.Encode()))
	if err != nil {
		return TokenSet{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := outbound.HTTPClient().Do(req)
	if err != nil {
		return TokenSet{}, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return TokenSet{}, err
	}
	var tr tokenResponse
	if err := json.Unmarshal(body, &tr); err != nil {
		return TokenSet{}, fmt.Errorf("decode token response: %w", err)
	}
	if tr.Error != "" {
		return TokenSet{}, &OAuthError{
			Code:          tr.Error,
			AADSTS:        aadstsCode(tr.ErrorDesc),
			HTTPStatus:    resp.StatusCode,
			CorrelationID: firstNonEmpty(tr.CorrelationID, resp.Header.Get("client-request-id")),
			TraceID:       firstNonEmpty(tr.TraceID, resp.Header.Get("x-ms-request-id")),
		}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return TokenSet{}, fmt.Errorf("token endpoint HTTP %d", resp.StatusCode)
	}
	if tr.AccessToken == "" {
		return TokenSet{}, fmt.Errorf("token endpoint HTTP %d: empty access token", resp.StatusCode)
	}
	set := TokenSet{
		AccessToken:  tr.AccessToken,
		RefreshToken: tr.RefreshToken,
		IDToken:      tr.IDToken,
		TokenType:    tr.TokenType,
		Scope:        tr.Scope,
		ExpiresIn:    tr.ExpiresIn,
		ExpiresAt:    time.Now().Add(time.Duration(tr.ExpiresIn) * time.Second),
	}
	if claims, err := decodeJWTClaims(tr.AccessToken); err == nil {
		set.Email = firstNonEmpty(claims["unique_name"], claims["upn"], claims["preferred_username"], claims["email"])
		set.DisplayName = firstNonEmpty(claims["name"], set.Email)
		set.HomeOID = firstNonEmpty(claims["oid"], claims["sub"])
		set.TenantID = firstNonEmpty(claims["tid"], claims["tenant_id"])
	}
	// Consumer MSA access tokens are opaque, so fall back to id_token claims.
	if tr.IDToken != "" {
		if claims, err := decodeJWTClaims(tr.IDToken); err == nil {
			if set.Email == "" {
				set.Email = firstNonEmpty(claims["unique_name"], claims["upn"], claims["preferred_username"], claims["email"])
			}
			if set.DisplayName == "" {
				set.DisplayName = firstNonEmpty(claims["name"], set.Email)
			}
			if set.HomeOID == "" {
				set.HomeOID = firstNonEmpty(claims["oid"], claims["sub"])
			}
			if set.TenantID == "" {
				set.TenantID = firstNonEmpty(claims["tid"], claims["tenant_id"])
			}
		}
	}
	if exp, ok := jwtNumericClaim(tr.AccessToken, "exp"); ok {
		jwtExp := time.Unix(int64(exp), 0)
		diff := set.ExpiresAt.Sub(jwtExp)
		if diff < 0 {
			diff = -diff
		}
		if diff > 60*time.Second {
			log.Printf("[auth] ExpiresAt drift %.0fs from JWT exp; using JWT exp", diff.Seconds())
			set.ExpiresAt = jwtExp
		}
	}
	if tr.IDToken != "" {
		if claims, err := decodeJWTClaims(tr.IDToken); err == nil {
			if set.Email == "" {
				set.Email = firstNonEmpty(claims["preferred_username"], claims["email"], claims["upn"])
				set.DisplayName = firstNonEmpty(claims["name"], set.Email)
				set.HomeOID = firstNonEmpty(claims["oid"], claims["sub"], set.HomeOID)
			}
			set.TenantID = firstNonEmpty(set.TenantID, claims["tid"], claims["tenant_id"])
		}
	}
	return set, nil
}

func aadstsCode(description string) string {
	const prefix = "AADSTS"
	start := strings.Index(description, prefix)
	if start < 0 {
		return ""
	}
	end := start + len(prefix)
	for end < len(description) && description[end] >= '0' && description[end] <= '9' {
		end++
	}
	if end == start+len(prefix) {
		return ""
	}
	return description[start:end]
}

func decodeJWTClaims(token string) (map[string]string, error) {
	parts := strings.Split(token, ".")
	if len(parts) < 2 {
		return nil, fmt.Errorf("invalid jwt")
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, err
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, err
	}
	out := map[string]string{}
	for k, v := range m {
		switch t := v.(type) {
		case string:
			out[k] = t
		}
	}
	return out, nil
}

func jwtNumericClaim(token, key string) (float64, bool) {
	parts := strings.Split(token, ".")
	if len(parts) < 2 {
		return 0, false
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return 0, false
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return 0, false
	}
	v, ok := m[key]
	if !ok {
		return 0, false
	}
	f, ok := v.(float64)
	return f, ok
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
