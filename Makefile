# xMustard is Go (api-go) + a Rust core (rust-core).
#
# PREFIX controls the install location (default /usr/local). `make install`
# installs the Rust core and the three Go binaries. The Go API resolves the core
# through XMUSTARD_CORE_BIN or PATH (no wrapper is installed).

PREFIX ?= /usr/local
BINDIR := $(PREFIX)/bin

# The Cursor hook client starts once per Cursor event, and D-08 holds its peak RSS to
# 2 MiB. On Linux it links glibc statically (about 1.5 MiB instead of 2.4 on the box), so
# no loader runs and no shared library is mapped. cargo rustc gives the flag to that one
# binary, so the core and the relay build as before; macOS keeps the default.
CURSOR_RUSTC_FLAGS := $(if $(filter Linux,$(shell uname -s)),-C target-feature=+crt-static)

.PHONY: build install relay backend backend-platform go-api go-api-build rust-core-check \
	rust-core-scan migration-check dev scan check check-backend check-rss-lines
.PHONY: bench-test bench-reconcile bench-gate bench-parity bench-retrieval bench-editloc bench-impact bench-retrieval-nl
.PHONY: release release-sums

build:
	cd rust-core && cargo build --release --bin xmustard-core --bin xmustard-relay
	cd rust-core && cargo rustc --release --bin xmustard-cursor -- $(CURSOR_RUSTC_FLAGS)
	cd api-go && go build -o bin/xmustard-api ./cmd/xmustard-api
	cd api-go && go build -o bin/xmustard-mcp ./cmd/xmustard-mcp
	cd api-go && go build -o bin/xmustard-ops ./cmd/xmustard-ops
	cd api-go && go build -o bin/xmustard-hook ./cmd/xmustard-hook

install: build
	install -d "$(BINDIR)"
	install -m 0755 rust-core/target/release/xmustard-core "$(BINDIR)/xmustard-core"
	install -m 0755 rust-core/target/release/xmustard-relay "$(BINDIR)/xmustard-relay"
	install -m 0755 rust-core/target/release/xmustard-cursor "$(BINDIR)/xmustard-cursor"
	install -m 0755 api-go/bin/xmustard-api "$(BINDIR)/xmustard-api"
	install -m 0755 api-go/bin/xmustard-mcp "$(BINDIR)/xmustard-mcp"
	install -m 0755 api-go/bin/xmustard-ops "$(BINDIR)/xmustard-ops"
	install -m 0755 api-go/bin/xmustard-hook "$(BINDIR)/xmustard-hook"

# The native stdio relay for MCP clients that can only launch a command: it speaks to
# the API's Streamable HTTP endpoint (/mcp), std-only Rust, about 2 MiB RSS.
relay:
	cd rust-core && cargo build --release --bin xmustard-relay

# Release archive for this host: `make release VERSION=v0.2.0`. It builds the Rust core,
# relay and Cursor hook client with cargo --locked (the client static on Linux, see
# CURSOR_RUSTC_FLAGS) and the Go binaries with -trimpath and CGO off (static, so the
# platform profile's PTY terminals, which need cgo, are unavailable in them), checks that
# the built binaries start, and writes $(DIST)/xmustard-<version>-<os>-<arch>.tar.gz
# (the seven binaries and LICENSE) with its .sha256, then SHA256SUMS (release-sums). The
# tag workflow (.github/workflows/release.yml) runs it once per platform. RUSTFLAGS and
# CFLAGS (for the C in tree-sitter and SQLite) are replaced so the binaries hold no
# build-machine paths (the checkout becomes ., CARGO_HOME /cargo), and every archive entry
# gets the commit's time, a fixed mode and owner 0, so a rebuild of a commit with the same
# toolchains gives the same archive bytes.
DIST ?= dist
VERSION := $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
SOURCE_DATE := $(shell TZ=UTC0 git log -1 --format=%cd --date=format-local:%Y%m%d%H%M.%S 2>/dev/null)
RELEASE_NAME := xmustard-$(VERSION)-$(shell uname -s | tr '[:upper:]' '[:lower:]')-$(shell uname -m)
RELEASE_DIR := $(abspath $(DIST))/$(RELEASE_NAME)
RUST_BINS := xmustard-core xmustard-relay xmustard-cursor
GO_BINS := xmustard-api xmustard-mcp xmustard-ops xmustard-hook
RELEASE_FILES := $(sort LICENSE $(RUST_BINS) $(GO_BINS))

