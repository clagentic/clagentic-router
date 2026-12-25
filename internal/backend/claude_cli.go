// internal/backend/claude_cli.go — adapter for the claude CLI (OAuth auth).
//
// Invokes: claude --print --verbose --setting-sources user --output-format stream-json --model <model> [--system-prompt <s>]
// Input: user prompt via stdin.
// Output: newline-delimited JSON stream. The final "result" line carries the
// response text and cost. Intermediate lines include rate_limit_event lines
// which are parsed and attached to the Response.
//
// The CLI must be installed and authenticated via OAuth (claude auth login)
// before this adapter can be used. No API key is required or supported here —
// for API key auth use anthropic_api adapter instead.
//
// Model alias behavior: the model string from BackendConfig is passed directly
// to the --model flag without transformation. The claude CLI resolves family
// aliases at invocation time — "claude-sonnet" resolves to the current default
// Sonnet version, "claude-haiku" to the current Haiku, "fable" to the current
// Fable (the top tier, above opus), etc. This means:
//   - Pinned version (claude-sonnet-4-6): always uses that exact release.
//   - Family alias (claude-sonnet): tracks the CLI's current default, which
//     updates with CLI upgrades. No restart or config change needed.
//
// The router does not parse, cache, or expand model strings. Resolution is
// entirely delegated to the claude CLI on each invocation.
//
// Cache token accounting (lr-718af0): the claude CLI's stream-json "result"
// line may carry a "usage" object with cache_creation_input_tokens/
// cache_read_input_tokens (the same underlying Anthropic Messages API
// fields anthropic_api.go parses) on some CLI versions, but this package's
// author has no permitted `claude` execution path (guard-bash denies it,
// same restriction documented in codex_cli.go's and gemini_cli.go's
// investigation comments) to confirm that shape against a live run of the
// actual stream-json output this adapter parses. Per CLAUDE.md's "verify
// per-provider assumptions against the live source, never generalize from
// one example" and this repo's own lr-60781e/lr-8dd85a/lr-82e68e lineage —
// where a plausible-but-unverified shape assumption was shipped and later
// found wrong — claudeOutput below does NOT add a speculative Usage field,
// and Response.CacheUsage is left nil for every claude_cli invocation:
// documented as an honest unverified gap, not a fabricated zero and not a
// guessed field name. TODO(lr-718af0): parse the real usage object once an
// agent with a permitted `claude` execution path captures the live
// stream-json shape (mirroring how codex_cli's cache fields were confirmed
// by a second agent's live run rather than this file's own author's read of
// the CLI's docs).
package backend

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
)

// claudeSubprocessHomeOnce guards lazy, first-use resolution of the
// subprocess HOME directory (see resolveClaudeSubprocessHome below). Shared
// by claude_cli.go and codex_subagent.go, which both invoke the same claude
// binary through the same isolated HOME.
var claudeSubprocessHomeOnce sync.Once

// claudeSubprocessHomeCached is the resolved path, populated exactly once by
// claudeSubprocessHomeOnce. Read only through resolveClaudeSubprocessHome().
var claudeSubprocessHomeCached string

// resolveClaudeSubprocessHome returns the HOME directory injected into every
// claude CLI subprocess, resolving and preparing it lazily on first call
// rather than at package init (lr-92ee18 B4). It must contain a ~/.claude
// directory with credentials but NO settings.json hooks — this prevents the
// operator's SessionStart/UserPromptSubmit hooks from firing inside
// router-spawned sessions, which would pollute stdout with hook telemetry
// and cause parseStreamJSON to fail with auth misclassification.
//
// Resolution order:
//  1. CLAGENTIC_ROUTER_SUBPROCESS_HOME env var (operator override)
//  2. {state_dir}/claude-home — created on first call if absent
//
// The credentials must be present at {home}/.claude/.credentials.json.
// On first call the subprocess home directory and a stub settings.json are
// created. Credential freshness is maintained by syncSubprocessCreds, called
// on each Invoke.
//
// WHY LAZY, NOT PACKAGE INIT (lr-92ee18 B4): this used to run
// unconditionally at package init via a `var x = func() string {...}()`
// initializer, which fires for every process that imports this package —
// including "version", "doctor", "health", and "update", none of which ever
// invoke a claude_cli or codex_subagent backend. On any host where the
// default state dir (/var/lib/clagentic-router, or its
// CLAGENTIC_ROUTER_STATE_DIR override) is not writable by the invoking user
// — the common case for a diagnostic CLI subcommand run as an unprivileged
// operator against a daemon that runs as a service account — os.MkdirAll
// failed and logged a permissions WARN on every single subcommand
// invocation, none of which use the path it was warning about. That false
// "broken install" impression opened every diagnostic session, drowning out
// signal from the checks the operator actually ran the subcommand to see.
// Resolving (and creating the directory) only on first real claude_cli/
// codex_subagent Invoke means a diagnostic-only session touches this code
// path zero times and creates zero directories — exactly the "genuinely
// unable" case this function still warns on, just never spuriously.
//
// Claude Code's per-project workspace trust dialog is NOT a control this
// daemon can rely on: "claude --print" (non-interactive, what this adapter
// and codex_subagent.go both use) never shows it at all — the CLI's own
// --print help text says so directly ("The workspace trust dialog is
// skipped when Claude is run in non-interactive mode"). A prior version of
// this file pre-accepted that dialog in the isolated HOME's .claude.json,
// gated by an operator-configured allowlist; that machinery has been
// removed because the dialog it was pre-accepting never fires in this call
// path, so it was gating nothing real. --setting-sources user below closes
// a caller-supplied working_dir's .claude/settings.json / CLAUDE.md
// exposure entirely, including the permissions.allow gap that --safe-mode
// alone left open — see the Invoke doc comment for the full history.
func resolveClaudeSubprocessHome() string {
	claudeSubprocessHomeOnce.Do(func() {
		claudeSubprocessHomeCached = computeClaudeSubprocessHome()
	})
	return claudeSubprocessHomeCached
}

