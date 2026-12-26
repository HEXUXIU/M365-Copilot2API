package web

import (
	"encoding/json"
	"net/http"
	"strings"
)

func errorMessage(raw []byte, fallback string) string {
	var v map[string]any
	if json.Unmarshal(raw, &v) == nil {
		if e, ok := v["error"].(map[string]any); ok {
			if s, ok := e["message"].(string); ok && s != "" {
				return s
			}
		}
	}
	if s := strings.TrimSpace(string(raw)); s != "" {
		return s
	}
	return fallback
}
func writeOpenAIError(w http.ResponseWriter, status int, typ, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"message": sanitizePublicInternalText(msg), "type": typ}})
}
func writeOpenAIErrorCode(w http.ResponseWriter, status int, typ, code, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"message": sanitizePublicInternalText(msg), "type": typ, "code": code}})
}
func writeResponsesError(w http.ResponseWriter, status int, typ, msg string) {
	writeOpenAIError(w, status, typ, msg)
}
func writeResponsesErrorCode(w http.ResponseWriter, status int, typ, code, msg string) {
	writeOpenAIErrorCode(w, status, typ, code, msg)
}
func writeAnthropicError(w http.ResponseWriter, status int, typ, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"type": "error", "error": map[string]any{"type": typ, "message": sanitizePublicInternalText(msg)}})
}
func writeAnthropicErrorCode(w http.ResponseWriter, status int, typ, code, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"type": "error", "error": map[string]any{"type": typ, "message": sanitizePublicInternalText(msg), "code": code}})
}

func openAIErrorCode(raw []byte) string {
	var v map[string]any
	if json.Unmarshal(raw, &v) == nil {
		if e, ok := v["error"].(map[string]any); ok {
			if s, ok := e["code"].(string); ok {
				return s
			}
		}
	}
	return ""
}

func writeAnthropicUpstreamError(w http.ResponseWriter, status int, raw []byte) {
	msg := errorMessage(raw, "upstream protocol error")
	if code := openAIErrorCode(raw); code != "" {
		typ := "api_error"
		if status == http.StatusForbidden && code == modelNotEntitledCode {
			typ = "permission_error"
		}
		writeAnthropicErrorCode(w, status, typ, code, msg)
		return
	}
	writeAnthropicError(w, status, "api_error", msg)
}

func writeResponsesUpstreamError(w http.ResponseWriter, status int, raw []byte) {
	msg := errorMessage(raw, "upstream protocol error")
	if code := openAIErrorCode(raw); code != "" {
		writeResponsesErrorCode(w, status, "upstream_error", code, msg)
		return
	}
	writeResponsesError(w, status, "upstream_error", msg)
}
