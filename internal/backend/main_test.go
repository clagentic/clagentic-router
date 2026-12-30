// The claude_cli and codex_subagent adapters copy credentials from the home
// folder into a subprocess home under the state folder, which for root
// defaults to the folder an installed daemon uses. TestMain moves all of them
// into one temporary folder before any test can resolve them.
package backend

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// testRoot holds the source home, the state folder and so the claude home for
// one run of this package's tests.
var testRoot string

func TestMain(m *testing.M) {
	// os.Exit skips deferred calls, so the cleanup lives one level down.
	os.Exit(runInTestRoot(m))
}

func runInTestRoot(m *testing.M) int {
	root, err := os.MkdirTemp("", "backend-test-")
	if err != nil {
		fmt.Fprintln(os.Stderr, "create test root:", err)
		return 1
	}
	defer os.RemoveAll(root)
	testRoot = root

	home := filepath.Join(root, "home")
	state := filepath.Join(root, "state")
	if err := os.Mkdir(home, 0700); err != nil {
		fmt.Fprintln(os.Stderr, "create test home:", err)
		return 1
	}
	for name, value := range map[string]string{
		"HOME":                       home,
		"CLAGENTIC_ROUTER_STATE_DIR": state,
		"XDG_STATE_HOME":             state,
		// An inherited value would win over the state folder.
		"CLAGENTIC_ROUTER_SUBPROCESS_HOME": "",
	} {
		if err := os.Setenv(name, value); err != nil {
			fmt.Fprintln(os.Stderr, "set", name+":", err)
			return 1
		}
	}
	// With HOME empty the real resolver asks the passwd database, which names
	// the real home.
	resolveDaemonHomeFunc = func() (string, error) {
		if h := os.Getenv("HOME"); h != "" {
			return h, nil
		}
		return home, nil
	}
	return m.Run()
}

func TestPackageRun_HomesStayInTestRoot(t *testing.T) {
	inRoot := func(what, path string) {
		t.Helper()
		if testRoot == "" || !strings.HasPrefix(path, testRoot+string(os.PathSeparator)) {
			t.Fatalf("%s = %q, want a path inside the test root %q", what, path, testRoot)
		}
	}
	// The settings are checked first: resolving the claude home creates
	// folders, which must not happen at a path outside the root.
	if v := os.Getenv("CLAGENTIC_ROUTER_SUBPROCESS_HOME"); v != "" {
		t.Fatalf("CLAGENTIC_ROUTER_SUBPROCESS_HOME = %q, want empty", v)
	}
	inRoot("state folder", os.Getenv("CLAGENTIC_ROUTER_STATE_DIR"))
	source, err := resolveDaemonHomeFunc()
	if err != nil {
		t.Fatalf("resolve source home: %v", err)
	}
	inRoot("credential source home", source)
	inRoot("claude home", resolveClaudeSubprocessHome())
}
