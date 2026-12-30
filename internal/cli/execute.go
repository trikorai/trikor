package cli

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/spf13/cobra"
)

// longRunning commands run until stopped; --timeout does not apply to them.
var longRunning = map[string]bool{"serve": true, "mcp": true}

func timeoutApplies(cmd *cobra.Command) bool {
	for c := cmd; c != nil; c = c.Parent() {
		if longRunning[c.Name()] {
			return false
		}
	}
	return true
}

// errTimeout is the cause of a context ended by --timeout.
var errTimeout = errors.New("timed out")

// addTimeout registers --timeout on root and applies it to every command but serve and mcp.
// The timed context is also set on root, so Execute can tell a timeout from other errors.
func addTimeout(root *cobra.Command) {
	root.PersistentFlags().Duration("timeout", 0, "stop the whole run after this long, e.g. 20m (0 = no limit; not for serve or mcp)")
	var cancel context.CancelFunc = func() {}
	root.PersistentPreRunE = func(cmd *cobra.Command, _ []string) error {
		d, err := cmd.Flags().GetDuration("timeout")
		if err != nil {
			return fmt.Errorf("read --timeout flag: %w", err)
		}
		if d < 0 {
			return fmt.Errorf("--timeout must be >= 0, got %s", d)
		}
		if d == 0 || !timeoutApplies(cmd) {
			return nil
		}
		var ctx context.Context
		ctx, cancel = context.WithTimeoutCause(cmd.Context(), d, fmt.Errorf("%w after %s (--timeout)", errTimeout, d))
		cmd.SetContext(ctx)
		cmd.Root().SetContext(ctx)
		return nil
	}
	root.PersistentPostRun = func(*cobra.Command, []string) { cancel() }
}

// Execute runs root under ctx, which main cancels on Ctrl-C or SIGTERM. An interrupt becomes exit
// code 130, and a --timeout says so. Cancellation returns through the commands, so their deferred
// clean-ups (clones, temporary charts) have run by then.
func Execute(ctx context.Context, root *cobra.Command) error {
	err := root.ExecuteContext(ctx)
	switch {
	case err == nil:
		return nil
	case ctx.Err() != nil:
		return &ExitError{Code: 130, Err: fmt.Errorf("interrupted: %w", err)}
	}
	if rc := root.Context(); rc != nil {
		if cause := context.Cause(rc); errors.Is(cause, errTimeout) && !strings.Contains(err.Error(), cause.Error()) {
			return fmt.Errorf("%w: %w", cause, err)
		}
	}
	return err
}
