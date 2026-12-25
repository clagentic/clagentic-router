// A CLI program that fails without writing anything must still say why, in
// InvokeError.Raw and in the log, without passing on the prompt, the model, the
// program path or the environment. Every row is driven through the real Invoke
// of all four CLI adapters.
package backend

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCLIAdapters_FailureReason(t *testing.T) {
	const marker = "MARKER"
	// Allowlisted by buildCLIEnv, so it does reach the subprocess environment.
	t.Setenv("LC_MARKER_TEST", marker+"env")
	// Keeps the subprocess HOME and credential sync away from the real ones.
	t.Setenv("HOME", t.TempDir())

	adapters := []struct {
		name  string
		build func(bin string) Adapter
	}{
		{"claude_cli", func(bin string) Adapter {
			return NewClaudeCLIAdapter("claude-test", marker+"model", bin, "", ThinkingOff, 0)
		}},
		{"codex_cli", func(bin string) Adapter {
			return NewCodexCLIAdapter("codex-test", marker+"model", "", "", "", bin)
		}},
		{"codex_subagent", func(bin string) Adapter {
			return NewCodexSubagentAdapter("codex-subagent-test", marker+"tier", bin, 0)
		}},
		{"gemini_cli", func(bin string) Adapter {
			return NewGeminiCLIAdapter("gemini-test", marker+"model", bin)
		}},
	}

	notRunnable := filepath.Join(t.TempDir(), "interpreter")
	if err := os.WriteFile(notRunnable, []byte("x"), 0600); err != nil {
		t.Fatalf("write interpreter: %v", err)
	}

	rows := []struct {
		name    string
		script  string
		noPATH  bool // the adapter's re-resolution finds no other binary
		expired bool
		want    ErrorType
		// cause follows "<adapter>: no output from the program: " in Raw.
		cause string
		// raw, when set, is the whole Raw instead.
		raw string
	}{
		{name: "interpreter not runnable", script: "#!" + notRunnable + "\n",
			want: ErrTypeUnknown, cause: "fork/exec: permission denied"},
		{name: "interpreter missing", script: "#!/nonexistent/interpreter\n", noPATH: true,
			want: ErrTypeNotFound, raw: "binary not found: fork/exec: no such file or directory"},
		{name: "silent exit status", script: "#!/bin/sh\nexit 3\n",
			want: ErrTypeUnknown, cause: "exit status 3"},
		{name: "silent signal", script: "#!/bin/sh\nkill -9 $$\n",
			want: ErrTypeUnknown, cause: "signal: killed"},
		{name: "writes to stderr", script: "#!/bin/sh\necho boom >&2\nexit 3\n",
			want: ErrTypeUnknown, raw: "boom\n"},
		{name: "writes to stdout", script: "#!/bin/sh\necho boom\nexit 3\n",
			want: ErrTypeUnknown, raw: "boom\n"},
		{name: "deadline passed and start fails", script: "#!" + notRunnable + "\n", expired: true,
			want: ErrTypeTimeout, raw: "context deadline exceeded"},
	}

	for _, row := range rows {
		for _, a := range adapters {
			t.Run(row.name+"/"+a.name, func(t *testing.T) {
				dir := filepath.Join(t.TempDir(), marker+"path")
				if err := os.Mkdir(dir, 0700); err != nil {
					t.Fatalf("mkdir: %v", err)
				}
				bin := filepath.Join(dir, a.name)
				if err := os.WriteFile(bin, []byte(row.script), 0755); err != nil {
					t.Fatalf("write bin: %v", err)
				}
				adapter := a.build(bin)
				if row.noPATH {
					// dir holds no file under a CLI's own name, and the
					// fixed search directories are emptied, so no installed
					// CLI on the host is picked up.
					prevDirs := extraBinDirs
					extraBinDirs = nil
					defer func() { extraBinDirs = prevDirs }()
					t.Setenv("PATH", dir)
					for _, v := range []string{"CLAUDE_BIN", "CODEX_BIN", "GEMINI_BIN"} {
						t.Setenv(v, "")
					}
				}

				var logs bytes.Buffer
				prev := slog.Default()
				slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
				defer slog.SetDefault(prev)

				ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
				if row.expired {
					ctx, cancel = context.WithDeadline(context.Background(), time.Now())
				}
				defer cancel()

				_, err := adapter.Invoke(ctx, &Request{Messages: []Message{{Role: "user", Content: marker + "prompt"}}})

				var ie *InvokeError
				if !errors.As(err, &ie) {
					t.Fatalf("err = %v, want *InvokeError", err)
				}
				if ie.Type != row.want {
					t.Errorf("Type = %q, want %q", ie.Type, row.want)
				}
				// The binary resolution log names the path by design; only the
				// failure lines are under test.
				var failure []string
				for _, line := range strings.Split(logs.String(), "\n") {
					if strings.Contains(line, "invoke failed") {
						failure = append(failure, line)
					}
				}
				logged := strings.Join(failure, "\n")

				switch {
				case row.cause != "":
					want := a.name + ": no output from the program: " + row.cause
					if ie.Raw != want {
						t.Errorf("Raw = %q, want %q", ie.Raw, want)
					}
					if !strings.Contains(logged, `reason="`+want+`"`) {
						t.Errorf("log %q does not carry reason %q", logged, want)
					}
				case row.want == ErrTypeNotFound:
					if !strings.HasSuffix(ie.Raw, row.raw) || !strings.Contains(logged, row.raw) {
						t.Errorf("Raw = %q, log = %q, want both to carry %q", ie.Raw, logged, row.raw)
					}
				default:
					if ie.Raw != row.raw {
						t.Errorf("Raw = %q, want %q", ie.Raw, row.raw)
					}
					if strings.Contains(logged, "reason=") {
						t.Errorf("log %q carries a reason", logged)
					}
				}
				// err.Error() is what /doctor returns and the router logs.
				for _, text := range []string{err.Error(), logged} {
					if strings.Contains(text, marker) {
						t.Errorf("marker passed on in %q", text)
					}
				}
			})
		}
	}
}
