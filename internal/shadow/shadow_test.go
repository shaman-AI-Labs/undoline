package shadow

import (
	"strings"
	"testing"
)

func TestParseAddErrors(t *testing.T) {
	stderr := strings.Join([]string{
		"warning: could not open directory 'd/': Permission denied",
		"d/b: Permission denied",
		`error: open("u"): Permission denied`,
		"error: unable to index file 'u'",
		"error: 'nested/' does not have a commit checked out",
		"error: unable to index file 'nested/'",
		"warning: adding embedded git repository: lib",
		"hint: You've added another git repository inside your current repository.",
		"fatal: adding files failed",
	}, "\n")
	paths, ok := parseAddErrors(stderr)
	if !ok || strings.Join(paths, ",") != "d/,d/b,u,nested/" {
		t.Fatalf("paths = %v, ok = %v", paths, ok)
	}
	if _, ok := parseAddErrors("error: unable to write new index file\nfatal: adding files failed"); ok {
		t.Fatal("a failure that is not about one path must be an error")
	}
	if _, ok := parseAddErrors("fatal: Unable to create '/x/index.lock': File exists."); ok {
		t.Fatal("a lock failure must be an error")
	}
}
