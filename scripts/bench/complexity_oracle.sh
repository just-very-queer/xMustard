#!/usr/bin/env bash
# Dev-only oracle for H-COMPLEX: records what established tools say about the oracle
# fixtures, as the goldens rust-core/tests/complexity.rs compares against.
#
#   Go:         gocyclo (cyclomatic) and gocognit (cognitive) on oracle.go
#   TypeScript: fallow health (both) on oracle.ts
#
# Needs Go, Node (npx) and the network once (the tools are fetched at pinned versions
# into a temporary directory; nothing is installed globally). Writes go.tsv and ts.tsv
# next to the fixtures: name<TAB>cyclomatic<TAB>cognitive per function. Rerun after
# changing a fixture and review the diff; the test, not this script, runs in CI.
set -euo pipefail

GOCYCLO=github.com/fzipp/gocyclo/cmd/gocyclo@v0.6.0
GOCOGNIT=github.com/uudashr/gocognit/cmd/gocognit@v1.2.0
FALLOW=fallow@3.31.0

here=$(cd "$(dirname "$0")/../.." && pwd)
dir="$here/rust-core/tests/fixtures/complexity/oracle"
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

for tool in "$GOCYCLO" "$GOCOGNIT"; do GOBIN="$tmp/bin" GOFLAGS=-mod=mod go install "$tool"; done
cp "$dir/oracle.go" "$tmp/oracle.go"
"$tmp/bin/gocyclo" "$tmp/oracle.go" | awk '{print $3 "\t" $1}' | sort > "$tmp/cyclo"
# gocognit omits functions scoring 0
"$tmp/bin/gocognit" "$tmp/oracle.go" | awk '{print $3 "\t" $1}' | sort > "$tmp/cog"
{
  echo "# gocyclo ${GOCYCLO#*@} and gocognit ${GOCOGNIT#*@} on oracle.go: name, cyclomatic, cognitive"
  join -t $'\t' -a 1 -e 0 -o 1.1,1.2,2.2 "$tmp/cyclo" "$tmp/cog"
} > "$dir/go.tsv"

mkdir -p "$tmp/ts/src"
cp "$dir/oracle.ts" "$tmp/ts/src/oracle.ts"
echo '{"name":"oracle","version":"1.0.0","main":"src/oracle.ts"}' > "$tmp/ts/package.json"
(cd "$tmp/ts" && npx -y "$FALLOW" health --complexity --max-cyclomatic 0 --max-cognitive 0 \
  --format json 2>/dev/null) > "$tmp/fallow.json" || true
{
  echo "# fallow ${FALLOW#*@} health on oracle.ts: name, cyclomatic, cognitive"
  python3 - "$tmp/fallow.json" <<'PY'
import json, sys
rows = []
def walk(o):
    if isinstance(o, dict):
        if "cyclomatic" in o and "name" in o and "cognitive" in o:
            rows.append((o["name"], o["cyclomatic"], o["cognitive"]))
            return
        for v in o.values():
            walk(v)
    elif isinstance(o, list):
        for v in o:
            walk(v)
walk(json.load(open(sys.argv[1])))
for name, cyclo, cog in sorted(set(rows)):
    print(f"{name}\t{cyclo}\t{cog}")
PY
} > "$dir/ts.tsv"
wc -l "$dir/go.tsv" "$dir/ts.tsv"
