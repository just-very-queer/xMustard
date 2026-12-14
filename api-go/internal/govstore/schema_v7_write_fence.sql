-- govstore schema, migration 0007: governance write leases and their audit (WS-N6;
-- PAR-GOV-17).
--
-- Every governance mutation (propose, verify, promote, supersede, retract) runs in one
-- SQLite transaction already, so two writers cannot interleave inside a statement. What
-- the transaction alone cannot tell is whether the writer itself is still the live
-- writer: a process that stalled past its lease, or one that came back from a pause
-- after another process had taken over, would still hold its own connection and could
-- commit a late write. A monotonically increasing fencing token closes that: the writer
-- presents the token its lease granted, the transaction compares it inside the same
-- snapshot as the mutation, and a token from a superseded lease is refused.
--
-- One row per workspace is enough because every governance entry belongs to exactly one
-- workspace, and writers of different workspaces never race over the same entry. The
-- row outlives the lease: `holder = ''` means free, and `token` only ever grows, so a
-- token is never reissued.
--
-- A lease expires only when its holder process is proven gone (same host, same pid, same
-- process start marker). Wall-clock time alone never authorizes a takeover, so a slow
-- writer is waited for rather than stolen from. A holder on another host, or one whose
-- code cannot be read, is unknown: reclaim is refused and the caller gets a typed
-- conflict rather than a guess.
CREATE TABLE write_leases (
  workspace_id TEXT PRIMARY KEY,
  -- The next token this workspace will grant, or the one the current holder holds.
  -- Never decreases and is never reused, across reclaims and restarts.
  token        INTEGER NOT NULL CHECK (token >= 1),
  -- '' when the lease is free; otherwise the holder identity recorded at acquisition.
  holder       TEXT NOT NULL DEFAULT '',
  pid          INTEGER,
  -- An opaque per-platform process start marker (Linux: clock ticks since boot;
  -- darwin: microseconds since the epoch). It is only ever compared on the host that
  -- wrote it, so its unit stays a platform detail (pid reuse within one host is the
  -- race it exists to catch).
  start_marker INTEGER,
  -- The installation identity (/etc/machine-id, darwin's kern.uuid): a stable id that a
  -- hostname change does not move, compared before host so a renamed holder stays on
  -- the same machine and its lease stays reclaimable.
  machine      TEXT NOT NULL DEFAULT '',
  host         TEXT NOT NULL DEFAULT '',
  acquired_at  TEXT,
  updated_at   TEXT NOT NULL
) STRICT, WITHOUT ROWID;

-- One row per lease decision that matters: a lease taken over from a holder proven gone,
-- a fenced write or takeover refused (including an operator's clearance of a stuck
-- lease), and a grant that a live holder had to be refused for (the winner of a
-- contested take). A routine grant and release is not a decision and is not recorded, so
-- the routine write path does not grow this table by two rows per write; the lease row
-- above is the live state and the advanced token is what refuses a released holder. A
-- record names its holder by holder and token; a refusal names the holder and token that
-- tried, and a contested grant names the winner and the token it won under.
CREATE TABLE write_fence_audit (
  seq          INTEGER PRIMARY KEY AUTOINCREMENT,
  workspace_id TEXT NOT NULL,
  at           TEXT NOT NULL,
  outcome      TEXT NOT NULL CHECK (outcome IN ('reclaimed', 'refused', 'granted')),
  holder       TEXT NOT NULL DEFAULT '',
  token        INTEGER NOT NULL,
  prior_holder TEXT NOT NULL DEFAULT '',
  prior_token  INTEGER NOT NULL DEFAULT 0,
  pid          INTEGER,
  host         TEXT NOT NULL DEFAULT '',
  detail       TEXT NOT NULL DEFAULT ''
) STRICT;

-- The audit is read per workspace, newest last, in seq order, and is never rewritten.
CREATE INDEX write_fence_audit_workspace ON write_fence_audit (workspace_id, seq);

CREATE TRIGGER write_fence_audit_no_update BEFORE UPDATE ON write_fence_audit
BEGIN
  SELECT RAISE(ABORT, 'govstore: write fence audit is append-only');
END;

CREATE TRIGGER write_fence_audit_no_delete BEFORE DELETE ON write_fence_audit
BEGIN
  SELECT RAISE(ABORT, 'govstore: write fence audit is append-only');
END;

-- REPLACE would delete a conflicting row without firing the delete trigger while
-- recursive_triggers is off, so an insert may never reuse an existing seq.
CREATE TRIGGER write_fence_audit_no_replace BEFORE INSERT ON write_fence_audit
WHEN EXISTS (SELECT 1 FROM write_fence_audit WHERE seq = NEW.seq)
BEGIN
  SELECT RAISE(ABORT, 'govstore: write fence audit is append-only');
END;
