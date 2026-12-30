package cli

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
)

// rootWithWaiter returns the real root command plus "wait", which blocks until its context ends.
func rootWithWaiter(started chan<- struct{}) *cobra.Command {
	var out bytes.Buffer
	root := NewRootCommand(BuildInfo{Version: "test"}, Deps{}, &out)
	root.AddCommand(&cobra.Command{Use: "wait", RunE: func(cmd *cobra.Command, _ []string) error {
		if started != nil {
			close(started)
		}
		<-cmd.Context().Done()
		return cmd.Context().Err()
	}})
	return root
}

func TestExecuteTimeout(t *testing.T) {
	root := rootWithWaiter(nil)
	root.SetArgs([]string{"wait", "--timeout", "50ms"})
	start := time.Now()
	err := Execute(context.Background(), root)
	if err == nil || !strings.Contains(err.Error(), "timed out after 50ms (--timeout)") {
		t.Fatalf("err = %v, want the --timeout message", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Errorf("took %s", time.Since(start))
	}
}

// Ctrl-C (the parent context canceled): exit code 130, one clear message.
func TestExecuteInterrupted(t *testing.T) {
	started := make(chan struct{})
	root := rootWithWaiter(started)
	root.SetArgs([]string{"wait"})
	ctx, cancel := context.WithCancel(context.Background())
	go func() { <-started; cancel() }()
	err := Execute(ctx, root)
	e, ok := errors.AsType[*ExitError](err)
	if !ok || e.Code != 130 || !strings.Contains(e.Error(), "interrupted") {
		t.Fatalf("err = %#v, want ExitError 130 interrupted", err)
	}
}

// serve and mcp run until stopped: --timeout does not apply to them.
func TestTimeoutSkipsLongRunning(t *testing.T) {
	root := rootWithWaiter(nil)
	for _, name := range []string{"serve", "mcp"} {
		cmd, _, err := root.Find([]string{name})
		if err != nil || timeoutApplies(cmd) {
			t.Errorf("%s: timeout applies = %v (%v)", name, timeoutApplies(cmd), err)
		}
	}
	if cmd, _, _ := root.Find([]string{"recommend"}); !timeoutApplies(cmd) {
		t.Error("recommend must honor --timeout")
	}
}

func TestTimeoutNegativeRefused(t *testing.T) {
	root := rootWithWaiter(nil)
	root.SetArgs([]string{"version", "--timeout", "-1s"})
	if err := Execute(context.Background(), root); err == nil || !strings.Contains(err.Error(), "--timeout") {
		t.Fatalf("err = %v, want a --timeout error", err)
	}
}
