GOTESTSUM_VERSION ?= v1.13.0
GOLANGCI_LINT_VERSION ?= v2.11.4
GOLANGCI_LINT_CMD := go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_LINT_VERSION)
BENCHTIME ?= 1s
BENCH_TIMEOUT ?= 30m
COUNT ?= 1
XTC_OLD_GO ?= go1.26.9
XTC_NEW_GO ?= go1.27.3
XTC_OLD_UNICODE ?= 15.0.0
XTC_NEW_UNICODE ?= 17.0.0

.PHONY: build
build:
	go build ./...

# Intentionally stricter than Go: native importers keep the build tag on line 1 for easy auditing.
.PHONY: simd-isolation-check
simd-isolation-check:
	@set -eu; \
	importers=0; \
	for file in $$(git ls-files '*.go' ':(exclude).planning/**'); do \
		if grep -Fq '"github.com/amikos-tech/pure-simdjson"' "$$file"; then \
			importers=$$((importers + 1)); \
			if [ "$$(sed -n '1p' "$$file")" != '//go:build simdjson' ]; then \
				printf 'pure-simdjson importer lacks exact first-line build tag: %s\n' "$$file" >&2; \
				exit 1; \
			fi; \
		fi; \
	done; \
	if [ "$$importers" -eq 0 ]; then \
		printf '%s\n' 'no tagged pure-simdjson product importer found' >&2; \
		exit 1; \
	fi
	@set -eu; \
	deps="$$(go list -deps -test ./...)"; \
	if printf '%s\n' "$$deps" | grep -Fxq 'github.com/amikos-tech/pure-simdjson'; then \
		printf '%s\n' 'default Go dependency graph includes github.com/amikos-tech/pure-simdjson' >&2; \
		exit 1; \
	fi
	go build ./...
	go vet ./...

# Real artifact exchange between two Go toolchains with different Unicode tables (#102).
# Each toolchain builds and encodes the fixture indexes (drift.gin, aggregated.gin,
# regex.gin). drift.gin and aggregated.gin of the two toolchains must be
# byte-identical. Each toolchain then decodes and queries the artifacts of both
# toolchains (four cells). Each query cell must write its done marker, so a run
# that matched no test fails.
# Not part of test or lint: it downloads two toolchains.
XTC_ARTIFACTS := drift.gin aggregated.gin
# Not compared with cmp (#115): each builder freezes regex companions with its own
# Unicode tables, so different builders legitimately write different frozen text.
# The query half checks regex.gin against the baseline of its builder (regex.unicode).
XTC_UNCOMPARED_ARTIFACTS := regex.gin regex.unicode

.PHONY: cross-toolchain-check
cross-toolchain-check:
	@set -eu; \
	dir="$$(mktemp -d)"; \
	trap 'rm -r "$$dir"' EXIT; \
	for builder in $(XTC_OLD_GO):$(XTC_OLD_UNICODE) $(XTC_NEW_GO):$(XTC_NEW_UNICODE); do \
		out="$$dir/$${builder%%:*}"; \
		mkdir "$$out"; \
		GOTOOLCHAIN="$${builder%%:*}" AMI_GIN_XTC_WANT_UNICODE="$${builder#*:}" AMI_GIN_XTC_OUT="$$out" \
			go test -tags crosstoolchain -count=1 -run '^TestCrossToolchainBuild$$' .; \
	done; \
	for artifact in $(XTC_ARTIFACTS); do \
		old_art="$$dir/$(XTC_OLD_GO)/$$artifact"; \
		new_art="$$dir/$(XTC_NEW_GO)/$$artifact"; \
		test -s "$$old_art"; \
		test -s "$$new_art"; \
		if ! cmp "$$old_art" "$$new_art"; then \
			printf 'artifacts differ: %s and %s encode %s to different bytes\n' '$(XTC_OLD_GO)' '$(XTC_NEW_GO)' "$$artifact" >&2; \
			exit 1; \
		fi; \
		printf '%s byte-identical (%s bytes)\n' "$$artifact" "$$(wc -c < "$$old_art" | tr -d ' ')"; \
	done; \
	for artifact in $(XTC_UNCOMPARED_ARTIFACTS); do \
		test -s "$$dir/$(XTC_OLD_GO)/$$artifact"; \
		test -s "$$dir/$(XTC_NEW_GO)/$$artifact"; \
	done; \
	for reader in $(XTC_OLD_GO):$(XTC_OLD_UNICODE) $(XTC_NEW_GO):$(XTC_NEW_UNICODE); do \
		for builder in $(XTC_OLD_GO) $(XTC_NEW_GO); do \
			done_file="$$dir/done-$$builder-$${reader%%:*}"; \
			GOTOOLCHAIN="$${reader%%:*}" AMI_GIN_XTC_WANT_UNICODE="$${reader#*:}" AMI_GIN_XTC_IN="$$dir/$$builder" AMI_GIN_XTC_DONE="$$done_file" \
				go test -tags crosstoolchain -count=1 -run '^TestCrossToolchainQuery$$' .; \
			if ! test -s "$$done_file"; then \
				printf '%s -> %s: TestCrossToolchainQuery did not run\n' "$$builder" "$${reader%%:*}" >&2; \
				exit 1; \
			fi; \
			printf '%s -> %s: ok\n' "$$builder" "$${reader%%:*}"; \
		done; \
	done

