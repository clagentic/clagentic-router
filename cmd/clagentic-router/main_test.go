package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestMain keeps the package's tests off what the host has set up. The client
// subcommands' env-file fallback is pointed at a path that cannot exist, so no
// test reads the token of an installed daemon from its env file. Git, run by a
// test or by the code under test, is kept off the global and system config and
// off any repository the environment names.
func TestMain(m *testing.M) {
	// Every GIT_ variable goes: GIT_DIR, GIT_WORK_TREE and their like each
	// redirect a command away from the directory it is started in.
	for _, entry := range os.Environ() {
		if name, _, _ := strings.Cut(entry, "="); strings.HasPrefix(name, "GIT_") {
			if err := os.Unsetenv(name); err != nil {
				panic(err)
			}
		}
	}
	for name, value := range map[string]string{
		// Nothing can exist below a device file, so there is nothing to clean up.
		"CLAGENTIC_ROUTER_ENV_FILE": filepath.Join(os.DevNull, "env"),
		"GIT_CONFIG_GLOBAL":         os.DevNull,
		"GIT_CONFIG_SYSTEM":         os.DevNull,
	} {
		if err := os.Setenv(name, value); err != nil {
			panic(err)
		}
	}
	os.Exit(m.Run())
}
