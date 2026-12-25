// internal/backend/subprocess.go — the one place CLI adapters construct their
// subprocess, so the kill bound is the same for all of them.
package backend

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"os/exec"
	"strings"
	"syscall"
	"time"
)

// SubprocessWaitDelay bounds how long cmd.Run waits for the subprocess's
// output pipes to close after its context is done.
//
// exec.CommandContext kills only the direct child. A CLI that forks helpers
// (a shell wrapper, an MCP server, a language runtime) leaves grandchildren
// holding the inherited stdout/stderr open, and without a WaitDelay cmd.Run
// blocks until they exit, which can be far past the deadline: the per-backend
// timeout Route applies would then be a no-op for exactly the adapters that
// need it. After this delay Run force-closes the pipes and returns.
//
// 3 s is long enough for a killed child's final buffered output to drain and
// short enough that a deadline overrun stays negligible next to the 180 s
// default timeout. Trade-off: a still-running grandchild is orphaned rather
// than reaped; this bounds the request, not the stray process.
//
// When the delay fires, Run returns an error (the kill's *exec.ExitError, or
// exec.ErrWaitDelay if the child had exited cleanly), so a deadline kill still
// reaches IsContextDeadlineKill as a non-nil error and classifies as timeout.
const SubprocessWaitDelay = 3 * time.Second

// newBoundedCommand is exec.CommandContext plus SubprocessWaitDelay. Every CLI
// adapter must build its subprocess here rather than calling
// exec.CommandContext directly.
func newBoundedCommand(ctx context.Context, bin string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.WaitDelay = SubprocessWaitDelay
	return cmd
}

// explainSilentFailure returns the logger and the InvokeError.Raw text for a
// failed run. When the text the failure was classified from is blank, whether
// or not the program wrote anything, both carry the cause instead; otherwise
// they are the default logger and classified.
//
// The cause is for people and must never be classified: "permission denied"
// from a program that did not start would read as an auth failure.
func explainSilentFailure(adapter string, err error, classified string) (*slog.Logger, string) {
	if strings.TrimSpace(classified) != "" {
		return slog.Default(), classified
	}
	reason := adapter + ": no error text from the program: " + subprocessCause(err)
	return slog.With("reason", reason), reason
}

// reportedFailureRaw is explainSilentFailure for a program that ended with
// status 0 and reported a failure in its output, on the paths that log nothing
// themselves: a blank report gets the cause and a log line.
func reportedFailureRaw(adapter, backendID string, errType ErrorType, reported string) string {
	logger, raw := explainSilentFailure(adapter, nil, reported)
	if raw != reported {
		logger.Info(adapter+" invoke failed", "backend", backendID, "error_type", errType)
	}
	return raw
}

// subprocessCause names why a run failed; a nil err is a run that ended with
// status 0. It is built only from the exit state, the system's error and fixed
// sentinel errors, never from err.Error(), which carries the program path.
func subprocessCause(err error) string {
	if err == nil {
		return "exit status 0"
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return exit.String()
	}
	var path *fs.PathError
	if errors.As(err, &path) {
		return path.Op + ": " + path.Err.Error()
	}
	var errno syscall.Errno
	if errors.As(err, &errno) {
		return errno.Error()
	}
	for _, known := range []error{exec.ErrNotFound, exec.ErrWaitDelay, context.Canceled} {
		if errors.Is(err, known) {
			return known.Error()
		}
	}
	return "unrecognised error"
}
