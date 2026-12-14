package redact

import (
	"encoding/json"
	"fmt"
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

func TestMoreSecretFormats(t *testing.T) {
	cases := map[string]string{
		fake("charge sk_li", "ve_", "abcdefghijklmnop1234"):    "charge [REDACTED]",
		fake("glp", "at-", "abcdefghijklmnopqrstu"):            "[REDACTED]",
		fake("np", "m_", strings.Repeat("a", 36)):              "[REDACTED]",
		fake("h", "f_", strings.Repeat("b", 34)):               "[REDACTED]",
		"mysql -u root -pS3cret mydb":                          "mysql -u root -p[REDACTED] mydb",
		"sshpass -p 'pw' ssh host":                             "sshpass -p [REDACTED] ssh host",
		"aws configure set aws_secret_access_key abcdEFGH1234": "aws configure set aws_secret_access_key [REDACTED]",
		"ls -p src": "ls -p src",
	}
	for in, want := range cases {
		if got := String(in); got != want {
			t.Errorf("String(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestInputKeepsNoContentsAndStaysJSON(t *testing.T) {
	raw := []byte(`{"path":"src/a.go","content":"` + strings.Repeat("x", 500) + `","api_key":"abc","n":3,"opts":{"password":"p","mode":"w"}}`)
	got := Input(raw)
	var m map[string]any
	if err := json.Unmarshal([]byte(got), &m); err != nil {
		t.Fatalf("not JSON: %q", got)
	}
	if m["path"] != "src/a.go" || m["content"] != "[500 bytes]" || m["api_key"] != "[REDACTED]" || m["n"].(float64) != 3 {
		t.Fatalf("Input = %s", got)
	}
	if opts := m["opts"].(map[string]any); opts["password"] != "[REDACTED]" || opts["mode"] != "w" {
		t.Fatalf("nested values: %s", got)
	}
	if strings.Contains(got, "xxxxx") {
		t.Fatal("file contents stored")
	}
}

func TestSecretKeyNames(t *testing.T) {
	for k, want := range map[string]bool{"api_key": true, "authToken": true, "DB_PASSWORD": true, "privateKey": true,
		"author": false, "max_tokens": false, "oauth_url": false, "path": false, "keyboard": false} {
		if isSecretKey(k) != want {
			t.Errorf("isSecretKey(%q) != %v", k, want)
		}
	}
}

func TestInputNeverCutsJSON(t *testing.T) {
	m := map[string]any{}
	for i := 0; i < 40; i++ {
		m[fmt.Sprintf("field_%02d", i)] = map[string]any{"a": strings.Repeat("v", 150), "b": strings.Repeat("w", 150)}
	}
	got := Input(js(m))
	if !json.Valid([]byte(got)) || len(got) > 2000 {
		t.Fatalf("Input returned %d bytes, valid=%v", len(got), json.Valid([]byte(got)))
	}
}

func js(v any) []byte { b, _ := json.Marshal(v); return b }
