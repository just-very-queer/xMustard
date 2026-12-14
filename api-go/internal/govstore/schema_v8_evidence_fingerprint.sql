-- govstore schema, migration 0008: approval-time evidence fingerprints (WS-N21).
--
-- A verdict already binds to the revision and the content digest it was cast on, but
-- not to the evidence outside that content: the files the memory is anchored to and
-- their hashes, and the anchor set itself. A proposal could be approved while `srv.go`
-- said one thing, the tree could change, and a later approval could promote it as if
-- every approver had checked the code as it is now.
--
-- An approve vote now carries a digest of the exact evidence set it rested on, and a
-- snapshot of that set (bounds applied by the Go layer) so a refusal can name the
-- paths and anchors that changed. The promotion re-reads the evidence inside its own
-- transaction and refuses the transition when an approval no longer matches. An empty
-- fingerprint is a verdict cast before this build: it is never silently treated as
-- fresh, because a promotion resting on it is refused with the explicit re-approval
-- path instead.
--
-- The columns live on votes rather than a side table: a verdict is replaced in place
-- when its principal votes again, and the fingerprint ages out with the verdict it
-- described. The width check is the digest's (SHA-256 hex), or empty.
ALTER TABLE votes ADD COLUMN evidence_fingerprint TEXT NOT NULL DEFAULT ''
  CHECK (length(evidence_fingerprint) IN (0, 64));

-- The canonical evidence snapshot behind the fingerprint, '' when the set was past the
-- Go layer's bound (the digest still compares) or the verdict predates the fingerprint.
ALTER TABLE votes ADD COLUMN evidence_manifest TEXT NOT NULL DEFAULT '';
