// Package redact removes likely secrets from text before it is stored in the event log.
package redact

import "regexp"

var patterns = []*regexp.Regexp{
	regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY-----[\s\S]*?(-----END [A-Z ]*PRIVATE KEY-----|$)`),
	regexp.MustCompile(`\b(sk|rk|pk)-[A-Za-z0-9_-]{16,}`),
	regexp.MustCompile(`\bsk-ant-[A-Za-z0-9_-]{16,}`),
	regexp.MustCompile(`\bgh[pousr]_[A-Za-z0-9]{30,}`),
	regexp.MustCompile(`\bgithub_pat_[A-Za-z0-9_]{30,}`),
	regexp.MustCompile(`\bxox[baprs]-[A-Za-z0-9-]{10,}`),
	regexp.MustCompile(`\b(AKIA|ASIA)[0-9A-Z]{16}\b`),
	regexp.MustCompile(`\bAIza[0-9A-Za-z_-]{35}\b`),
	regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}`), // JWT
	regexp.MustCompile(`(?i)\b(bearer|basic)\s+[A-Za-z0-9._~+/=-]{12,}`),
	regexp.MustCompile(`(?i)(--?[a-z0-9-]*(password|passwd|secret|token|api-?key)[a-z0-9-]*)(=|\s+)("[^"]*"|'[^']*'|\S+)`), // CLI flags
	regexp.MustCompile(`(?i)([a-z0-9]+://)[^/\s:@]+:[^/\s@]+@`),                                                            // credentials in URLs
	regexp.MustCompile(`(?i)\b([a-z0-9_]*(password|passwd|pwd|secret|token|api[_-]?key|access[_-]?key|private[_-]?key)[a-z0-9_]*)(["']?\s*[=:]\s*)("[^"]*"|'[^']*'|\S+)`),
}

const mark = "[REDACTED]"

// String replaces every likely secret in s with [REDACTED].
func String(s string) string {
	for i, re := range patterns {
		switch i {
		case len(patterns) - 3:
			s = re.ReplaceAllString(s, "${1}${3}"+mark)
		case len(patterns) - 2:
			s = re.ReplaceAllString(s, "${1}"+mark+"@")
		case len(patterns) - 1:
			s = re.ReplaceAllString(s, "${1}${3}"+mark)
		default:
			s = re.ReplaceAllString(s, mark)
		}
	}
	return s
}

// Truncate shortens s to at most n bytes without splitting a UTF-8 character.
func Truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	cut := n
	for cut > 0 && s[cut]&0xC0 == 0x80 {
		cut--
	}
	return s[:cut] + "…"
}
