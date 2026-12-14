package runner_test

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/shaman-ai-labs/undoline/internal/core"
	"github.com/shaman-ai-labs/undoline/internal/runner"
)

// The agent must start with Ctrl-C (SIGINT) and Ctrl-\ (SIGQUIT) working: a signal undl ignored would stay
// ignored in the agent, and Python or shell agents could then not be interrupted.
func TestAgentKeepsInterruptSignals(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("reads /proc")
	}
	t.Setenv("UNDL_DATA_DIR", filepath.Join(t.TempDir(), "data"))
	t.Setenv("UNDL_MIN_FREE_MB", "1")
	c, err := core.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	root := t.TempDir()
	res, err := c.Init(context.Background(), root)
	if err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "status")
	code, err := runner.Run(context.Background(), c, &res.Workspace,
		[]string{"sh", "-c", "grep SigIgn /proc/self/status > '" + out + "'"}, time.Second)
	if err != nil || code != 0 {
		t.Fatalf("run: code %d, %v", code, err)
	}
	b, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	mask, err := strconv.ParseUint(strings.TrimSpace(strings.TrimPrefix(string(b), "SigIgn:")), 16, 64)
	if err != nil {
		t.Fatalf("cannot parse %q", b)
	}
	if mask&(1<<1|1<<2) != 0 { // bit n-1 for signal n: SIGINT=2, SIGQUIT=3
		t.Fatalf("the agent starts with SIGINT or SIGQUIT ignored (SigIgn %x)", mask)
	}
}