release:
	rm -rf "$(RELEASE_DIR)" "$(RELEASE_DIR).tar" "$(RELEASE_DIR).tar.gz" "$(RELEASE_DIR).tar.gz.sha256"
	mkdir -p "$(RELEASE_DIR)"
	cd rust-core && cargo_home=$${CARGO_HOME:-$$HOME/.cargo} && \
		export RUSTFLAGS="--remap-path-prefix=$(CURDIR)=. --remap-path-prefix=$$cargo_home=/cargo" \
		CFLAGS="-ffile-prefix-map=$(CURDIR)=. -ffile-prefix-map=$$cargo_home=/cargo" && \
		cargo build --release --locked --bin xmustard-core --bin xmustard-relay && \
		cargo rustc --release --locked --bin xmustard-cursor -- $(CURSOR_RUSTC_FLAGS)
	cp $(RUST_BINS:%=rust-core/target/release/%) LICENSE "$(RELEASE_DIR)/"
	cd api-go && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o "$(RELEASE_DIR)/" $(GO_BINS:%=./cmd/%)
	"$(RELEASE_DIR)/xmustard-core" 2>&1 | grep -q usage
	"$(RELEASE_DIR)/xmustard-cursor" --help 2>&1 | grep -q usage
	$(if $(CURSOR_RUSTC_FLAGS),h=$$(readelf -l "$(RELEASE_DIR)/xmustard-cursor") && ! echo "$$h" | grep -q interpreter)
	printf '%s\n' '{"jsonrpc":"2.0","id":1,"method":"tools/list"}' | "$(RELEASE_DIR)/xmustard-mcp" | grep -q '"remember"'
	cd "$(RELEASE_DIR)" && chmod 0755 . $(RUST_BINS) $(GO_BINS) && chmod 0644 LICENSE && \
		TZ=UTC0 touch -t $(or $(SOURCE_DATE),197001010000.00) . $(RELEASE_FILES)
	cd "$(DIST)" && COPYFILE_DISABLE=1 tar --no-recursion --no-xattrs --owner=0 --group=0 --numeric-owner \
		-cf "$(RELEASE_NAME).tar" "$(RELEASE_NAME)" $(RELEASE_FILES:%=$(RELEASE_NAME)/%)
	cd "$(DIST)" && gzip -n -9 "$(RELEASE_NAME).tar"
	cd "$(DIST)" && shasum -a 256 "$(RELEASE_NAME).tar.gz" > "$(RELEASE_NAME).tar.gz.sha256"
	$(MAKE) --no-print-directory release-sums VERSION="$(VERSION)" DIST="$(DIST)"

# $(DIST)/SHA256SUMS for every platform archive of $(VERSION) in $(DIST), each checked
# against its .sha256 first. The tag workflow runs it once both platforms' archives are in.
release-sums:
	cd "$(DIST)" && shasum -a 256 -c xmustard-$(VERSION)-*.tar.gz.sha256 && \
		cat xmustard-$(VERSION)-*.tar.gz.sha256 | LC_ALL=C sort -k 2 > SHA256SUMS
	cat "$(DIST)/SHA256SUMS"

# The API defaults to the core profile (the nine tools, memory, evidence, auth).
# backend-platform starts it with XMUSTARD_PROFILE=platform, which adds the platform
# routes (the HTTP client contract alongside MCP).
backend:
	cd api-go && XMUSTARD_API_PORT=8042 go run ./cmd/xmustard-api

backend-platform:
	cd api-go && XMUSTARD_PROFILE=platform XMUSTARD_API_PORT=8042 go run ./cmd/xmustard-api

go-api: backend

go-api-build:
	cd api-go && go build ./cmd/xmustard-api

rust-core-check:
	cd rust-core && cargo check

rust-core-scan:
	cd rust-core && cargo run --quiet --bin xmustard-core -- scan-signals $(ROOT)

migration-check:
	cd api-go && go build ./cmd/xmustard-api
	cd rust-core && cargo check

# Local development: the API alone, in the platform profile.
dev: backend-platform

scan:
	@test -n "$(ROOT)" || (echo "usage: make scan ROOT=/absolute/path/to/repo" >&2; exit 2)
	@scan_root=$$(cd "$(ROOT)" && pwd) && \
		cd api-go && go run ./cmd/xmustard-ops workspace load --root-path "$$scan_root"

check: check-backend

check-backend:
	python3 scripts/test_check_peer_registry.py
	python3 scripts/check-status-merges.py
	@out=$$(gofmt -l api-go) || { echo "check-backend: gofmt failed"; exit 1; }; \
	if [ -n "$$out" ]; then \
		echo "check-backend: gofmt drift in:"; echo "$$out"; exit 1; \
	fi
	cd api-go && go test ./...
	cd api-go && go build ./...
# The darwin lease probe (fence_darwin.go) compiles and vets here on every platform;
# only a test run on macOS executes it.
	cd api-go && GOOS=darwin go vet ./internal/govstore/
	cd api-go && go vet -tags review ./cmd/xmustard-ops/ ./internal/workspaceops/ && \
		go test -tags review -run 'Review|Merge' ./cmd/xmustard-ops/ ./internal/workspaceops/
	cd rust-core && cargo test
	$(MAKE) check-rss-lines
	cd rust-core && cargo clippy
	cd rust-core && cargo fmt --check