# Unicode-sensitive unit tests on $(XTC_NEW_GO) (Unicode $(XTC_NEW_UNICODE)) (#102).
# Not part of test or lint: it downloads a toolchain.
.PHONY: cross-toolchain-unit
cross-toolchain-unit:
	GOTOOLCHAIN=$(XTC_NEW_GO) go version
	GOTOOLCHAIN=$(XTC_NEW_GO) go test -count=1 -run 'TestFrozenToLower|TestTransformerLower|TestNormalized|TestCompanionUnicodeGuard|TestRegexUnicode|FuzzRegexUnicode' .

# Legacy regex goldens from the pre-#115 builder (#115). Builds the indexes in a
# detached worktree of $(REGEX_PRE115_REF) on both toolchains and copies them into
# testdata/regex-unicode/. Not part of test: run it only to regenerate the goldens.
REGEX_PRE115_REF ?= 29a3e0c
REGEX_V160_REF ?= 2fbbd97
REGEX_LEGACY_GOLDENS := legacy-regex-$(XTC_OLD_GO).gin legacy-regex-$(XTC_NEW_GO).gin legacy-safe-$(XTC_OLD_GO).gin legacy-garay-$(XTC_NEW_GO).gin

.PHONY: regex-unicode-legacy-goldens
regex-unicode-legacy-goldens:
	@set -eu; \
	dir="$$(mktemp -d)"; \
	trap 'git worktree remove --force "$$dir/wt" || true; rm -r "$$dir"' EXIT; \
	git worktree add --detach "$$dir/wt" $(REGEX_PRE115_REF); \
	cp testdata/regex-unicode/gen/legacy_gen_test.go "$$dir/wt/regex_legacy_gen_test.go"; \
	mkdir "$$dir/out"; \
	for tc in $(XTC_OLD_GO) $(XTC_NEW_GO); do \
		(cd "$$dir/wt" && GOTOOLCHAIN=$$tc AMI_GIN_REGEX_GEN_OUT="$$dir/out" \
			go test -tags regex_legacy_gen -count=1 -run '^TestRegexLegacyGen$$' .); \
	done; \
	for golden in $(REGEX_LEGACY_GOLDENS); do \
		test -s "$$dir/out/$$golden"; \
		cp "$$dir/out/$$golden" testdata/regex-unicode/; \
		printf 'wrote testdata/regex-unicode/%s\n' "$$golden"; \
	done

