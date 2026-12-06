# Peer registry

`PEER_REGISTRY.json` records curated source liveness and canonical repository URLs for the projects in the parity research. Refresh it manually when checking for upstream moves or new commits:

```sh
python3 scripts/check_peer_registry.py --write
```

To check whether the checked-in registry is current without changing it, run:

```sh
python3 scripts/check_peer_registry.py --check
```

The checker updates canonical URLs after redirects and refreshes last-commit dates, but never changes the curated `source_present`, `superseded_by`, `verification_method` or `verified_at` fields. `--check` fails only when the repository identity or canonical URL has drifted; commit-date drift is reported without failing.

Every entry carries its own verification source and date:

- `verification_method` names how the entry was verified (`github-api` for repository identity, redirects and commit dates; `official-docs` for hosted or documentation-only sources; `unverified` when no source in the repository backs the entry). Any other value is rejected.
- `verified_at` is the ISO date of that verification, or `null` when `verification_method` is `unverified`. Do not invent a date: an entry that cannot be backed with a source stays `unverified`/`null`.

`official-docs` entries are documentation-only and carry `repository: null`, so the GitHub refresh leaves them alone. Sourcegraph is recorded that way: the 2026-09-24 parity report cites its sourcegraph.com documentation and changelog, not a repository the registry could check.

`--check` and `--write` both reject an entry without a `verification_method`, a dated method without a valid ISO `verified_at`, or an `unverified` entry that carries a date. A refresh never rewrites the pair; after reviewing the `--write` output, update `verification_method`/`verified_at` by hand. The registry-level `as_of` records when the file was last assembled; the per-entry pair is the durable verification record.

The GitHub Actions workflow is manual-only (`workflow_dispatch`); it does not run on a schedule.