// computeClaudeSubprocessHome does the actual resolution + on-disk
// preparation; split out from resolveClaudeSubprocessHome so the
// sync.Once-wrapping stays trivial to read. Never called more than once per
// process (guarded by claudeSubprocessHomeOnce).
func computeClaudeSubprocessHome() string {
	// Operator override takes precedence.
	if v := os.Getenv("CLAGENTIC_ROUTER_SUBPROCESS_HOME"); v != "" {
		return v
	}

	// Default: state dir sibling, which persists across restarts. Prefer
	// XDG_STATE_HOME / ~/.local/state when not root, matching
	// resolveDBPath's XDG resolution in cmd/clagentic-router/main.go — a
	// non-root deployment (no write access to /var/lib) still gets a usable
	// default without operator configuration (lr-92ee18 B4).
	stateDir := os.Getenv("CLAGENTIC_ROUTER_STATE_DIR")
	if stateDir == "" {
		stateDir = defaultSubprocessHomeStateDir()
	}
	home := filepath.Join(stateDir, "claude-home")
	claudeDir := filepath.Join(home, ".claude")

	if err := os.MkdirAll(claudeDir, 0700); err != nil {
		slog.Warn("claude_cli: failed to create subprocess home, hooks may fire",
			"path", home, "err", err)
		return ""
	}

	// Write an empty settings.json to suppress hook loading.
	settingsPath := filepath.Join(claudeDir, "settings.json")
	if _, err := os.Stat(settingsPath); os.IsNotExist(err) {
		// Minimal valid settings: empty object — no hooks, no MCP servers.
		if err2 := os.WriteFile(settingsPath, []byte("{}\n"), 0600); err2 != nil {
			slog.Warn("claude_cli: failed to write subprocess settings.json, hooks may fire",
				"path", settingsPath, "err", err2)
		}
	}

	return home
}

// defaultSubprocessHomeStateDir returns the default state directory root
// for the subprocess HOME when neither CLAGENTIC_ROUTER_SUBPROCESS_HOME nor
// CLAGENTIC_ROUTER_STATE_DIR is set: /var/lib/clagentic-router for root (the
// standard systemd-unit StateDirectory location, matching
// deploy/clagentic-router.service), or $XDG_STATE_HOME/clagentic-router
// (falling back to ~/.local/state/clagentic-router) for a non-root user —
// mirrors resolveDBPath's XDG resolution in cmd/clagentic-router/main.go so
// the two default-state-location decisions in this codebase agree. Returns
// "/var/lib/clagentic-router" as a last resort when HOME is also unset,
// preserving the pre-existing default for that edge case.
func defaultSubprocessHomeStateDir() string {
	if os.Geteuid() == 0 {
		return "/var/lib/clagentic-router"
	}
	if xdg := os.Getenv("XDG_STATE_HOME"); xdg != "" {
		return filepath.Join(xdg, "clagentic-router")
	}
	if home := os.Getenv("HOME"); home != "" {
		return filepath.Join(home, ".local", "state", "clagentic-router")
	}
	return "/var/lib/clagentic-router"
}

// resolveDaemonHomeFunc is the resolver used by syncSubprocessCreds to locate the daemon's
// home directory. It is a package-level variable so tests can inject a replacement
// without requiring OS-level env manipulation (e.g. to simulate a missing /etc/passwd).
// Production code always uses the real resolveDaemonHome implementation.
var resolveDaemonHomeFunc = resolveDaemonHome

// resolveDaemonHome returns the daemon's home directory for locating source credentials.
//
// Resolution order:
//  1. HOME environment variable (standard POSIX; set by most service managers)
//  2. os/user.Current().HomeDir (NSS / passwd lookup; works when HOME is unset)
//
// Returns an error if neither source yields a non-empty absolute path, so callers can
// emit a clear diagnostic rather than proceeding with a relative path that silently
// resolves against the daemon's cwd (typically "/" in a systemd unit).
func resolveDaemonHome() (string, error) {
	if h := os.Getenv("HOME"); h != "" {
		return h, nil
	}
	u, err := user.Current()
	if err != nil {
		return "", fmt.Errorf("HOME env var is unset and os/user lookup failed: %w; "+
			"set HOME in the service environment (e.g. Environment=HOME=/home/router in the systemd unit)", err)
	}
	if u.HomeDir == "" {
		return "", fmt.Errorf("HOME env var is unset and os/user returned an empty HomeDir; " +
			"set HOME in the service environment (e.g. Environment=HOME=/home/router in the systemd unit)")
	}
	return u.HomeDir, nil
}

// credsSyncMu guards concurrent credential resync calls from concurrent Invoke calls.
var credsSyncMu sync.Mutex

// credsSyncLastInfo caches the os.FileInfo of the source credentials file from the
// most recent successful sync so we can skip the copy when nothing has changed.
// Guarded by credsSyncMu.
var credsSyncLastInfo os.FileInfo