# Old readers decode indexes from the current builder (#115). Builds regex.gin with
# the current code on both toolchains, then runs the pre-#115 reader
# ($(REGEX_PRE115_REF), As and Normalized) on both toolchains and the v1.6.0 reader
# ($(REGEX_V160_REF), As only) on $(XTC_OLD_GO) against each builder's regex.gin and
# the frozen Garay golden. Each cell must write its done marker. A last negative
# control cell runs the pre-#115 reader on $(XTC_OLD_GO) against the pre-#115
# go1.27.3 legacy golden and must see the known wrong sets.
# Not part of test or lint: it downloads two toolchains and checks out old commits.
.PHONY: old-reader-check
old-reader-check:
	@set -eu; \
	dir="$$(mktemp -d)"; \
	trap 'git worktree remove --force "$$dir/wt-pre115" 2>/dev/null || true; git worktree remove --force "$$dir/wt-v160" 2>/dev/null || true; rm -r "$$dir"' EXIT; \
	for builder in $(XTC_OLD_GO):$(XTC_OLD_UNICODE) $(XTC_NEW_GO):$(XTC_NEW_UNICODE); do \
		out="$$dir/build-$${builder%%:*}"; \
		mkdir "$$out"; \
		GOTOOLCHAIN="$${builder%%:*}" AMI_GIN_XTC_WANT_UNICODE="$${builder#*:}" AMI_GIN_XTC_OUT="$$out" \
			go test -tags crosstoolchain -count=1 -run '^TestCrossToolchainBuild$$' .; \
		test -s "$$out/regex.gin"; \
		test -s "$$out/regex.unicode"; \
	done; \
	git worktree add --detach "$$dir/wt-pre115" $(REGEX_PRE115_REF); \
	cp testdata/regex-unicode/oldreader/pre115_reader_test.go "$$dir/wt-pre115/regex_oldreader_pre115_test.go"; \
	git worktree add --detach "$$dir/wt-v160" $(REGEX_V160_REF); \
	cp testdata/regex-unicode/oldreader/v160_reader_test.go "$$dir/wt-v160/regex_oldreader_v160_test.go"; \
	for cell in pre115:regex_oldreader:$(XTC_OLD_GO) pre115:regex_oldreader:$(XTC_NEW_GO) v160:regex_oldreader_v160:$(XTC_OLD_GO); do \
		ref="$${cell%%:*}"; rest="$${cell#*:}"; tag="$${rest%%:*}"; reader="$${rest#*:}"; \
		for builder in $(XTC_OLD_GO) $(XTC_NEW_GO); do \
			in="$$dir/in-$$ref-$$reader-$$builder"; \
			mkdir "$$in"; \
			cp "$$dir/build-$$builder/regex.gin" "$$dir/build-$$builder/regex.unicode" testdata/regex-unicode/frozen-garay-go1.27.3.gin "$$in/"; \
			done_file="$$dir/done-$$ref-$$reader-$$builder"; \
			(cd "$$dir/wt-$$ref" && GOTOOLCHAIN="$$reader" AMI_GIN_REGEX_OLDREADER_IN="$$in" AMI_GIN_REGEX_OLDREADER_DONE="$$done_file" \
				go test -tags "$$tag" -count=1 -run '^TestRegexOldReader' .); \
			if ! test -s "$$done_file"; then \
				printf '%s reader on %s, builder %s: TestRegexOldReader did not run\n' "$$ref" "$$reader" "$$builder" >&2; \
				exit 1; \
			fi; \
			printf '%s reader on %s, builder %s: ok\n' "$$ref" "$$reader" "$$builder"; \
		done; \
	done; \
	negctl_done="$$dir/done-negctl"; \
	(cd "$$dir/wt-pre115" && GOTOOLCHAIN=$(XTC_OLD_GO) AMI_GIN_REGEX_NEGCTL_IN="$(CURDIR)/testdata/regex-unicode/legacy-regex-go1.27.3.gin" AMI_GIN_REGEX_NEGCTL_DONE="$$negctl_done" \
		go test -tags regex_oldreader -count=1 -run '^TestRegexNegativeControlPre115$$' .); \
	if ! test -s "$$negctl_done"; then \
		printf 'negative control (pre115 reader on %s, pre-#115 builder go1.27.3): TestRegexNegativeControlPre115 did not run\n' "$(XTC_OLD_GO)" >&2; \
		exit 1; \
	fi; \
	printf 'negative control (pre115 reader on %s, pre-#115 builder go1.27.3): drift detected as expected\n' "$(XTC_OLD_GO)"

.PHONY: gotestsum-bin
gotestsum-bin:
	go install gotest.tools/gotestsum@$(GOTESTSUM_VERSION)

.PHONY: test
test: simd-isolation-check gotestsum-bin
	gotestsum \
		--format short-verbose \
		--packages="./... ./testdata/phase20" \
		--junitfile unit.xml \
		-- \
		-v \
		-coverprofile=coverage.out \
		-timeout=30m

.PHONY: integration-test
integration-test: test

.PHONY: bench
bench:
	go test -run '^$$' -bench . -benchmem -benchtime=$(BENCHTIME) -timeout=$(BENCH_TIMEOUT) -count=$(COUNT) ./...

