package chathub

import (
	"encoding/json"
	"net/url"
	"regexp"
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

func isImageURL(s string) bool {
	if strings.HasPrefix(s, "data:image/") {
		return true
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
