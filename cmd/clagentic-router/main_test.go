package main

import (
	"os"
	"path/filepath"
	"testing"
)

// TestMain points the client subcommands' env-file fallback at a path that
// cannot exist, so no test reads the token of an installed daemon from
// /etc/clagentic/router/env.
func TestMain(m *testing.M) {
	// Nothing can exist below a device file, so there is nothing to clean up.
	if err := os.Setenv("CLAGENTIC_ROUTER_ENV_FILE", filepath.Join(os.DevNull, "env")); err != nil {
		panic(err)
	}
	os.Exit(m.Run())
}
