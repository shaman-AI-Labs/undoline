package datadir

import (
	"path/filepath"
	"runtime"
	"testing"
)

func TestWithin(t *testing.T) {
	root := filepath.Join(t.TempDir(), "project")
	cases := map[string]bool{
		root:                                         true,
		filepath.Join(root, "src", "a.go"):           true,
		filepath.Join(root, "..", "project-2"):       false, // a sibling whose name starts the same
		filepath.Join(filepath.Dir(root), "other"):   false,
		filepath.Join(root, "..", "project", "x.go"): true,
	}
	for p, want := range cases {
		if got := Within(root, filepath.Clean(p)); got != want {
			t.Errorf("Within(%q, %q) = %v, want %v", root, p, got, want)
		}
	}
	if runtime.GOOS == "windows" {
		if !Within(`C:\Work\Project`, `c:\work\project\file.txt`) {
			t.Error("paths on Windows must compare without regard to case")
		}
	}
}