// syncSubprocessCreds ensures that the subprocess copy of .credentials.json is
// current with respect to the daemon's own HOME credentials.  It is called on
// every Invoke so that OAuth token rotations (which happen on the host, not in
// the subprocess home) propagate before the next request is dispatched.
//
// Mirroring is additive, deliberately: this function has no delete/prune
// step. If the source credentials file is removed from the daemon's real
// HOME (e.g. "claude auth logout"), the previously-synced subprocess copy
// remains in the subprocess HOME (resolveClaudeSubprocessHome) indefinitely
// — it is not proactively wiped. This is an intentional, documented
// property, decided identically
// for syncSubprocessAWSSSOCache below (lr-dbbcd3): the residual is a
// credential written 0600 inside an isolated HOME whose only reader is this
// daemon's own subprocess, and OAuth tokens expire on a timescale far
// shorter than "operator forgot this file exists" — there is no known path
// by which the stale copy grants access once it expires. The realistic cost
// is a confusing debugging session, not an exposure, and a prune here risks
// reintroducing the exact "subprocess authenticates with no valid token"
// failure class this sync function exists to prevent if it ever runs ahead
// of, or instead of, a refreshing write. See docs/BEDROCK.md's "Additive
// mirroring is a deliberate, documented property" section for the full
// analysis, which applies to this function and syncSubprocessAWSSSOCache
// identically — if that decision is ever revisited, both functions must
// change together, never just one.
//
// Algorithm:
//  1. Stat the source (daemon HOME).  If absent, log and return — do not clobber
//     a working copy with nothing.
//  2. Compare source mtime+size against the cached last-sync info.  If unchanged,
//     return immediately (hot path: a single Stat call per Invoke).
//  3. Compare SHA-256 of source vs copy.  This guards against clock skew and
//     filesystem timestamp granularity edge cases.
//  4. If different, write to a temp file then rename atomically so concurrent
//     reads of the destination never see a partial write.
//
// The function is safe for concurrent callers: credsSyncMu serialises the
// stat+copy path.  The hot-path stat (step 2) is also inside the lock because
// credsSyncLastInfo is shared state.
func syncSubprocessCreds(subprocessHome string) {
	if subprocessHome == "" {
		return
	}

	// Acquire the lock before calling resolveDaemonHomeFunc so that test
	// goroutines swapping the func variable cannot race with a concurrent
	// Invoke that is mid-resolution.  The resolver only reads env vars and
	// calls a syscall; holding the mutex across it is fine.
	credsSyncMu.Lock()
	defer credsSyncMu.Unlock()

	daemonHome, err := resolveDaemonHomeFunc()
	if err != nil {
		// Hard misconfiguration: HOME is unresolvable. Log at ERROR so this is
		// impossible to miss in the service journal, and return without touching
		// the subprocess copy. All claude_cli backends will fail to authenticate
		// until the operator sets HOME in the service environment.
		slog.Error("claude_cli: cannot resolve daemon home directory; credential sync disabled — "+
			"set HOME in the service environment (e.g. Environment=HOME=/home/router in the systemd unit)",
			"err", err)
		return
	}

	// Guard against a non-absolute home (e.g. empty string from a buggy lookup).
	// filepath.Join("", ...) collapses to a relative path that resolves against
	// the daemon's cwd ("/") — never what we want.
	if !filepath.IsAbs(daemonHome) {
		slog.Error("claude_cli: resolved home directory is not an absolute path; credential sync disabled",
			"home", daemonHome)
		return
	}

	src := filepath.Join(daemonHome, ".claude", ".credentials.json")
	dst := filepath.Join(subprocessHome, ".claude", ".credentials.json")

	srcInfo, statErr := os.Stat(src)
	if statErr != nil {
		if os.IsNotExist(statErr) {
			// Source credentials absent — do not clobber an existing subprocess copy.
			// This is the legitimate case where HOME resolves but the file doesn't exist
			// (e.g. the operator has not run "claude auth login" yet).
			slog.Warn("claude_cli: source credentials not found; subprocess copy unchanged",
				"src", src)
		} else {
			slog.Warn("claude_cli: could not stat source credentials; subprocess copy unchanged",
				"src", src, "err", statErr)
		}
		return
	}

	// Fast path: source stat unchanged since last sync.
	if credsSyncLastInfo != nil &&
		srcInfo.ModTime().Equal(credsSyncLastInfo.ModTime()) &&
		srcInfo.Size() == credsSyncLastInfo.Size() {
		return
	}

	// Slow path: read both files and compare content to handle clock skew.
	srcData, err := os.ReadFile(src)
	if err != nil {
		slog.Warn("claude_cli: could not read source credentials; subprocess copy unchanged",
			"src", src, "err", err)
		return
	}

	dstData, _ := os.ReadFile(dst) // missing dst is fine — we will create it

	srcHash := sha256.Sum256(srcData)
	dstHash := sha256.Sum256(dstData)

	if srcHash == dstHash {
		// Content identical; update cached info so future calls take the fast path.
		credsSyncLastInfo = srcInfo
		return
	}

	// Content differs — write atomically via temp file + rename.
	tmp := dst + ".tmp"
	if err := os.WriteFile(tmp, srcData, 0600); err != nil {
		slog.Warn("claude_cli: could not write temp credentials; subprocess copy unchanged",
			"tmp", tmp, "err", err)
		return
	}
	if err := os.Rename(tmp, dst); err != nil {
		slog.Warn("claude_cli: could not rename credentials into place; subprocess copy may be stale",
			"tmp", tmp, "dst", dst, "err", err)
		_ = os.Remove(tmp)
		return
	}

	credsSyncLastInfo = srcInfo
	slog.Info("claude_cli: refreshed subprocess credentials",
		"src", src, "dst", dst, "size", srcInfo.Size())
}

// awsSSOCacheSyncMu guards concurrent AWS SSO cache resync calls, mirroring
// credsSyncMu's role for .credentials.json. A separate mutex from
// credsSyncMu because the two syncs touch unrelated source/dest trees and
// serializing them together would only add contention with no correctness
// benefit.
var awsSSOCacheSyncMu sync.Mutex

// awsSSOCacheSyncLastState caches, per source filename, the mtime+size seen
// on the most recent successful sync — the directory analogue of
// credsSyncLastInfo. Guarded by awsSSOCacheSyncMu.
var awsSSOCacheSyncLastState map[string]os.FileInfo

