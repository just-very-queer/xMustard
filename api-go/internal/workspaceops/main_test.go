package workspaceops

import (
	"context"
	"testing"
)

// TestMain fixes the seams that reach a Rust core or the working tree, so the package's
// tests never spawn one. The implicit working-change read (PAR-RCL-03) supplies both the
// focus paths and the seed symbol from one changetrack pass; left live it would run a
// core child for every plain recall test, so it is stubbed to nothing here and the tests
// that exercise it replace it themselves. A test that wants a different default sets it
// and restores it with t.Cleanup.
func TestMain(m *testing.M) {
	recallWorkingChanges = func(context.Context, string, string) workingChange { return workingChange{} }
	m.Run()
}
