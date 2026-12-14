package govstore

import (
	"context"
	"path/filepath"
	"testing"
)

// mainMigrationChecksums are the checksums main's build (045d68d0, schema version 6)
// records for migrations 1..6: the sha256 of each SQL file as main ships it. A store that
// build created carries exactly these rows, so this branch's 1..6 must keep them byte for
// byte, or Open answers ErrSchemaDrift for every store a main build ever opened.
var mainMigrationChecksums = map[int]string{
	1: "f620cc7bc3d9217f53c21753903b896fbdaddd7e14b085df33089d1d3d53f3fc",
	2: "f6b59f16532637554a356f78bcaece60e98f55e6392c008d0d01156e45f28771",
	3: "856ff7bda6096e209e781f3787285acd05f08e6d693c268e1fced0d2e5190a44",
	4: "c56ba84a08f6203fa148dcddb20f8eab9164552cd34d20b3bb47e112701f322b",
	5: "7c61dac35aada6423871eeb1936d88c923b7c431552d89472bbc7bee0facd4e9",
	6: "96e70cb141665dc5f84002a3d43f07e3a51d759cc96c2e412f96c6fd6c63dcb8",
}

// The migration table is the contiguous run 1..9, each version once: a duplicate version
// (two branches each adding "the next" step) fails every fresh Open on the version
// primary key, and a gap is a step no build can apply.
func TestMigrationTableIsContiguousFromOne(t *testing.T) {
	for i, m := range migrations {
		if m.version != i+1 {
			t.Fatalf("migrations[%d] is version %d, want %d", i, m.version, i+1)
		}
	}
	if LatestSchemaVersion() != 9 {
		t.Fatalf("latest schema version = %d, want 9", LatestSchemaVersion())
	}
	for v, sum := range mainMigrationChecksums {
		if got := Digest(migrations[v-1].sql); got != sum {
			t.Fatalf("migration %d checksum %s differs from main's %s: a main-built store would read as drifted", v, got, sum)
		}
	}
}

// A new file applies versions 1..9 once each, in order, under the names the table gives.
func TestFreshStoreAppliesVersionsOneToNineInOrder(t *testing.T) {
	s := openTestStore(t, nil)
	rows, err := s.readers.Query("SELECT version, name, checksum FROM schema_migrations ORDER BY rowid")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		var v int
		var name, sum string
		if err := rows.Scan(&v, &name, &sum); err != nil {
			t.Fatal(err)
		}
		if n >= len(migrations) {
			t.Fatalf("extra migration row %d %q", v, name)
		}
		m := migrations[n]
		if v != n+1 || v != m.version || name != m.name || sum != Digest(m.sql) {
			t.Fatalf("migration row %d = (%d, %q), want (%d, %q) with its checksum", n, v, name, n+1, m.name)
		}
		n++
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if n != 9 {
		t.Fatalf("a fresh store applied %d migrations, want 9", n)
	}
	if info, err := s.SchemaInfo(context.Background()); err != nil || info.Version != 9 {
		t.Fatalf("schema = %+v, %v; want version 9", info, err)
	}
}

// A store a main build created (migrations 1..6, ending in the run outcome verdicts)
// upgrades in place to 9: the write fence, the approval-time evidence fingerprint and
// the proposal repeats are applied once, main's six rows keep their checksums, and the
// data the main build wrote, including a run verdict, is still there.
func TestMainBuiltV6StoreUpgradesToNine(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "gov.db")
	all := migrations
	if all[5].version != 6 || all[5].name != "run outcome verdicts" {
		t.Fatalf("migration 6 is %d %q, want main's run outcome verdicts", all[5].version, all[5].name)
	}
	migrations = all[:6]
	t.Cleanup(func() { migrations = all })
	old, err := Open(ctx, path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	propose(t, old, "m1", "t", "a fact a main build recorded")
	run, created := recordRun(t, old, RunOutcomeInput{WorkspaceID: "ws1", Source: RunSourceLog, SourceKey: "k1",
		Status: RunFailed, VerdictV2: VerdictFailed, InfraReason: "runner lost", InfraTier: InfraTierAmbiguous})
	if !created {
		t.Fatal("the main-built store did not record the run")
	}
	if n := countRows(t, old, "SELECT count(*) FROM sqlite_schema WHERE name IN ('write_leases', 'write_fence_audit')"); n != 0 {
		t.Fatalf("a v6 store already has %d fence tables", n)
	}
	for v, sum := range mainMigrationChecksums {
		if n := countRows(t, old, "SELECT count(*) FROM schema_migrations WHERE version = ? AND checksum = ?", v, sum); n != 1 {
			t.Fatalf("the v6 store did not record main's checksum for migration %d", v)
		}
	}
	_ = old.Close()
	migrations = all

	s, err := Open(ctx, path, Options{})
	if err != nil {
		t.Fatalf("upgrade from a main-built v6 store: %v", err)
	}
	defer s.Close()
	if info, err := s.SchemaInfo(ctx); err != nil || info.Version != 9 {
		t.Fatalf("schema after upgrade = %+v, %v; want version 9", info, err)
	}
	if n := countRows(t, s, "SELECT count(*) FROM schema_migrations"); n != 9 {
		t.Fatalf("migration rows = %d, want 9", n)
	}
	for v, sum := range mainMigrationChecksums {
		if n := countRows(t, s, "SELECT count(*) FROM schema_migrations WHERE version = ? AND checksum = ?", v, sum); n != 1 {
			t.Fatalf("migration %d lost main's checksum in the upgrade", v)
		}
	}
	got, err := s.GetRunOutcome(ctx, "ws1", run.ID)
	if err != nil || got.VerdictV2 != VerdictFailed || got.InfraTier != InfraTierAmbiguous {
		t.Fatalf("the v6 run verdict was lost in the upgrade: %+v, %v", got, err)
	}
	if n := countRows(t, s, "SELECT repeats FROM entries WHERE id = 'm1'"); n != 1 {
		t.Fatalf("a v6 entry reads repeats = %d after the upgrade, want 1", n)
	}
	if n := countRows(t, s, "SELECT count(*) FROM pragma_table_info('votes') WHERE name IN ('evidence_fingerprint', 'evidence_manifest')"); n != 2 {
		t.Fatalf("votes has %d evidence columns after the upgrade, want 2", n)
	}
	// The fence works on the upgraded file: a grant, a fenced write under it, a release.
	f, err := s.AcquireWriteFence(ctx, "ws1", CurrentProcessFence())
	if err != nil {
		t.Fatalf("acquire on the upgraded store: %v", err)
	}
	if err := s.WithWriteFence(ctx, f, func(tx Tx) error {
		_, err := tx.InsertEntry(ctx, NewEntry{ID: "m2", WorkspaceID: "ws1", Title: "t", Content: "written under the fence"}, alice)
		return err
	}); err != nil {
		t.Fatalf("fenced write on the upgraded store: %v", err)
	}
	if err := s.ReleaseWriteFence(ctx, f); err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
	again, err := Open(ctx, path, Options{})
	if err != nil {
		t.Fatalf("reopen after the upgrade: %v", err)
	}
	_ = again.Close()
}
