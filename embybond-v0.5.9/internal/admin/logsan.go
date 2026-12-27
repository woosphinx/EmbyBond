package admin

import (
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"
)

var (
	reJSONSecret = regexp.MustCompile(`(?i)"(uuid|password|passwd|pass|pw|privatekey|private_key|publickey|public_key|shortid|short_id|shortid|token|accesstoken|access_token|apikey|api_key|authorization|cookie|secret|psk)"\s*:\s*"[^"]*"`)
	reKVSecret   = regexp.MustCompile(`(?i)\b(password|passwd|pass|pw|token|access_token|accesstoken|api_key|apikey|secret|sig|signature|x-emby-token|authorization|cookie)\s*[=:]\s*("[^"]*"|'[^']*'|[^\s&"']+)`)
	reAuthHeader = regexp.MustCompile(`(?i)\b(bearer|basic)\s+[A-Za-z0-9._~+/=-]{6,}`)
	reUUID       = regexp.MustCompile(`(?i)\b[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}\b`)
	reLongB64    = regexp.MustCompile(`[A-Za-z0-9_+/=-]{32,}`)
	reURL        = regexp.MustCompile(`(?i)https?://[^\s"']+`)
)

// redactAdminLog performs pattern-based secret redaction before admin logs,
// API errors or process stderr reach the browser or system log. It is not tied
// to a single config and therefore also protects config validation errors.
// Callers that also know concrete node secrets should redact them explicitly as
// well (see stripSecrets).
func redactAdminLog(s string) string {
	// Control characters (including CR/LF/TAB and ANSI escapes input bytes) are
	// flattened so error text cannot forge extra log lines.
	var b strings.Builder
	for _, r := range s {
		switch {
		case r == '\n' || r == '\r' || r == '\t':
			b.WriteByte(' ')
		case r < 0x20 || r == 0x7f:
			// drop
		default:
			b.WriteRune(r)
		}
	}
	s = b.String()
	s = reURL.ReplaceAllStringFunc(s, func(raw string) string {
		// Keep only scheme://host; strip path/query/userinfo which may contain
		// signed tokens or Emby credentials.
		schemeEnd := strings.Index(raw, "://")
		if schemeEnd < 0 {
			return "<redacted-url>"
		}
		rest := raw[schemeEnd+3:]
		host := rest
		if i := strings.IndexAny(host, "/?#"); i >= 0 {
			host = host[:i]
		}
		if at := strings.LastIndex(host, "@"); at >= 0 {
			host = host[at+1:]
		}
		return raw[:schemeEnd+3] + host + "/[redacted]"
	})
	s = reJSONSecret.ReplaceAllString(s, `"$1":"<redacted>"`)
	s = reAuthHeader.ReplaceAllString(s, `$1 <redacted>`)
	s = reKVSecret.ReplaceAllString(s, `$1=<redacted>`)
	s = reUUID.ReplaceAllString(s, "<redacted-uuid>")
	s = reLongB64.ReplaceAllStringFunc(s, func(tok string) string {
		// Keep obvious non-secret long words (e.g. long error identifiers without
		// mixed token entropy) readable would be risky; redact all long tokens.
		// Preserve IPv4-ish / version-ish strings that contain dots (not matched).
		return "<redacted-token>"
	})
	return s
}

// safeTail returns a log-safe, UTF-8 valid tail of s limited to roughly max
// bytes after redaction.
func safeTail(s string, max int) string {
	s = redactAdminLog(strings.TrimSpace(s))
	if max <= 0 {
		return ""
	}
	if len(s) > max {
		cut := len(s) - max
		for cut < len(s) && !utf8.RuneStart(s[cut]) {
			cut++
		}
		s = s[cut:]
	}
	return s
}

func fmtRedacted(format string, args ...any) string {
	return redactAdminLog(fmt.Sprintf(format, args...))
}