.PHONY: bench-phase20
bench-phase20:
	go test -run '^$$' -bench '^BenchmarkPhase20RealisticJSON$$' -benchmem -benchtime=$(BENCHTIME) -timeout=$(BENCH_TIMEOUT) -count=$(COUNT)

.PHONY: bench-encoder-profile
bench-encoder-profile:
	@for procs in 1 4 16; do \
		echo "== GOMAXPROCS=$$procs"; \
		GOMAXPROCS=$$procs go test -run '^$$' -bench '^BenchmarkEncoderProfile$$' -benchmem -benchtime=$(BENCHTIME) -timeout=$(BENCH_TIMEOUT) -count=$(COUNT) . || exit 1; \
	done

.PHONY: bench-simd
bench-simd:
	go test -tags simdjson -run '^$$' -bench '^BenchmarkSIMDTypedSinkIngest$$' -benchmem -benchtime=$(BENCHTIME) -timeout=$(BENCH_TIMEOUT) -count=$(COUNT) .

.PHONY: check-validator-markers
check-validator-markers:
	@awk '\
	BEGIN { \
		expected["mergeStagedPaths"] = 1; expected["mergeNumericObservation"] = 1; expected["promoteNumericPathToFloat"] = 1; \
	} \
	function trim(s) { sub(/^[[:space:]]+/, "", s); sub(/[[:space:]]+$$/, "", s); return s } \
	function skip_spaces(s, i,    n) { n = length(s); while (i <= n && substr(s, i, 1) ~ /[[:space:]]/) i++; return i } \
	function skip_parens(s, i,    n, depth, c) { n = length(s); depth = 0; for (; i <= n; i++) { c = substr(s, i, 1); if (c == "(") depth++; else if (c == ")") { depth--; if (depth == 0) return i + 1 } } return n + 1 } \
	function function_name(line,    rest, parts) { rest = line; sub(/^[[:space:]]*func[[:space:]]+/, "", rest); rest = trim(rest); if (substr(rest, 1, 1) == "(") { rest = substr(rest, skip_parens(rest, 1)); rest = trim(rest) } split(rest, parts, /[[:space:](]/); return parts[1] } \
	function return_type(sig,    s, i, n, brace) { s = sig; gsub(/[[:space:]]+/, " ", s); brace = index(s, "{"); if (brace > 0) s = substr(s, 1, brace - 1); sub(/^[[:space:]]*func[[:space:]]+/, "", s); i = skip_spaces(s, 1); if (substr(s, i, 1) == "(") { i = skip_parens(s, i); i = skip_spaces(s, i) } n = length(s); while (i <= n && substr(s, i, 1) != "(") i++; if (i > n) return ""; i = skip_parens(s, i); return trim(substr(s, i)) } \
	function returns_error(sig,    ret) { ret = tolower(return_type(sig)); return ret ~ /(^|[^[:alnum:]_])error([^[:alnum:]_]|$$)/ } \
	function fail_direct(file, line, text) { print "MUST_BE_CHECKED_BY_VALIDATOR marker must directly precede function declaration: " file ":" line ": " text; bad = 1 } \
	function check_signature(sig, file, line) { if (returns_error(sig)) { print "MUST_BE_CHECKED_BY_VALIDATOR function returns error: " file ":" line ": " sig; bad = 1 } } \
	function record_name(name, file, line) { marked_count++; seen[name]++; if (!(name in expected)) { print "unexpected MUST_BE_CHECKED_BY_VALIDATOR marker for " name ": " file ":" line; bad = 1 } if (seen[name] > 1) { print "duplicate MUST_BE_CHECKED_BY_VALIDATOR marker for " name ": " file ":" line; bad = 1 } } \
	FNR == 1 && NR > 1 && marker { fail_direct(marker_file, marker_line, "<end of file>"); marker = 0 } \
	collecting { signature = signature " " $$0; if (index($$0, "{") > 0) { check_signature(signature, signature_file, signature_line); collecting = 0 } next } \
	marker { if ($$0 !~ /^[[:space:]]*func[[:space:]]/) { fail_direct(marker_file, marker_line, $$0); marker = 0; next } signature = $$0; signature_file = FILENAME; signature_line = FNR; signature_name = function_name($$0); record_name(signature_name, FILENAME, FNR); marker = 0; if (index($$0, "{") > 0) check_signature(signature, FILENAME, FNR); else collecting = 1; next } \
	$$0 ~ /^[[:space:]]*\/\/[[:space:]]*MUST_BE_CHECKED_BY_VALIDATOR[[:space:]]*$$/ { marker = 1; marker_file = FILENAME; marker_line = FNR; next } \
	END { \
		if (marker) fail_direct(marker_file, marker_line, "<end of file>"); \
		if (collecting) check_signature(signature, signature_file, signature_line); \
		if (!seen["mergeStagedPaths"]) { print "missing MUST_BE_CHECKED_BY_VALIDATOR marker for mergeStagedPaths"; bad = 1 } \
		if (!seen["mergeNumericObservation"]) { print "missing MUST_BE_CHECKED_BY_VALIDATOR marker for mergeNumericObservation"; bad = 1 } \
		if (!seen["promoteNumericPathToFloat"]) { print "missing MUST_BE_CHECKED_BY_VALIDATOR marker for promoteNumericPathToFloat"; bad = 1 } \
		if (marked_count != 3) { print "expected exactly 3 MUST_BE_CHECKED_BY_VALIDATOR markers, found " marked_count; bad = 1 } \
		exit bad \
	}' *.go

