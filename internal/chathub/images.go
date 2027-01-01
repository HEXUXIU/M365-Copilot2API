package chathub

import (
	"encoding/json"
	"net/url"
	"regexp"
	"slices"
	"strings"
)

// imageExtPattern is compiled once: isImageURL runs for every candidate string
// in every frame, and recompiling per call dominated its cost.
var imageExtPattern = regexp.MustCompile(`\.(png|jpe?g|webp|gif)(&|$)`)

// imageKeyHints are the lowercase key fragments imageURLs can act on. A frame
// whose bytes contain none of them cannot yield an image URL, so it is skipped
// without a full json.Unmarshal into any.
var imageKeyHints = [...]string{"url", "src", "value", "data"}

// containsFold reports whether b contains sub, comparing ASCII letters case
// insensitively. sub must consist of lowercase ASCII letters only, which makes
// the `|0x20` fold exact (no false positives, no false negatives).
func containsFold(b []byte, sub string) bool {
	n := len(sub)
	if len(b) < n {
		return false
	}
	for i := 0; i+n <= len(b); i++ {
		j := 0
		for ; j < n; j++ {
			if b[i+j]|0x20 != sub[j] {
				break
			}
		}
		if j == n {
			return true
		}
	}
	return false
}

func mayContainImageKey(raw json.RawMessage) bool {
	for _, hint := range imageKeyHints {
		if containsFold(raw, hint) {
			return true
		}
	}
	return false
}

// Image quota denials can accompany a type-2 Success with no message.
func imageMeteringError(info any) error {
	items, _ := info.([]any)
	for _, item := range items {
		m, _ := item.(map[string]any)
		if m["hasAccess"] != false {
			continue
		}
		switch m["meterError"] {
		case "ImageGenInsufficientTokensThrottled":
			return ErrImageLimit
		case "ImageGenSystemCapacityThrottled":
			return ErrRateLimitNotice
		}
	}
	return nil
}

// appendGeneratedImages only accepts generation output. The general imageURLs
// walk also includes user attachments, tool results and search thumbnails.
func appendGeneratedImages(dst []string, msg map[string]any) []string {
	if author := msg["author"]; author != nil && author != "bot" {
		return dst
	}
	isProgress := msg["contentType"] == "image" && msg["contentOrigin"] == "ImageGeneration"
	if msg["contentType"] != "GraphicArt" && !isProgress {
		return dst
	}
	progress, _ := msg["contentGenerationProgressList"].([]any)
	for _, raw := range progress {
		entry, _ := raw.(map[string]any)
		if entry["contentType"] != "image" {
			continue
		}
		// Some completed GraphicArt messages omit status. Explicit status
		// must be Done (2), never a pending or failed preview.
		if status, ok := entry["status"]; ok && status != float64(2) {
			continue
		}
		refs, _ := entry["ImageReferenceUrls"].([]any)
		for _, ref := range refs {
			s, ok := ref.(string)
			if ok && isGeneratedImageURL(s) && !slices.Contains(dst, s) {
				dst = append(dst, s)
			}
		}
	}
	return dst
}

func isGeneratedImageURL(s string) bool {
	if strings.HasPrefix(s, "data:image/") {
		header, payload, ok := strings.Cut(s, ",")
		return ok && strings.HasSuffix(header, ";base64") && strings.Trim(payload, "\r\n") != "" && isStdBase64Payload(payload)
	}
	u, err := url.Parse(s)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil {
		return false
	}
	return imageExtPattern.MatchString(strings.ToLower(u.Path)) || imageExtPattern.MatchString(strings.ToLower(u.RawQuery))
}

// A final item can include the whole conversation, including old generations.
func appendFinalImages(dst []string, item map[string]any) []string {
	msgs, _ := item["messages"].([]any)
	if index, ok := item["firstNewMessageIndex"]; ok {
		n, ok := index.(float64)
		if !ok || n < 0 || n > float64(len(msgs)) || n != float64(int(n)) {
			return dst
		}
		msgs = msgs[int(n):]
	}
	for i := len(msgs) - 1; i >= 0; i-- {
		if m, _ := msgs[i].(map[string]any); m["author"] == "user" {
			msgs = msgs[i+1:]
			break
		}
	}
	for _, raw := range msgs {
		m, _ := raw.(map[string]any)
		dst = appendGeneratedImages(dst, m)
	}
	return dst
}

func imageURLs(raw []json.RawMessage) []string {
	seen := map[string]bool{}
	out := []string{}
	var walk func(any)
	walk = func(v any) {
		switch x := v.(type) {
		case []any:
			for _, e := range x {
				walk(e)
			}
		case map[string]any:
			for k, e := range x {
				lk := strings.ToLower(k)
				if s, ok := e.(string); ok && (lk == "url" || lk == "imageurl" || lk == "thumbnailurl" || lk == "downloadurl" || lk == "src" || lk == "value" || lk == "data") {
					if isImageURL(s) && !seen[s] {
						seen[s] = true
						out = append(out, s)
					}
					continue
				}
				// ImageReferenceUrls and similar fields hold image URLs as a
				// flat string array keyed by a *Urls name.
				if arr, ok := e.([]any); ok && strings.Contains(lk, "url") {
					for _, item := range arr {
						if s, ok := item.(string); ok && isImageURL(s) && !seen[s] {
							seen[s] = true
							out = append(out, s)
						}
					}
					continue
				}
				walk(e)
			}
		}
	}
	for _, r := range raw {
		if !mayContainImageKey(r) {
			continue
		}
		var v any
		if json.Unmarshal(r, &v) == nil {
			walk(v)
		}
	}
	return out
}

// isStdBase64Payload reports whether s decodes cleanly under
// base64.StdEncoding, without allocating the decoded bytes. It mirrors the
// decoder's acceptance rules: CR/LF are ignored, padding may only trail the
// data, at most two '=' are allowed, and the remaining length must be a
// multiple of four.
func isStdBase64Payload(s string) bool {
	n, pad := 0, 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '\r' || c == '\n' {
			continue
		}
		switch {
		case c == '=':
			pad++
			if pad > 2 {
				return false
			}
		case 'A' <= c && c <= 'Z', 'a' <= c && c <= 'z', '0' <= c && c <= '9', c == '+', c == '/':
			if pad > 0 {
				return false
			}
		default:
			return false
		}
		n++
	}
	return n%4 == 0
}

func isImageURL(s string) bool {
	if strings.HasPrefix(s, "data:image/") {
		comma := strings.IndexByte(s, ',')
		if comma < 0 {
			return false
		}
		return isStdBase64Payload(s[comma+1:])
	}
	u, err := url.Parse(s)
	if err != nil || u.Scheme != "https" {
		return false
	}
	// Designer-hosted generation URLs carry the extension in the query
	// (?path=.../dalle-xxx.png&dcHint=...); check path and query for markers.
	p := strings.ToLower(u.Path + "?" + u.RawQuery)
	if strings.Contains(p, "image") {
		return true
	}
	return imageExtPattern.MatchString(p)
}
