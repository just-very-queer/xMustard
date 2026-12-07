-- govstore schema, migration 0006: the canonical pipeline-run verdict (WS-N26).
--
-- A run outcome recorded a legacy status (`passed`, `failed`, `timed_out`) and its exit
-- code. This step adds the canonical, versioned classification beside them, on the same
-- row:
--
--   * verdict_v2 is one of `clean`, `incomplete` or `failed`. It is derived at record
--     time from what the record says about its execution and never replaces the legacy
--     status: the status, the exit code and any denominator keep their meaning, and a
--     client that does not know the field reads the row exactly as before. It is NULL
--     on a row written by an older build; the reader derives it then, so a stored NULL
--     is "not classified", not "clean".
--
--   * infra_reason and infra_tier are an optional, post-hoc infrastructure
--     classification. tier is `environment` (cannot plausibly be caused by the change)
--     or `ambiguous` (can come from either), and an ambiguous fault is never reported
--     as a confirmed environment one. The classification is advisory: it changes no
--     status and no denominator, and either both columns are set or neither is.
--
-- The columns are nullable and default to NULL, so the migration is additive and every
-- existing row keeps the interpretation it had.
ALTER TABLE run_outcomes ADD COLUMN verdict_v2 TEXT
  CHECK (verdict_v2 IS NULL OR verdict_v2 IN ('clean', 'incomplete', 'failed'));

ALTER TABLE run_outcomes ADD COLUMN infra_reason TEXT NOT NULL DEFAULT '';

ALTER TABLE run_outcomes ADD COLUMN infra_tier TEXT NOT NULL DEFAULT ''
  CHECK (infra_tier IN ('', 'environment', 'ambiguous'));