// syncSubprocessAWSSSOCache mirrors ~/.aws/sso/cache/ from the daemon's real
// HOME into the isolated subprocess HOME, so a Bedrock-fronting AWS profile
// that resolves via SSO (sso_start_url/sso_session in ~/.aws/config) can
// resolve short-lived credentials inside the subprocess (lr-6572d5). Without
// this, the isolated HOME has no .aws directory at all, profile resolution
// falls through the AWS SDK credential chain to IMDS, and that hangs
// indefinitely on any non-EC2 host.
//
// This syncs ONLY ~/.aws/sso/cache/ — never ~/.aws/config, ~/.aws/credentials,
// or any other real-HOME state — to avoid regressing the isolation property
// the subprocess HOME (resolveClaudeSubprocessHome) exists to provide.
// AWS_PROFILE/AWS_REGION (env vars, already allowlisted in env.go) still
// carry which profile/region to use; this sync supplies only the cached
// token file that profile resolution needs to turn a profile NAME into
// credentials.
//
// Full-directory sync, not single-file: the SDK resolves the cache filename
// by hashing the profile's sso_start_url, which this function has no reason
// to duplicate — .claude/.credentials.json above is not selectively synced
// file-by-file either, and a partial reimplementation of the SDK's hashing
// scheme would be a second, drifting source of truth for something the SDK
// already owns.
//
// Verified no-op cases (majority deployment):
//   - OAuth hosts and static-credential Bedrock hosts (AWS_ACCESS_KEY_ID /
//     AWS_SECRET_ACCESS_KEY / AWS_SESSION_TOKEN) have no ~/.aws/sso/cache at
//     all — this function stats the source dir, finds it absent, logs at
//     Debug (not Warn/Error — this is the expected, common case, not a
//     misconfiguration), and returns without creating anything or touching
//     the subprocess HOME.
//   - A source dir that exists but is empty syncs zero files — also a no-op
//     on the destination.
//
// Safe to call unconditionally on every Invoke, same cadence as
// syncSubprocessCreds: the hot path (unchanged files) costs one Stat per
// cached filename.
//
// Mirroring is additive, deliberately, same as syncSubprocessCreds above:
// no delete/prune step exists on this path either. A source token file
// removed from the daemon's real HOME (e.g. an "aws sso logout" clearing
// the cache entry) leaves its previously-synced copy in the isolated
// subprocess HOME indefinitely. Decided intentional, not a defect
// (lr-dbbcd3) — see docs/BEDROCK.md's "Additive mirroring is a deliberate,
// documented property" section for the full analysis and why a prune was
// evaluated and rejected here specifically: it would need to handle the
// len(entries)==0 early return below (an entirely emptied srcDir — the
// exact full-logout case an operator would most expect a prune to run in)
// and must never risk removing a destination entry ahead of, or instead
// of, a refreshing write — the missing-token hang PR #51 (lr-6572d5) fixed.
// Any future change to this property must update syncSubprocessCreds
// identically; the two are decided together, not one at a time.
func syncSubprocessAWSSSOCache(subprocessHome string) {
	if subprocessHome == "" {
		return
	}

	awsSSOCacheSyncMu.Lock()
	defer awsSSOCacheSyncMu.Unlock()

	daemonHome, err := resolveDaemonHomeFunc()
	if err != nil {
		// Same hard-misconfiguration posture as syncSubprocessCreds: HOME is
		// unresolvable, so there is no source to sync from. Already logged
		// at ERROR by syncSubprocessCreds in the same Invoke call — avoid a
		// duplicate ERROR log here for the identical root cause.
		return
	}
	if !filepath.IsAbs(daemonHome) {
		// Same guard as syncSubprocessCreds — already logged there.
		return
	}

	srcDir := filepath.Join(daemonHome, ".aws", "sso", "cache")
	dstDir := filepath.Join(subprocessHome, ".aws", "sso", "cache")

	entries, err := os.ReadDir(srcDir)
	if err != nil {
		if os.IsNotExist(err) {
			// The majority-deployment no-op: OAuth hosts and
			// static-credential Bedrock hosts have no SSO cache at all.
			// Debug, not Warn — this is expected, not a misconfiguration.
			slog.Debug("claude_cli: no AWS SSO cache in daemon home; subprocess SSO cache sync skipped",
				"src", srcDir)
			return
		}
		slog.Warn("claude_cli: could not read AWS SSO cache dir; subprocess copy unchanged",
			"src", srcDir, "err", err)
		return
	}

	if len(entries) == 0 {
		return
	}

	if err := os.MkdirAll(dstDir, 0700); err != nil {
		slog.Warn("claude_cli: could not create subprocess AWS SSO cache dir",
			"dst", dstDir, "err", err)
		return
	}

	// newState is populated ONLY for entries that end this iteration in a
	// known-good state on disk — either the confirmed-unchanged fast path or
	// a completed write+rename. It must never record an entry on any failure
	// branch (stat, read, write, or rename): doing so banks the fresh
	// mtime+size before the destination actually reflects it, so the next
	// Invoke's fast path (awsSSOCacheSyncLastState comparison above) would
	// see a "match" and skip the file permanently, leaving a stale or
	// missing rotating SSO token silently un-synced. A dropped entry here
	// simply means the name is absent from next call's fast-path table, so
	// the next Invoke re-stats and retries it — the safe outcome.
	newState := make(map[string]os.FileInfo)
	synced := 0
	for _, entry := range entries {
		if entry.IsDir() {
			continue // SSO cache is a flat directory of *.json token files
		}
		name := entry.Name()

		srcPath := filepath.Join(srcDir, name)
		srcInfo, err := os.Stat(srcPath)
		if err != nil {
			slog.Warn("claude_cli: could not stat AWS SSO cache entry; skipped",
				"src", srcPath, "err", err)
			continue
		}

		// Fast path: unchanged since last sync (mtime+size), same as
		// syncSubprocessCreds's step 2. The destination is already known
		// good from a prior successful sync, so it is safe to re-record here.
		if prev, ok := awsSSOCacheSyncLastState[name]; ok &&
			prev.ModTime().Equal(srcInfo.ModTime()) && prev.Size() == srcInfo.Size() {
			newState[name] = srcInfo
			continue
		}

		srcData, err := os.ReadFile(srcPath)
		if err != nil {
			slog.Warn("claude_cli: could not read AWS SSO cache entry; skipped",
				"src", srcPath, "err", err)
			continue
		}

		dstPath := filepath.Join(dstDir, name)
		tmp := dstPath + ".tmp"
		if err := os.WriteFile(tmp, srcData, 0600); err != nil {
			slog.Warn("claude_cli: could not write temp AWS SSO cache entry",
				"tmp", tmp, "err", err)
			continue
		}
		if err := os.Rename(tmp, dstPath); err != nil {
			slog.Warn("claude_cli: could not rename AWS SSO cache entry into place",
				"tmp", tmp, "dst", dstPath, "err", err)
			_ = os.Remove(tmp)
			continue
		}

		// Write+rename succeeded — the destination now reflects srcInfo, so
		// it is safe to record.
		newState[name] = srcInfo
		synced++
	}

	if synced > 0 {
		slog.Info("claude_cli: refreshed subprocess AWS SSO cache",
			"src", srcDir, "dst", dstDir, "files_synced", synced)
	}

	awsSSOCacheSyncLastState = newState
}

// claudeOutput is the JSON shape of one line in claude --output-format stream-json stdout,
// and also of the single JSON object from --output-format json (used by codex_subagent).
// The "result" type carries the final response; "error" carries failure details.
// Other event types (e.g. rate_limit_event) are handled separately in ratelimit.go.
type claudeOutput struct {
	Type    string  `json:"type"`
	Subtype string  `json:"subtype"`
	Result  string  `json:"result"`
	CostUSD float64 `json:"cost_usd"`
	// Error fields (when type="error")
	Error   string `json:"error"`
	Message string `json:"message"`

	// IsError, TerminalReason, NumTurns, and Errors surface a --max-turns
	// budget exhaustion (lr-39ed6b): the CLI still emits a "result" line in
	// this case (not a bare "error" line), with IsError=true,
	// TerminalReason="max_turns", and Errors containing a human-readable
	// "Reached maximum number of turns (N)" message — the model's answer,
	// if it had one, is stranded in an unreturned tool_result and never
	// reaches Result. Before this field set existed, nothing in this
	// adapter read terminal_reason/errors/num_turns at all, so this exit
	// shape fell through to ErrTypeUnknown identically to an auth failure,
	// a network error, or a crashed subprocess (HOLDEN's grep against
	// merged main found zero matches for any of these field names).
	IsError        bool     `json:"is_error"`
	TerminalReason string   `json:"terminal_reason"`
	NumTurns       int      `json:"num_turns"`
	Errors         []string `json:"errors"`
}