# The heavy slot's 25 MiB and the index service's 15 MiB RSS lines are the release
# binary's (tests/memprobe): the debug `cargo test` above holds these guards to their
# dirty-memory bounds and a looser RSS bound, this release run to the lines themselves.
# The SCIP wire decoder (I-SCIPWIRE) streams a 50 MB synthetic .scip under the heavy line;
# it writes and scans 50 MB, so it also runs as its own invocation, apart from the
# load-sensitive resident gate. The flows build's line is its heavy-slot declaration
# (C-FLOWS, heavyFlowsBytes); its guards run as their own invocation, one at a time, so
# a 100k-symbol build never runs beside the load-sensitive resident gate or another build.
# The reference-dense guard (G-SEGPARSE) runs eleven builds over twenty 512 KiB files, so
# it too runs as its own invocation, apart from the resident gate.
check-rss-lines:
	cd rust-core && cargo test --release --test index_build --test index_query -- \
		build_of_5000_files_has_no_file_cap_and_peaks_under_25_mib \
		build_of_5000_files_and_twenty_dense_512k_files_peaks_under_25_mib \
		deep_nesting_is_bounded_and_reported \
		tracked_sets_far_past_the_envelope_keep_the_worker_bounded \
		max_size_ignore_files_keep_the_worker_bounded \
		resident_rss_on_a_100k_symbol_resolved_graph_stays_within_the_line
	cd rust-core && cargo test --release --test index_build -- --test-threads=1 \
		reference_dense_files_hold_the_heavy_line_by_default
	cd rust-core && cargo test --release --test scip_wire -- \
		a_50_mb_scip_file_streams_under_the_25_mib_line
	cd rust-core && cargo test --release --test index_query -- --test-threads=1 \
		flows_build_on_a_

# Budget gate v2 and the retrieval gate (scripts/bench). BENCH_OUT holds report.json and
# report.md per gate. WORKSTREAM + BASELINE add the ledger delta check (see budget_ledger.json).
BENCH_OUT ?= bench-out
BENCH_ARGS ?=

bench-test:
	python3 -m unittest discover -v -s scripts/bench -p 'test_*.py'

# The ledger's reconciliation: exit 1 while a process is projected over its §7.2 design
# line. Kept out of bench-test (which is fast and offline) because it reads the static
# reference measurement and the ledger's open `reconciliation` decision; CI runs it on
# every pull request and reports the number without blocking until that decision lands.
bench-reconcile:
	scripts/bench/rss_v2.sh ledger

bench-gate:
	scripts/bench/rss_v2.sh run --suite ci --out $(BENCH_OUT)/gate $(BENCH_ARGS) \
		$(if $(WORKSTREAM),--workstream $(WORKSTREAM) --baseline $(BASELINE))

bench-parity:
	scripts/bench/rss_v2.sh run --suite parity --out $(BENCH_OUT)/parity $(BENCH_ARGS)

bench-retrieval:
	mkdir -p $(BENCH_OUT)
	scripts/bench/retrieval-gate.sh --report $(BENCH_OUT)/retrieval-gate.json

# Natural-language and commit-derived localization (EVAL-NL): file recall, symbol hit,
# MRR, nDCG and context cost per subset, with per-lane ablation and the cases.json
# regeneration check. Report-only until three stable runs set its floors; internal only.
# XMUSTARD_NL_REPO names a clone holding the pinned commit when this checkout is shallow.
bench-retrieval-nl:
	mkdir -p $(BENCH_OUT)
	python3 scripts/bench/retrieval_nl.py --report $(BENCH_OUT)/retrieval-nl.json

# Edit-location coverage/precision over the checked-in gold (WS-N18); internal only.
bench-editloc:
	mkdir -p $(BENCH_OUT)
	python3 scripts/bench/editloc_gold.py --report $(BENCH_OUT)/editloc-gold.json

# Co-change harness (EVAL-COCHANGE): impact ranking and the companions holdout, graded by
# what Git history changed together and ratcheted against scripts/bench/cochange_baseline.json.
# Networked (it fetches the parity fixtures' history) and minutes long: a local or nightly
# gate, not a per-pull-request one. COCHANGE_ARGS passes flags, for example
# COCHANGE_ARGS="--targets xmustard" (local history only) or "--update-baseline".
COCHANGE_ARGS ?=
bench-impact:
	mkdir -p $(BENCH_OUT)
	python3 scripts/bench/cochange.py --report $(BENCH_OUT)/cochange.json $(COCHANGE_ARGS)