# The version scan treats pure-simdjson as the only versioned attribution allowed in NOTICE.md.
# Adding a second vendored dependency with its own version requires widening the scan.
.PHONY: check-notice-version
check-notice-version:
	@set -eu; \
	export LC_ALL=C; \
	fail_notice() { \
		printf 'NOTICE.md alignment failed: %s; expected effective module version %s\n' "$$1" "$$expected_version" >&2; \
		printf '%s\n' 'NOTICE.md pure-simdjson and version lines (line number followed by byte-escaped content):' >&2; \
		if [ -r NOTICE.md ]; then \
			sed -n -E "/pure-simdjson|$$version_pattern/{=;l;}" NOTICE.md >&2 || printf '%s\n' 'NOTICE.md context could not be read' >&2; \
		else \
			printf '%s\n' 'NOTICE.md is missing or unreadable; byte-escaped context is unavailable' >&2; \
		fi; \
		exit 1; \
	}; \
	if ! module_selection="$$(go list -m -f '{{if .Replace}}replacement{{else}}requirement{{end}}:{{with .Replace}}{{.Version}}{{else}}{{.Version}}{{end}}' github.com/amikos-tech/pure-simdjson)"; then \
		printf '%s\n' 'NOTICE.md alignment cannot resolve the effective pure-simdjson module version' >&2; \
		exit 1; \
	fi; \
	version_source="$${module_selection%%:*}"; \
	expected_version="$${module_selection#*:}"; \
	version_pattern='v[0-9]+[.][0-9]+[.][0-9]+(-[0-9A-Za-z]+([.-][0-9A-Za-z]+)*)?([+][0-9A-Za-z]+([.-][0-9A-Za-z]+)*)?'; \
	if ! printf '%s\n' "$$expected_version" | grep -Exq "$$version_pattern"; then \
		if [ "$$version_source" = 'replacement' ]; then \
			printf 'NOTICE.md alignment cannot validate effective replacement version %s: not a complete Go semantic-version token\n' "$$expected_version" >&2; \
		else \
			printf 'NOTICE.md alignment cannot validate expected module version %s: not a complete Go semantic-version token\n' "$$expected_version" >&2; \
		fi; \
		exit 1; \
	fi; \
	dependency_line="$$(printf '[`github.com/amikos-tech/pure-simdjson` %s](https://github.com/amikos-tech/pure-simdjson/tree/%s).' "$$expected_version" "$$expected_version")"; \
	heading_line="## pure-simdjson $$expected_version"; \
	license_line="$$(printf '[`LICENSE`](https://github.com/amikos-tech/pure-simdjson/blob/%s/LICENSE)' "$$expected_version")"; \
	notice_line="$$(printf '[`NOTICE`](https://github.com/amikos-tech/pure-simdjson/blob/%s/NOTICE)' "$$expected_version")"; \
	for required_line in "$$dependency_line" "$$heading_line" "$$license_line" "$$notice_line"; do \
		if required_count="$$(grep -Fxc "$$required_line" NOTICE.md)"; then \
			:; \
		else \
			grep_status=$$?; \
			if [ "$$grep_status" -eq 1 ]; then \
				required_count=0; \
			else \
				fail_notice 'could not read canonical pure-simdjson NOTICE pins'; \
			fi; \
		fi; \
		if [ "$$required_count" -ne 1 ]; then \
			fail_notice "pure-simdjson pin shape mismatch; expected exactly one required line: $$required_line"; \
		fi; \
	done; \
	if ! offending_versions="$$(awk -v version_pattern="$$version_pattern" -v expected_version="$$expected_version" '{ remainder = $$0; while (match(remainder, version_pattern)) { version = substr(remainder, RSTART, RLENGTH); if (version != expected_version) print NR ":" version; remainder = substr(remainder, RSTART + RLENGTH) } }' NOTICE.md)"; then \
		fail_notice 'could not scan NOTICE.md semantic-version tokens'; \
	fi; \
	if [ -n "$$offending_versions" ]; then \
		fail_notice "NOTICE.md version drift; offending line:version tokens: $$offending_versions"; \
	fi