// DefaultMaxTurns is the --max-turns ceiling used by claude_cli and
// codex_subagent when a backend's config leaves max_turns unset (0). Both
// adapters invoke the same claude binary and share this default.
//
// Why 5, not 1: Claude Code counts a tool-use step as consuming a turn, so
// --max-turns 1 spends the entire budget on a single tool call and leaves
// zero turns for the model to turn that tool_result into a final text
// answer — the CLI exits is_error:true / terminal_reason:max_turns with a
// correct answer stranded, unreturned, in a tool_result block (lr-39ed6b
// live-host reproduction: identical call succeeds at num_turns:2 with
// --max-turns 3). 1 is not "tight but workable" for any tool-using prompt;
// it is categorically broken for one.
//
// Why 5, not unbounded: this repo's Reviewer/Auditor chain prompts
// (router.yaml) instruct the model to check callers, imports, and tests —
// inherently multi-tool work. A handful of read/grep-style tool calls plus
// a final text answer is the expected shape for that workload; 5 gives
// headroom for several such rounds without adopting a policy of "however
// many turns the model wants." The router already bounds the cost and
// duration of a runaway loop through mechanisms independent of this flag:
// Router.Route wraps every Invoke in a context deadline of
// BackendConfig.Timeout() (TimeoutSeconds, default 3 minutes), which kills
// this adapter's subprocess via exec.CommandContext (built by
// newBoundedCommand, whose SubprocessWaitDelay keeps a grandchild that holds
// the output pipes from blocking Invoke's return), so no single Invoke runs
// longer than that plus SubprocessWaitDelay regardless of how many turns it
// consumes — the adapter itself enforces nothing, the bound lives in Route. The wire request body is
// separately bounded by MaxBytesReader at the HTTP boundary. So the marginal risk of raising this
// ceiling is more API calls billed per invocation (bounded by the timeout
// long before it becomes "unbounded"), not an unbounded loop — a materially
// different, and much smaller, risk than the ceiling's absence implied.
//
// Per-backend override (BackendConfig.MaxTurns) exists because a
// reviewer-chain backend and a quick-classification backend want different
// ceilings — CLAUDE.md's breadth principle argues against baking one
// workload's assumption into a shared daemon serving heterogeneous chains.
// Explicit config always wins, byte-identically: resolveMaxTurns only
// applies this default when the configured value is <= 0.
const DefaultMaxTurns = 5

// resolveMaxTurns returns configured when it is a positive value, else
// DefaultMaxTurns. Shared by claude_cli and codex_subagent so both adapters'
// --max-turns resolution is identical by construction, not by convention.
func resolveMaxTurns(configured int) int {
	if configured > 0 {
		return configured
	}
	return DefaultMaxTurns
}

// isMaxTurnsTermination reports whether a claudeOutput result line represents
// a --max-turns budget exhaustion rather than a normal completion or a
// different kind of error. Checked via TerminalReason first (the CLI's own
// structured field); Errors is a fallback for CLI versions/shapes where
// TerminalReason may be absent but the human-readable message is still
// present, matching the reporter's live capture
// ("Reached maximum number of turns (1)").
func isMaxTurnsTermination(o *claudeOutput) bool {
	if o.TerminalReason == "max_turns" {
		return true
	}
	for _, e := range o.Errors {
		if strings.Contains(strings.ToLower(e), "maximum number of turns") {
			return true
		}
	}
	return false
}

// ClaudeCLIAdapter calls the claude CLI subprocess.
type ClaudeCLIAdapter struct {
	id           string
	model        string
	effort       EffortLevel
	thinkingMode ThinkingMode
	maxTurns     int
	timeout      func() interface{} // unused; timeout via context

	mu      sync.Mutex
	binPath string
}

// NewClaudeCLIAdapter creates a new adapter for the given backend ID and model.
// binPathOverride is the explicit path to the binary (empty = auto-resolve).
// effort and thinkingMode are noted at construction; see Invoke for current support status.
// maxTurns is the --max-turns ceiling; <= 0 resolves to DefaultMaxTurns at
// Invoke time via resolveMaxTurns — see DefaultMaxTurns's doc for the full
// reasoning and CLAUDE.md's "explicit config always wins" guarantee this
// mirrors (a positive configured value is honored byte-identically, no
// default ever substituted).
func NewClaudeCLIAdapter(id, model, binPathOverride string, effort EffortLevel, thinkingMode ThinkingMode, maxTurns int) *ClaudeCLIAdapter {
	a := &ClaudeCLIAdapter{id: id, model: model, effort: effort, thinkingMode: thinkingMode, maxTurns: maxTurns}
	// Resolve and log the binary path at construction time so misconfigurations
	// surface in the startup log rather than silently at first invoke.
	a.binPath = ResolveBinPath("claude", binPathOverride, "CLAUDE_BIN")
	// TODO(lr-7d2f): wire effort and thinkingMode to claude CLI flags once the CLI
	// exposes --effort / --thinking flags. At time of writing (2026-05-28) the claude
	// CLI has no stable --effort flag. effort/thinkingMode config values on claude_cli
	// backends are accepted but have no effect; a warning is logged below.
	if effort != "" || thinkingMode != ThinkingOff {
		slog.Warn("claude_cli: effort/thinking_mode configured but not yet supported by the CLI; fields are ignored",
			"backend", id, "effort", effort, "thinking_mode", thinkingMode)
	}
	return a
}

func (a *ClaudeCLIAdapter) ID() string { return a.id }

// Capabilities reports the claude CLI adapter's wire protocol support.
// The subprocess path formats messages into a flat prompt string (see
// FormatMessages) with no tool, streaming, or image passthrough — Invoke
// never reads Request.Tools (FormatMessages only ever sees req.Messages)
// and never populates Response.ToolUses. This is a genuine transport gap,
// not merely an unimplemented translation: a subprocess CLI invoked via
// stdin/argv has no structured wire field to attach a tool schema to and no
// structured channel to parse a tool_use back out of (lr-add405).
func (a *ClaudeCLIAdapter) Capabilities() Capabilities {
	return Capabilities{SupportsTools: false, SupportsStreaming: false, SupportsImages: false}
}

// resolveBin returns the claude binary path, resolving once and caching.
func (a *ClaudeCLIAdapter) resolveBin() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.binPath == "" {
		a.binPath = ResolveBinary("claude", "CLAUDE_BIN")
	}
	return a.binPath
}

// refreshBin forces re-resolution (called after FileNotFoundError).
func (a *ClaudeCLIAdapter) refreshBin() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.binPath = ResolveBinary("claude", "CLAUDE_BIN")
	return a.binPath
}

// BinaryResolved implements BinaryChecker (lr-92ee18 B2).
func (a *ClaudeCLIAdapter) BinaryResolved() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.binPath != ""
}

