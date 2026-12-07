package workspaceops

import (
	"context"
	"testing"
)

// TestMain fixes the seams that reach a Rust core or the working tree, so the package's
// tests never spawn one. The implicit graph seed (PAR-RCL-03) reads the changed symbols
// from the working-change pass; left live it would run a core child for every plain
// recall test, so it is stubbed to none here and the tests that exercise it replace it
// themselves. A test that wants a different default sets it and restores it with t.Cleanup.
func TestMain(m *testing.M) {
	recallChangedSeed = func(context.Context, string, string) string { return "" }
	m.Run()
}
