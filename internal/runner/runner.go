// Package runner implements `undl run`: record any agent, even one without hooks, by snapshotting the
// workspace while the agent's command runs.
package runner

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/shaman-ai-labs/undoline/internal/core"
	"github.com/shaman-ai-labs/undoline/internal/redact"
	"github.com/shaman-ai-labs/undoline/internal/store"
)

// Run starts argv, snapshots the workspace every interval while it runs and once when it exits, and
// returns the command's exit code. Snapshots are only recorded when files changed.
func Run(ctx context.Context, c *core.Core, ws *store.Workspace, argv []string, interval time.Duration) (int, error) {
	agent := "run:" + filepath.Base(argv[0])
	cmdline := redact.Truncate(redact.String(strings.Join(argv, " ")), 300)
	if _, err := c.Checkpoint(ctx, ws, agent, "", "run-start", "start: "+cmdline, false); err != nil {
		return 1, err
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	// Ctrl-C reaches the agent directly through the terminal; undl catches (and drops) it to stay alive for the
	// final snapshot. Catching, not ignoring: an ignored signal would stay ignored in the agent too.
	interrupts := make(chan os.Signal, 4)
	signal.Notify(interrupts, syscall.SIGINT, syscall.SIGQUIT)
	defer signal.Stop(interrupts)
	sigs := make(chan os.Signal, 4)
	signal.Notify(sigs, syscall.SIGTERM, syscall.SIGHUP)
	defer signal.Stop(sigs)
	if err := cmd.Start(); err != nil {
		c.Checkpoint(ctx, ws, agent, "", "run-end", "could not start: "+err.Error(), false)
		return 127, err
	}
	stopForward := make(chan struct{})
	defer close(stopForward)
	go func() { // forwarding never waits for a snapshot in progress
		for {
			select {
			case s := <-sigs:
				cmd.Process.Signal(s)
			case <-interrupts:
			case <-stopForward:
				return
			}
		}
	}()
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	tick := time.NewTicker(interval)
	defer tick.Stop()
	snap := func(summary string) {
		sctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		defer cancel()
		c.Checkpoint(sctx, ws, agent, "", "change", summary, true)
	}
	var waitErr error
loop:
	for {
		select {
		case <-tick.C:
			snap("files changed while " + agent + " was running")
		case waitErr = <-done:
			break loop
		}
	}
	snap("files changed while " + agent + " was running")
	code := 0
	var ee *exec.ExitError
	if errors.As(waitErr, &ee) {
		code = ee.ExitCode()
		if code < 0 {
			code = 128 + int(ee.Sys().(syscall.WaitStatus).Signal())
		}
	} else if waitErr != nil {
		code = 1
	}
	c.Checkpoint(ctx, ws, agent, "", "run-end", "exit code "+strconv.Itoa(code), false)
	return code, nil
}
