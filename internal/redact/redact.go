// Package redact removes likely secrets from text before it is stored in the event log.
package redact

import (
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"
)

const mark = "[REDACTED]"

type rule struct {
	re   *regexp.Regexp
	repl string // replacement; $1… keep the parts that are not secret
}

func r(expr, repl string) rule { return rule{regexp.MustCompile(expr), repl} }

var rules = []rule{
	r(`-----BEGIN [A-Z ]*PRIVATE KEY-----[\s\S]*?(-----END [A-Z ]*PRIVATE KEY-----|$)`, mark),
	r(`\b(sk|rk|pk)-[A-Za-z0-9_-]{16,}`, mark),
	r(`\bsk-ant-[A-Za-z0-9_-]{16,}`, mark),
	r(`\b(sk|rk|pk)_(live|test)_[A-Za-z0-9]{10,}`, mark), // Stripe
	r(`\bgh[pousr]_[A-Za-z0-9]{30,}`, mark),
	r(`\bgithub_pat_[A-Za-z0-9_]{30,}`, mark),
	r(`\bglpat-[A-Za-z0-9_-]{20,}`, mark), // GitLab
	r(`\bnpm_[A-Za-z0-9]{36}\b`, mark),
	r(`\bhf_[A-Za-z0-9]{30,}`, mark), // Hugging Face
	r(`\bxox[baprs]-[A-Za-z0-9-]{10,}`, mark),
	r(`\b(AKIA|ASIA)[0-9A-Z]{16}\b`, mark),
	r(`\bAIza[0-9A-Za-z_-]{35}\b`, mark),
	r(`\beyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}`, mark), // JWT
	r(`(?i)\b(bearer|basic)\s+[A-Za-z0-9._~+/=-]{12,}`, mark),
	// Passwords glued to a short flag: mysql -pSECRET, mariadb -p'x'; and sshpass -p SECRET.
	r(`(?i)(\b(?:mysql|mysqldump|mysqladmin|mariadb|mariadb-dump)\b[^\n|;&]*?\s-p)("[^"]*"|'[^']*'|\S+)`, "${1}"+mark),
	r(`(?i)(\bsshpass\s+-p\s*)("[^"]*"|'[^']*'|\S+)`, "${1}"+mark),
	// aws configure set aws_secret_access_key VALUE
	r(`(?i)(\b(?:aws_secret_access_key|aws_session_token)\s+)("[^"]*"|'[^']*'|\S+)`, "${1}"+mark),
	r(`(?i)(--?[a-z0-9-]*(password|passwd|secret|token|api-?key)[a-z0-9-]*)(=|\s+)("[^"]*"|'[^']*'|\S+)`, "${1}${3}"+mark), // CLI flags
	r(`(?i)([a-z0-9]+://)[^/\s:@]+:[^/\s@]+@`, "${1}"+mark+"@"),                                                            // credentials in URLs
	r(`(?i)\b([a-z0-9_]*(password|passwd|pwd|secret|token|api[_-]?key|access[_-]?key|private[_-]?key)[a-z0-9_]*)(["']?\s*[=:]\s*)("[^"]*"|'[^']*'|\S+)`, "${1}${3}"+mark),
}

// String replaces every likely secret in s with [REDACTED].
func String(s string) string {
	for _, x := range rules {
		s = x.re.ReplaceAllString(s, x.repl)
	}
	return s
}

var secretWords = map[string]bool{"password": true, "passwd": true, "pwd": true, "secret": true, "secrets": true,
	"token": true, "credential": true, "credentials": true, "auth": true, "authorization": true, "apikey": true,
	"privatekey": true, "accesskey": true, "passphrase": true}

var keySegments = regexp.MustCompile(`[A-Z]?[a-z0-9]+|[A-Z]+`)

// isSecretKey reports whether a key name holds a secret, by its words: "api_key", "authToken", "DB_PASSWORD"
// do; "author", "max_tokens" and "oauth_url" do not.
func isSecretKey(k string) bool {
	words := keySegments.FindAllString(k, -1)
	for i, w := range words {
		w = strings.ToLower(w)
		if secretWords[w] {
			return true
		}
		if i+1 < len(words) && strings.EqualFold(words[i+1], "key") && (w == "api" || w == "private" || w == "access") {
			return true
		}
	}
	return false
}

// maxValue is the longest string value Input keeps; longer ones (file contents, patches) are only measured.
const maxValue = 200

// Input summarizes a tool's JSON input for the event log: keys, numbers, booleans and short strings are kept
// (redacted), long strings such as file contents are replaced by their size, and values under keys that
// name a secret are dropped. The result is valid JSON. Input that is not a JSON object is redacted and cut.
func Input(raw []byte) string {
	var m map[string]any
	if json.Unmarshal(raw, &m) != nil || m == nil {
		return Truncate(String(string(raw)), 300)
	}
	b, err := json.Marshal(summarize(m, 0))
	if err != nil {
		return ""
	}
	if len(b) > maxInput { // never cut JSON in the middle: keep only the key names
		keys := make([]string, 0, len(m))
		for k := range m {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		b, _ = json.Marshal(map[string]any{"_keys": keys})
		if len(b) > maxInput {
			b, _ = json.Marshal(map[string]any{"_keys": len(keys)})
		}
	}
	return string(b)
}

const maxInput = 2000

func summarize(v any, depth int) any {
	switch x := v.(type) {
	case string:
		if len(x) > maxValue || strings.Contains(x, "\n") {
			return fmt.Sprintf("[%d bytes]", len(x))
		}
		return String(x)
	case map[string]any:
		if depth >= 2 {
			return fmt.Sprintf("[object, %d keys]", len(x))
		}
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		out := make(map[string]any, len(x))
		for _, k := range keys {
			if isSecretKey(k) {
				out[k] = mark
				continue
			}
			out[k] = summarize(x[k], depth+1)
		}
		return out
	case []any:
		if depth >= 2 || len(x) > 20 {
			return fmt.Sprintf("[list, %d items]", len(x))
		}
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = summarize(e, depth+1)
		}
		return out
	}
	return v // numbers, booleans, null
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