// Invoke calls the claude CLI with the given request.
func (a *ClaudeCLIAdapter) Invoke(ctx context.Context, req *Request) (*Response, error) {
	// Resolved lazily, on first real Invoke — not at package init — so that
	// version/doctor/health/update subcommands (which never invoke this
	// adapter) never create this directory or warn about it (lr-92ee18 B4).
	subprocessHome := resolveClaudeSubprocessHome()

	// Refresh subprocess credentials before each invocation.  The host OAuth token
	// rotates over time; if the subprocess copy is stale the CLI returns an auth
	// error and the backend is marked offline.  syncSubprocessCreds is a no-op when
	// the source is unchanged (mtime+size fast path).
	syncSubprocessCreds(subprocessHome)

	// Mirror the daemon's AWS SSO token cache into the isolated subprocess
	// HOME (lr-6572d5). No-op on the majority deployment (OAuth hosts and
	// static-credential Bedrock hosts have no ~/.aws/sso/cache); see
	// syncSubprocessAWSSSOCache's doc for the full rationale.
	syncSubprocessAWSSSOCache(subprocessHome)

	bin := a.resolveBin()
	if bin == "" {
		return nil, &InvokeError{Type: ErrTypeNotFound, Raw: "claude binary not found on PATH"}
	}

	prompt, system := FormatMessages(req.Messages)
	if prompt == "" {
		return nil, &InvokeError{Type: ErrTypeSchema, Raw: "empty prompt after message formatting"}
	}

	// --verbose is required when combining --print with --output-format stream-json;
	// the claude CLI (>=2.1.173) rejects the combination without it. The flag does
	// not change the stream-json output format — it only unlocks the mode. (lr-1994)
	//
	// --setting-sources user restricts the CLI to loading ONLY user-scope
	// settings for the session — a caller-supplied working_dir's
	// .claude/settings.json (hooks, permissions.allow) and project
	// CLAUDE.md are never read, because the project settings source is
	// excluded entirely, not merely masked. This is real exposure to close
	// since "claude --print" shows no workspace trust dialog to gate any
	// of it.
	//
	// --safe-mode was tried first and found INSUFFICIENT: empirically
	// verified (scripts/verify-safe-mode-permissions.sh, run via `make
	// verify-safe-mode`) that --safe-mode suppresses project hooks and
	// CLAUDE.md auto-discovery, but a project .claude/settings.json
	// permissions.allow entry still granted the tool it named — identical
	// grant behavior with and without --safe-mode, absent entirely without
	// the rule, proving the grant is project-sourced and --safe-mode does
	// not touch it. --setting-sources user was then verified (same
	// harness, causality matrix varying only --setting-sources with the
	// rule held present: user -> denied, user,project -> granted,
	// project -> granted) to close that gap, while ALSO covering
	// everything --safe-mode covered (hooks/CLAUDE.md suppressed) — so
	// --safe-mode is dropped here in favor of --setting-sources user
	// alone, not stacked with it. Dropping --safe-mode also means
	// legitimate user-level customizations (permissions.allow entries in
	// the operator's own user-scope settings, not project-scope) still
	// apply, which --safe-mode would have discarded too.
	// docs/setting-sources-verification-run.txt is the committed evidence for this
	// specific run (CLI version + repo SHA recorded in the artifact) —
	// re-run the harness against a newer CLI to re-derive the claim rather
	// than trusting this prose. See README.md's "Workspace trust is not a
	// control this daemon can rely on" section for the full writeup.
	//
	// Unconditional, not config-gated: there is no safe reason for an
	// operator to opt back into executing an arbitrary caller-chosen
	// directory's hooks/CLAUDE.md/permissions inside a shared daemon
	// process. The trade-off is real and is not free: a caller wanting
	// repo-aware behavior (project CLAUDE.md context, skills) loses it —
	// there is currently no way to give a caller that context without also
	// giving their working_dir's config the ability to run inside this
	// process.
	//
	// --bare was considered and rejected: its own help text states Anthropic
	// auth under --bare is "strictly ANTHROPIC_API_KEY or apiKeyHelper ...
	// OAuth and keychain are never read" — this adapter's entire auth model
	// is the OAuth credentials file synced into the isolated subprocess HOME
	// above, so --bare would break authentication outright, not harden it.
	args := []string{
		"--print",
		"--verbose",
		"--setting-sources", "user",
		"--output-format", "stream-json",
		// See DefaultMaxTurns's doc for why this is not "1" and why it is
		// not unbounded (lr-39ed6b). a.maxTurns is per-backend config
		// (BackendConfig.MaxTurns); <= 0 resolves to DefaultMaxTurns —
		// explicit config always wins, byte-identically.
		"--max-turns", strconv.Itoa(resolveMaxTurns(a.maxTurns)),
	}
	if a.model != "" {
		args = append(args, "--model", a.model)
	}
	if system != "" {
		args = append(args, "--system-prompt", system)
	}
	// Prevent recursive hook firing when called from within a Claude session.
	// buildCLIEnv filters the daemon environment to the allowlist — router tokens
	// and API keys are not passed to the subprocess. (lr-c7ac)
	//
	// The subprocess HOME is overridden to subprocessHome (resolved lazily
	// above via resolveClaudeSubprocessHome — see its doc), which points at a
	// stub config dir with an empty settings.json — this is what suppresses
	// hooks, MCP servers, and memory loaded from ~/.claude, not any
	// CLAUDE_CONFIG_DIR setting. Without it, SessionStart hooks (e.g. LORE)
	// fire on every router invocation, polluting stdout with hook telemetry
	// and occasionally triggering auth misclassification in parseStreamJSON.
	extra := []string{"CLAGENTIC_DISABLE_RECALL=1"}
	if subprocessHome != "" {
		extra = append(extra, "HOME="+subprocessHome)
	}
	env := buildCLIEnv(extra)

	cmd := newBoundedCommand(ctx, bin, args...)
	cmd.Stdin = strings.NewReader(prompt)
	cmd.Env = env
	// Working directory: the HOME override above is the first of two hook-
	// suppression layers and covers ~/.claude-scoped hooks regardless of cwd.
	// cmd.Dir is the second, narrower layer — it covers project-scoped
	// ./CLAUDE.md and ./.claude/settings.json, which the HOME override does
	// not touch. Defaults to DefaultWorkingDir ("/") when the caller does not
	// supply req.WorkingDir; a validated, caller-supplied directory (see
	// ResolveWorkingDir at the wire boundary) is honored instead.
	cmd.Dir = req.WorkingDir
	if cmd.Dir == "" {
		cmd.Dir = DefaultWorkingDir
	}

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	err := cmd.Run()

	// Context-deadline kill check FIRST, before any exit-code normalization
	// or output-text classification (lr-2f35bd): a SIGKILL from
	// exec.CommandContext's own deadline watcher normalizes to a bare
	// nonzero exit code below, and the "context deadline exceeded" string
	// lives only in the Go err value — it is never present in the
	// subprocess's stdout/stderr for this adapter to classify against. See
	// IsContextDeadlineKill's doc for why ctx.Err(), not errors.Is on err
	// directly.
	if IsContextDeadlineKill(ctx, err) {
		slog.Info("claude_cli invoke failed: context deadline exceeded",
			"backend", a.id, "request_id", RequestIDFromCtx(ctx))
		return nil, &InvokeError{Type: ErrTypeTimeout, Raw: "context deadline exceeded"}
	}

	exitCode := 0
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			exitCode = ee.ExitCode()
		}
		// Re-resolve binary on FileNotFoundError
		if strings.Contains(err.Error(), "no such file") {
			bin = a.refreshBin()
			if bin == "" {
				raw := "claude binary not found: " + subprocessCause(err)
				slog.Info("claude_cli invoke failed",
					"backend", a.id, "error_type", ErrTypeNotFound, "reason", raw,
					"request_id", RequestIDFromCtx(ctx))
				return nil, &InvokeError{Type: ErrTypeNotFound, Raw: raw}
			}
		}
		if exitCode == 0 {
			exitCode = 1
		}
	}

	if err != nil || exitCode != 0 {
		// classificationText and Raw are now the SAME string (lr-c1d353):
		// previously "full" (stderr+full stdout) drove classification while
		// a separately-computed "raw" (stderr, or a stdout head when stderr
		// was empty) drove the Raw display field, so the logged/reported
		// error text was never guaranteed to be the text that produced
		// error_type — see extractClassificationText's doc for the fix.
		text := extractClassificationText(stdout.Bytes(), stderr.String())
		errType, patternID := ClassifyErrorWithPattern(text, exitCode)
		resetAt := ParseResetTime(text)
		logger, raw := explainSilentFailure("claude_cli", err, truncate(text, 500))
		logger.Info("claude_cli invoke failed",
			"backend", a.id, "exit_code", exitCode, "error_type", errType, "reset_at", resetAt,
			"request_id", RequestIDFromCtx(ctx),
			"stderr_len", stderr.Len(), "stdout_len", stdout.Len(), "matched_pattern_id", patternID)
		slog.Debug("claude_cli invoke failed: classified text excerpt",
			"backend", a.id, "request_id", RequestIDFromCtx(ctx),
			"classified_text_excerpt", ClassifiedTextExcerpt(text, patternID))
		return nil, &InvokeError{Type: errType, Raw: raw}
	}

	// Parse stream-json output: scan line by line.
	// The stream emits one JSON object per line. We look for the "result" line
	// (carries the final response) and rate_limit_event lines (quota telemetry).
	// All other line types are silently ignored for forward compatibility.
	return parseStreamJSON(stdout.Bytes(), req, a.id)
}

