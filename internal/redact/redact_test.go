package redact

import (
	"strings"
	"testing"
)

// Fake secrets are assembled at run time so that secret scanners never see a complete one in the source.
func fake(parts ...string) string { return strings.Join(parts, "") }

func TestString(t *testing.T) {
	cases := map[string]string{
		"export API_TOKEN=sk-abcdefghijklmnopqrstuv":                    "export API_TOKEN=[REDACTED]",
		fake("curl -H 'Authorization: Bea", "rer abcdefghijklmnop123'"): "curl -H 'Authorization: [REDACTED]'",
		"git clone https://user:pa55word@example.invalid/r.git":         "git clone https://[REDACTED]@example.invalid/r.git",
		`{"password": "hunter2"}`:                                       `{"password": [REDACTED]}`,
		fake("aws AK", "IAABCDEFGHIJKLMNOP"):                            "aws [REDACTED]",
		"token ghp_abcdefghijklmnopqrstuvwxyz0123456789":                "token [REDACTED]",
		"./deploy.sh --password hunter2 --api-key=abc":                  "./deploy.sh --password [REDACTED] --api-key=[REDACTED]",
		"go test ./... && ls -la":                                       "go test ./... && ls -la",
	}
	for in, want := range cases {
		if got := String(in); got != want {
			t.Errorf("String(%q) = %q, want %q", in, got, want)
		}
	}
	key := "-----BEGIN OPENSSH PRIVATE KEY-----\nabc\n-----END OPENSSH PRIVATE KEY-----"
	if got := String("x " + key); strings.Contains(got, "abc") {
		t.Errorf("private key not redacted: %q", got)
	}
}

func TestTruncateKeepsUTF8(t *testing.T) {
	s := strings.Repeat("日", 10)
	got := Truncate(s, 5)
	if !strings.HasSuffix(got, "…") || strings.ContainsRune(got[:len(got)-len("…")], '�') {
		t.Fatalf("bad truncate: %q", got)
	}
}