.PHONY: check-simd-docs
check-simd-docs:
	go mod download github.com/amikos-tech/pure-simdjson
	AMI_GIN_REQUIRE_SIMD_DOCS_UPSTREAM=1 go test -run '^TestSIMDDocumentationContract$$' .

.PHONY: lint
lint: check-validator-markers check-notice-version check-simd-docs
	$(GOLANGCI_LINT_CMD) run
	$(MAKE) lint-simd

# Findings differ per tag set (for example, unused flags code that only simdjson
# files use in the untagged run), so lint runs both.
.PHONY: lint-simd
lint-simd:
	$(GOLANGCI_LINT_CMD) run --build-tags simdjson

.PHONY: lint-fix
lint-fix:
	$(GOLANGCI_LINT_CMD) run --fix ./...

.PHONY: security-scan
security-scan:
	govulncheck ./...
	govulncheck -tags simdjson ./...

.PHONY: clean
clean:
	rm -f coverage.out unit.xml

.PHONY: help
help:
	@echo "Available targets:"
	@echo "  build     - Build all packages"
	@echo "  simd-isolation-check - Verify optional SIMD code stays out of default builds"
	@echo "  test      - Run tests with coverage"
	@echo "  integration-test - Run integration test suite"
	@echo "  bench     - Run all benchmarks in all packages (-benchmem; slow, takes minutes); override BENCHTIME/BENCH_TIMEOUT/COUNT, e.g. make bench BENCH_TIMEOUT=1h"
	@echo "  bench-phase20 - Run BenchmarkPhase20RealisticJSON only; set GIN_PHASE20_ENABLE_SIMDJSON_EXTERNAL=1 and GIN_PHASE20_SIMDJSON_DIR=<path> to include the external corpus tier"
	@echo "  bench-encoder-profile - Run BenchmarkEncoderProfile at GOMAXPROCS=1, 4 and 16 (default, bounded-memory and bounded-memory-uncached zstd encoder profiles; retained MB, allocs, time, compressed size)"
	@echo "  bench-simd - Run paired stdlib/SIMD typed-sink smoke fixtures by default; optionally set GIN_PHASE20_ENABLE_SIMDJSON_EXTERNAL=1 and GIN_PHASE20_SIMDJSON_DIR=<path> for the local external tier"
	@echo "  check-notice-version - Verify NOTICE pure-simdjson pins align with go.mod"
	@echo "  check-simd-docs - Verify SIMD deployment docs, release copy, and Example stay aligned"
	@echo "  cross-toolchain-check - Exchange encoded indexes between $(XTC_OLD_GO) and $(XTC_NEW_GO) and query them in all four build/query cells"
	@echo "  cross-toolchain-unit - Run the Unicode-sensitive unit tests on $(XTC_NEW_GO)"
	@echo "  regex-unicode-legacy-goldens - Regenerate the legacy regex goldens in testdata/regex-unicode with the pre-#115 builder ($(REGEX_PRE115_REF))"
	@echo "  old-reader-check - Decode indexes from the current builder with the pre-#115 ($(REGEX_PRE115_REF)) and v1.6.0 ($(REGEX_V160_REF)) readers"
	@echo "  lint      - Run validator marker checks and golangci-lint (untagged and --build-tags simdjson)"
	@echo "  lint-fix  - Run golangci-lint with auto-fix"
	@echo "  lint-simd - Run golangci-lint with --build-tags simdjson"
	@echo "  security-scan - Run govulncheck against default and simdjson-tagged call graphs"
	@echo "  clean     - Remove generated files"
	@echo "  help      - Show this help"