// extractClassificationText returns the text that ClassifyError should
// classify, and that InvokeError.Raw should report — the SAME string in
// both cases, by construction (lr-c1d353).
//
// MILLER's diagnosis of lr-c1d353 found that the previous nonzero-exit path
// classified against "full" (stderr + entire stdout) while reporting a
// SEPARATE "raw" string (stderr, or a truncated stdout HEAD when stderr was
// empty) as InvokeError.Raw. For a stream-json claude invocation, stdout is
// the whole event stream — tool names, session ids, cost floats, and the
// model's own prose — not error-only text, and stderr is frequently empty
// even on a real failure (claude writes diagnostics to stdout as stream
// events on many failure modes). That split let a harmless stream-json
// init event get logged as "the error" while classification silently ran
// against unrelated stream content elsewhere in stdout — the exact defect
// that produced the same payload classifying as unknown then rate_limit
// across two otherwise-identical runs.
//
// Fix: parse stdout as stream-json FIRST and, if it contains a type=="error"
// event or a "result" line carrying IsError/Errors/Error/Message, extract
// ONLY that field's text — never the surrounding stream. Fall back to
// stderr when stdout does not parse as stream-json at all, or parses but
// contains no error-bearing field (e.g. the subprocess crashed before
// writing any stream-json output, or exited nonzero for a reason the CLI
// never described in-band). Fall back to raw stdout only as a last resort,
// truncated by the caller exactly as before, so a genuinely undiagnosable
// failure is still visible rather than silently empty.
func extractClassificationText(stdout []byte, stderrStr string) string {
	if len(bytes.TrimSpace(stdout)) > 0 {
		if text, ok := errorTextFromStreamJSON(stdout); ok {
			return text
		}
	}
	if stderrStr != "" {
		return stderrStr
	}
	return string(stdout)
}

// isInitFrame reports whether sl is the claude CLI's type=="system",
// subtype=="init" stream-json line — the harmless, well-formed session-start
// event (session_id/cwd/tools/model/permissionMode) that is ALWAYS the
// first line of a stream-json invocation, success or failure alike. It
// carries no error information by construction and must never be treated as
// a candidate error-bearing line (lr-2f35bd, B5): a config-rejected model
// (claude CLI's 400 "provided model identifier is invalid") still emits
// this init frame before the CLI aborts, and naively taking "the first
// well-formed JSON object" as the error text reports this harmless frame
// instead of the real terminal diagnostic that follows it.
func isInitFrame(sl *claudeOutput) bool {
	return sl.Type == "system" && sl.Subtype == "init"
}

// errorTextFromStreamJSON scans stdout as newline-delimited stream-json
// looking for an error-bearing field: a type=="error" event's error/message,
// or a "result" line's Error/Message/Errors (the same fields parseStreamJSON
// itself checks on the success path — see its "error" case and the
// resultLine.IsError branch below). The init frame (isInitFrame) is skipped
// as a candidate entirely — see its doc.
//
// A line that fails to decode as claudeOutput JSON at all is captured as a
// CANDIDATE terminal diagnostic (lastNonJSONLine) rather than silently
// discarded, so long as at least one earlier line WAS well-formed
// stream-json (i.e. the CLI's output stream started normally, then emitted
// a plain-text diagnostic instead of a further JSON event on abort) — this
// closes the exact B5 gap: a config-rejected model still emits a
// well-formed init frame first, then aborts with a diagnostic that is not
// itself JSON, and the pre-fix scanner discarded that diagnostic outright
// once sawValidLine was already true from the init line. The LAST such line
// wins (not the first) because the CLI writes progress/banner output before
// its terminal diagnostic, matching codex_cli.go's tail-preference rationale
// (package doc) for the same reason.
//
// Returns ("", false) only when stdout never decoded as stream-json AT ALL
// (not even an init frame) and carried no non-JSON line either (empty
// stdout) — the caller falls back to stderr in that case, unchanged from
// before this fix.
func errorTextFromStreamJSON(stdout []byte) (string, bool) {
	scanner := bufio.NewScanner(bytes.NewReader(stdout))
	var sawValidLine bool
	var lastNonJSONLine string
	for scanner.Scan() {
		line := scanner.Bytes()
		if len(line) == 0 {
			continue
		}
		var sl claudeOutput
		if err := json.Unmarshal(line, &sl); err != nil {
			lastNonJSONLine = string(line)
			continue
		}
		sawValidLine = true

		if isInitFrame(&sl) {
			continue
		}

		if sl.Type == "error" {
			if sl.Error != "" {
				return sl.Error, true
			}
			if sl.Message != "" {
				return sl.Message, true
			}
		}
		if sl.Type == "result" && (sl.IsError || len(sl.Errors) > 0) {
			if len(sl.Errors) > 0 {
				return strings.Join(sl.Errors, "; "), true
			}
			if sl.Error != "" {
				return sl.Error, true
			}
			if sl.Message != "" {
				return sl.Message, true
			}
		}
	}
	if sawValidLine && lastNonJSONLine != "" {
		// The stream started as well-formed stream-json (at minimum the init
		// frame) and then emitted a plain-text terminal diagnostic instead of
		// a further JSON error event — this is the B5 shape. Report that
		// diagnostic rather than discarding it.
		return lastNonJSONLine, true
	}
	if !sawValidLine {
		// stdout never decoded as stream-json (e.g. plain crash output) —
		// tell the caller to fall back to stderr rather than silently
		// returning empty.
		return "", false
	}
	// Valid stream-json throughout, but no line carried an error-bearing
	// field and no non-JSON diagnostic line followed either — the nonzero
	// exit is not explained in-band by the stream (e.g. an early abort right
	// after init with nothing further written, or a reason the CLI does not
	// report as a structured event). Fall back to stderr.
	return "", false
}

