// internal/backend/subprocess.go — the one place CLI adapters construct their
// subprocess, so the kill bound is the same for all of them.
package backend

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"os/exec"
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
// failed run. A program that wrote nothing leaves classified empty, so both
// then carry the cause; otherwise they are the default logger and classified.
//
// The cause is for people and must never be classified: "permission denied"
// from a program that did not start would read as an auth failure.
func explainSilentFailure(adapter string, err error, stdout, stderr *bytes.Buffer, classified string) (*slog.Logger, string) {
	if stdout.Len() > 0 || stderr.Len() > 0 {
		return slog.Default(), classified
	}
	reason := adapter + ": no output from the program: " + subprocessCause(err)
	return slog.With("reason", reason), reason
}

// subprocessCause names why a run failed. It is built only from the exit state,
// the system's error and fixed sentinel errors, never from err.Error(), which
// carries the program path.
func subprocessCause(err error) string {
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
