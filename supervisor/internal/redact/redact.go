package redact

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"strings"
)

type rule struct {
	name string
	re   *regexp.Regexp
	// needs lists literals of which at least one occurs in every match. Checking them first avoids
	// running the regexp (about 0.3ms per KB each) on text that cannot match.
	needs []string
	// fold marks case-insensitive rules, whose needs are lower case.
	fold bool
}

func (r rule) canMatch(s, lower string) bool {
	if r.fold {
		s = lower
	}
	for _, n := range r.needs {
		if strings.Contains(s, n) {
			return true
		}
	}
	return false
}

// foldCase lower-cases s the way (?i) matches it: U+017F also folds to "s" (ToLower handles U+212A).
func foldCase(s string) string {
	return strings.ReplaceAll(strings.ToLower(s), "\u017f", "s")
}

var rules = []rule{
	{"pem_key", regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.*?-----END [A-Z0-9 ]*PRIVATE KEY-----`), []string{"PRIVATE KEY-----"}, false},
	{"jwt", regexp.MustCompile(`eyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}`), []string{"eyJ"}, false},
	{"api_key", regexp.MustCompile(`\b(sk-[A-Za-z0-9_-]{10,}|ghp_[A-Za-z0-9]{20,}|gho_[A-Za-z0-9]{20,}|AKIA[0-9A-Z]{16}|AIza[0-9A-Za-z_-]{20,})`), []string{"sk-", "ghp_", "gho_", "AKIA", "AIza"}, false},
	{"db_uri_pass", regexp.MustCompile(`(postgres(?:ql)?|mysql|redis|mongodb(?:\+srv)?)://([^:\s/]+):([^@\s]+)@`), []string{"://"}, false},
	{"bearer", regexp.MustCompile(`(?i)(Bearer\s+)[A-Za-z0-9._~+/=-]{16,}`), []string{"bearer"}, true},
	{"env_secret_kv", regexp.MustCompile(`(?i)\b([A-Z0-9_]*(?:API_KEY|SECRET|TOKEN|PASSWORD|PASSWD|PRIVATE_KEY)[A-Z0-9_]*)\s*=\s*([^\s"';]{6,})`), []string{"api_key", "secret", "token", "password", "passwd", "private_key"}, true},
	{"email", regexp.MustCompile(`[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[A-Za-z]{2,}`), []string{"@"}, false},
}

// String redacts known secret/PII patterns deterministically before any persistence or logging.
// Passing a synthetic corpus establishes test coverage, not a universal guarantee against all possible secrets.
func String(s string) string {
	if s == "" {
		return s
	}
	out, lower := s, foldCase(s)
	for _, r := range rules {
		// lower is taken from the original text; earlier rules only remove literals or add tags that
		// no later rule needs to match, so it never hides a match.
		if !r.canMatch(out, lower) {
			continue
		}
		switch r.name {
		case "db_uri_pass":
			out = r.re.ReplaceAllString(out, `$1://$2:[REDACTED:db_password]@`)
		case "bearer":
			out = r.re.ReplaceAllString(out, `$1[REDACTED:bearer]`)
		case "env_secret_kv":
			out = r.re.ReplaceAllStringFunc(out, func(m string) string {
				parts := strings.SplitN(m, "=", 2)
				if len(parts) != 2 || strings.HasPrefix(strings.TrimSpace(parts[1]), "[REDACTED:") {
					return m
				}
				return parts[0] + "=" + hashTag("secret_kv", strings.TrimSpace(parts[1]))
			})
		default:
			out = r.re.ReplaceAllStringFunc(out, func(m string) string {
				return hashTag(r.name, m)
			})
		}
	}
	return out
}

func hashTag(kind, raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return fmt.Sprintf("[REDACTED:%s:%s]", kind, hex.EncodeToString(sum[:4]))
}

// OpaqueProfileID derives a stable, non-reversible local profile identifier from a provider + raw handle.
// Raw emails or account IDs are never stored in the returned identifier.
func OpaqueProfileID(provider, rawAccountHandle string) string {
	if rawAccountHandle == "" {
		return fmt.Sprintf("prof_%s_unknown", provider)
	}
	sum := sha256.Sum256([]byte(provider + ":" + strings.ToLower(strings.TrimSpace(rawAccountHandle))))
	return fmt.Sprintf("prof_%s_%s", provider, hex.EncodeToString(sum[:6]))
}

// Map recursively redacts string values inside an allowlisted map without mutating the caller's map.
func Map(in map[string]any) map[string]any {
	if in == nil {
		return nil
	}
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = Value(v)
	}
	return out
}

// Value recursively redacts strings in maps and slices.
func Value(v any) any {
	switch t := v.(type) {
	case string:
		return String(t)
	case map[string]any:
		return Map(t)
	case []any:
		out := make([]any, len(t))
		for i, elem := range t {
			out[i] = Value(elem)
		}
		return out
	case []string:
		out := make([]string, len(t))
		for i, elem := range t {
			out[i] = String(elem)
		}
		return out
	default:
		return v
	}
}

// TruncateSummary redacts and bounds summary strings so raw transcripts/files are never persisted.
func TruncateSummary(s string, maxLen int) string {
	clean := String(strings.TrimSpace(s))
	if maxLen > 0 && len(clean) > maxLen {
		return clean[:maxLen] + "...[truncated]"
	}
	return clean
}