// parseStreamJSON scans the stream-json output lines, extracts the result and any
// rate_limit_event, and returns a populated Response. Exported for testing.
func parseStreamJSON(data []byte, req *Request, backendID string) (*Response, error) {
	var (
		resultLine      *claudeOutput
		rateLimitEvt    *RateLimitEvent
		sawInitFrame    bool
		lastNonJSONLine string
	)

	scanner := bufio.NewScanner(bytes.NewReader(data))
	for scanner.Scan() {
		line := scanner.Bytes()
		if len(line) == 0 {
			continue
		}

		// Try rate_limit_event first — these lines have a distinctive type field.
		if evt := parseRateLimitEvent(line); evt != nil {
			rateLimitEvt = evt
			continue
		}

		// Decode the line to check its type field.
		var sl claudeOutput
		if err := json.Unmarshal(line, &sl); err != nil {
			// Not a rate_limit_event and not claudeOutput JSON either. Kept as
			// a candidate terminal diagnostic (lr-2f35bd, B5) rather than
			// silently discarded — see errorTextFromStreamJSON's identical
			// lastNonJSONLine rationale, which this zero-exit path mirrors.
			lastNonJSONLine = string(line)
			continue
		}

		if isInitFrame(&sl) {
			sawInitFrame = true
			continue
		}

		switch sl.Type {
		case "result":
			resultLine = &sl
		case "error":
			raw := sl.Error
			if raw == "" {
				raw = sl.Message
			}
			errType := ClassifyError(raw, 0)
			return nil, &InvokeError{Type: errType, Raw: reportedFailureRaw("claude_cli", backendID, errType, truncate(raw, 500))}
		}
		// All other event types are ignored.
	}

	if resultLine == nil {
		// No result line found. If the stream carried an init frame followed
		// by a plain-text diagnostic instead of a further JSON event, that
		// diagnostic — not the raw init-plus-diagnostic blob — is the real
		// failure text (lr-2f35bd, B5): the CLI aborted before producing a
		// result, so returning ANY of this stream as successful Content
		// would fabricate a completion the model never produced, the same
		// concern isMaxTurnsTermination's doc raises for max_turns.
		if sawInitFrame && lastNonJSONLine != "" {
			errType, patternID := ClassifyErrorWithPattern(lastNonJSONLine, 0)
			logger, raw := explainSilentFailure("claude_cli", nil, truncate(lastNonJSONLine, 500))
			logger.Info("claude_cli invoke failed (zero exit, init frame + non-JSON diagnostic)",
				"backend", backendID, "error_type", errType, "matched_pattern_id", patternID)
			return nil, &InvokeError{Type: errType, Raw: raw}
		}
		// No result line and no diagnostic beyond the init frame (or no
		// stream-json at all) — fall back to treating stdout as plain text
		// if non-empty, matching pre-existing behavior.
		content := strings.TrimSpace(string(data))
		if content == "" {
			return nil, &InvokeError{Type: ErrTypeSchema, Raw: "empty output from claude CLI"}
		}
		return &Response{
			Content:             content,
			PromptTokensEst:     EstimateTokens(req.Messages),
			CompletionTokensEst: len(content) / 4,
			RateLimitEvent:      rateLimitEvt,
		}, nil
	}

	// max_turns budget exhaustion (lr-39ed6b): checked before the generic
	// error-type branch below because a max_turns exit is not necessarily
	// carried as type="error" — the reporter's live capture showed
	// is_error:true, terminal_reason:max_turns on an otherwise normal
	// "result" line. Classified as ErrTypeMaxTurns rather than falling
	// through to ClassifyError's generic pattern match (which has no
	// max_turns pattern and would return ErrTypeUnknown) or being silently
	// treated as success — the model may have produced a correct answer in
	// an intermediate tool_result, but that result was never returned as
	// text, so this is a real, distinctly-labeled failure, not a degraded
	// success.
	if isMaxTurnsTermination(resultLine) {
		raw := strings.Join(resultLine.Errors, "; ")
		if raw == "" {
			raw = fmt.Sprintf("claude CLI terminated: terminal_reason=max_turns num_turns=%d", resultLine.NumTurns)
		}
		return nil, &InvokeError{Type: ErrTypeMaxTurns, Raw: reportedFailureRaw("claude_cli", backendID, ErrTypeMaxTurns, truncate(raw, 500))}
	}

	// Handle error type carried in the result line itself
	if resultLine.Type == "error" || resultLine.Error != "" || resultLine.IsError {
		raw := resultLine.Error
		if raw == "" {
			raw = resultLine.Message
		}
		if raw == "" && len(resultLine.Errors) > 0 {
			raw = strings.Join(resultLine.Errors, "; ")
		}
		errType := ClassifyError(raw, 0)
		return nil, &InvokeError{Type: errType, Raw: reportedFailureRaw("claude_cli", backendID, errType, truncate(raw, 500))}
	}

	content := strings.TrimSpace(resultLine.Result)
	if content == "" {
		return nil, &InvokeError{
			Type: ErrTypeSchema,
			Raw:  fmt.Sprintf("empty result in claude output: %s", truncate(string(data), 200)),
		}
	}

	promptEst := EstimateTokens(req.Messages)
	completionEst := len(content) / 4

	slog.Debug("claude_cli invoke ok",
		"backend", backendID,
		"content_len", len(content),
		"cost_usd", resultLine.CostUSD,
		"has_rate_limit_event", rateLimitEvt != nil,
	)

	return &Response{
		Content:             content,
		PromptTokensEst:     promptEst,
		CompletionTokensEst: completionEst,
		CostUSD:             resultLine.CostUSD,
		RateLimitEvent:      rateLimitEvt,
	}, nil
}
