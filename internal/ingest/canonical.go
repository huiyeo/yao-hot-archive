package ingest

import (
	"crypto/sha256"
	"encoding/hex"
	"net/url"
	"sort"
	"strings"
)

var trackingQueryKeys = map[string]struct{}{
	"fbclid":    {},
	"gclid":     {},
	"mc_cid":    {},
	"mc_eid":    {},
	"ref":       {},
	"ref_src":   {},
	"spm":       {},
	"igshid":    {},
	"yclid":     {},
	"_hsenc":    {},
	"_hsmi":     {},
	"mkt_tok":   {},
	"feature":   {},
}

// CanonicalizeURL normalizes a material URL for idempotent deduplication.
func CanonicalizeURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return trimmed
	}

	u.Scheme = strings.ToLower(u.Scheme)
	u.Host = strings.ToLower(u.Host)
	u.Fragment = ""

	// Strip default ports.
	if u.Scheme == "http" && strings.HasSuffix(u.Host, ":80") {
		u.Host = strings.TrimSuffix(u.Host, ":80")
	} else if u.Scheme == "https" && strings.HasSuffix(u.Host, ":443") {
		u.Host = strings.TrimSuffix(u.Host, ":443")
	}

	// Clean tracking parameters and sort remaining query keys deterministically.
	if u.RawQuery != "" {
		q := u.Query()
		clean := url.Values{}
		for k, vals := range q {
			lower := strings.ToLower(k)
			if strings.HasPrefix(lower, "utm_") {
				continue
			}
			if _, drop := trackingQueryKeys[lower]; drop {
				continue
			}
			sortedVals := make([]string, len(vals))
			copy(sortedVals, vals)
			sort.Strings(sortedVals)
			clean[k] = sortedVals
		}
		u.RawQuery = clean.Encode()
	}

	if u.Path == "" {
		u.Path = "/"
	} else if u.Path != "/" {
		u.Path = strings.TrimRight(u.Path, "/")
	}

	return u.String()
}

// ContentFingerprint computes a stable SHA-256 fingerprint from normalized title and body.
func ContentFingerprint(title, body string) string {
	normTitle := normalizeText(title)
	normBody := normalizeText(body)
	sum := sha256.Sum256([]byte(normTitle + "\n" + normBody))
	return hex.EncodeToString(sum[:])
}

func normalizeText(s string) string {
	return strings.ToLower(strings.Join(strings.Fields(s), " "))
}
