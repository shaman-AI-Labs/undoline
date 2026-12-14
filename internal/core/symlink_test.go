package core_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/shaman-ai-labs/undoline/internal/core"
)

// Regression (found by CI on macOS, where the temp folder /var/... is a symlink to /private/var/...):
// file paths given to the core through a symlinked route must still be snapshotted.
func TestStepPathsThroughSymlink(t *testing.T) {
	c, _ := env(t)
	base := t.TempDir()
	real := filepath.Join(base, "real")
	os.MkdirAll(real, 0o755)
	write(t, real, "app.txt", "v1\n")
	link := filepath.Join(base, "link")
	if err := os.Symlink(real, link); err != nil {
		t.Skip("symlinks not available:", err)
	}
	ctx := context.Background()
	res, err := c.Init(ctx, link)
	if err != nil {
		t.Fatal(err)
	}
	ws := &res.Workspace
	st := core.Step{Agent: "t", Tool: "Write", ToolUseID: "w", Paths: []string{filepath.Join(link, "app.txt")}}
	id, _ := c.BeginStep(ctx, ws, st)
	write(t, real, "app.txt", "v2\n")
	if err := c.EndStep(ctx, ws, st, true); err != nil {
		t.Fatal(err)
	}
	ev, _ := c.Store.Get(ctx, ws.ID, id)
	if strings.Join(ev.Files, ",") != "M app.txt" {
		t.Fatalf("change through a symlinked path not recorded: %v", ev.Files)
	}
}
