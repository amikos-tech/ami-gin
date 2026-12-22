# Changelog

## Unreleased

- The trigram length checks now count characters, not bytes, in the builder
  and in regex queries (#111). `GINConfig.TrigramMinLength` above 3 no longer
  loses matches: `NewBuilder` clamps it to 3 because the builder only builds
  3-character grams, and the encoded config stores 3. Values of 3 or below
  are unchanged, and encoded bytes for the default config do not change. An
  index built earlier with a value above 3 can hide matches, so a new reader
  returns every row group for `Contains` and `Regex` on those indexes until
  they are rebuilt. EQ, range and null predicates keep pruning. `Encode`
  now returns an error for such an index if its config is nil or stores a
  `TrigramMinLength` at or below that trigram index's N, so the written file
  keeps the fallback.
  `RegexLiteralInfo.MinLength` stays in bytes, and the field comment now says
  so. The wire format stays v11.
- `TrigramIndex.Add` no longer skips values that `Search` can look up (#132).
  `Add` skipped values shorter than `TrigramIndex.MinLength`, but `Search`
  looks up N-character grams. With `MinLength` above N (a hand-set exported
  field), `Search` pruned row groups that held a match. `Add` now treats a
  `MinLength` above N as N. A `MinLength` at or below N behaves as before.
  `MinLength` has a doc comment now. `NewBuilder`, `gin-index build` and
  `BuildFromParquet` are unaffected, because they keep
  `TrigramIndex.MinLength` equal to N. Rebuild files that you encoded from a
  low-level `TrigramIndex` whose `MinLength` was raised above N. `MinLength`
  is not stored in the file, so a reader cannot find or fix such files, and
  a reader upgrade does not help. There is no in-place migration. The wire
  format stays v11.
- `TrigramIndex.Search` no longer pads the pattern (#125). `Search` padded
  the pattern as `Add` pads a value, so with `WithPadding` a substring of a
  stored value looked up padding grams that were never stored, and
  `Contains` and `Regex` dropped the row group that held the match (N=3,
  padding `$`, `Add("xabcx")`, `Search("abc")`). `Search` now looks up only
  the grams of the pattern itself. `NewBuilder`, `gin-index build` and
  `BuildFromParquet` are unaffected, because they never set padding; only a
  hand-built `TrigramIndex` has it. A reader with this fix returns correct
  results for existing padded indexes and files with no rebuild, with one
  exception: a padded file that also has the #132 defect (`MinLength` raised
  above N before that fix) still lacks grams and still needs the rebuild
  that the #132 entry describes. `Contains` and `Regex` on a padded index
  can return more row groups than before, never fewer matches: the old
  `Search` also required the padding grams at both ends of the pattern, and
  that extra pruning is gone; `Add` still stores the padding grams. `Encode`
  now returns an error for an N below 2 or above 255, and for a padding or a
  stored gram longer than 255 bytes. The file stores each in one byte, and
  `Decode` rejects an N of 0 or 1. Before, `Encode` returned no error: it
  wrote an N of 0 or 1 as it was, and it wrote any other such value wrapped
  to one byte. `Decode` rejects most such files, and it can read some as
  another N, another padding or with no grams. The wire format stays v11.
- A write to `TrigramIndex.N` or `TrigramIndex.NumRGs` after `Add` no longer
  makes queries lose matches (#140), with two limits: grams in `Trigrams`
  that were replaced with grams of another size, and a bare `Search`. Before,
  `Search`, `Contains` and `Regex` could drop a row group that held a match
  after such a write, and `Encode` could store that loss.
  - `N`: the first `Add` records the gram size, and `Decode` records the
    stored one. `Add` and queries ignore later writes to `N`; `Encode` refuses
    them. If neither `Add` nor `Decode` recorded a size, and `Trigrams` holds
    grams that do not all have `N` characters, the gram size is unknown:
    queries return every row group and `Add` stores nothing. After a size was
    recorded, queries lose matches if `Trigrams` is replaced with grams of
    another size, also when `N` is changed to that size. Make a new
    `TrigramIndex` instead.
  - `NumRGs`: a write alone does not change what `Evaluate` returns. After a
    raise, `Add` widens a stored bitmap when the row group needs it. After an
    `Add` for a row group of the index that the changed count did not allow,
    the `Contains` and `Regex` queries of that path return every row group,
    and `Encode` refuses the index, until it is built again. A bare `Search`
    is not covered while a row group that was added is at or above `NumRGs`,
    for example after `NumRGs` was lowered, or when it was 0 from the start.
    It can then lose row groups.
  - A gram size or a `NumRGs` of 0 or less no longer panics in `Add` or
    `Search`.
  - `Encode` now returns an error for an `N` that differs from the recorded
    gram size, for an unknown gram size, for a row group whose grams `Add`
    could not store, and for a trigram bitmap whose row-group count is negative
    or above the header count.

  `NewBuilder`, `gin-index build` and `BuildFromParquet` are unaffected, unless
  code writes to these fields of the built index. Rebuild files that you
  encoded after a change of `N`, or after a change of `NumRGs` that was
  followed by an `Add`: queries on them can lose matches. `Decode` finds only
  some of the files with a changed `N` (see the #147 entry) and none of the
  files with grams lost after a change of `NumRGs` (it already rejects a
  bitmap count above the header count). A reader upgrade does not help with
  the files that `Decode` cannot find. The wire format stays v11.
- `Decode` now finds files that hold trigrams of another size than the stored
  `N` (#147). Code before the #140 fix could write such a file after a change
  of `TrigramIndex.N`, and `Contains` and `Regex` on it lost row groups with no
  signal. `Decode` now drops the trigram index of each such path:
  `TrigramIndexes` has no entry for it, and `Contains` and `Regex` on it return
  every row group. Other predicates and other paths keep pruning. `Encode` and
  `gin-index extract` accept the decoded index, and the file that they write is
  also safe for older v11 readers. The check cannot find a file in which a value
  too short for an earlier, larger `N` stored no gram, if all stored grams have
  `N` characters. Rebuild each file that you encoded after a change of `N`.
  `NewBuilder`, `gin-index build` and `BuildFromParquet` are unaffected, unless
  code writes to `N` of the built index. The wire format stays v11.
- `Decode` of a compressed index (`GINc`) no longer allocates a 64 MiB buffer
  for every index (#109). It sizes the first decompression buffer from the
  zstd frame header, so an index that decodes to 17 KB now allocates well
  under 1 MiB per decode instead of about 64 MiB. If a header-sized attempt
  below the 64 MiB limit fails for any reason, `Decode` retries once with the
  64 MiB buffer, so it accepts and rejects the same inputs as before, with the
  same errors. The 64 MiB decoded-size limit and `ErrDecodedSizeExceedsLimit`
  are unchanged. The wire format stays v11.
  Known limitation: a frame without a content size still uses the 64 MiB
  path, and an oversized one was observed to allocate about 192 MiB before
  rejection (an observation, not a guaranteed bound).
- The `ToLower`, `EmailDomain` and `URLHost` transformers no longer depend on
  the Go toolchain (#102). They lowercase with the in-tree Unicode 15.0.0
  tables that #99 added for trigrams. Before, an index built with Go 1.26
  (Unicode 15.0.0) and queried with Go 1.27 (Unicode 17.0.0), or the reverse,
  could prune a matching row group on a companion. Go 1.21-1.26 already used
  Unicode 15.0.0, so indexes built with Go 1.21-1.26, and their encoded bytes,
  do not change. The wire format stays v11.
- New additive API `Normalized(alias, raw)`. It applies the transformer that
  the index holds for the companion to a raw source value at query time:
  `EQ("$.email", Normalized("domain", "Alice@Example.COM"))`. It works with
  `EQ`, `NE`, `GT`, `GTE`, `LT`, `LTE`, `IN` and `NIN`. For `IN` and `NIN`,
  wrap every element with the same alias. It never prunes on a failure. If the
  transformer reports failure or panics, the alias is unknown, the list mixes `As` and
  `Normalized`, mixes aliases or mixes markers with plain values, or the
  operator is `Contains`, `Regex`, `IsNull` or `IsNotNull`, the predicate
  returns all row groups. `As` still sends its value unchanged.
- An unknown `trigram_unicode_version` token now also makes `ToLower`,
  `EmailDomain` and `URLHost` companions return all row groups. The guard
  keys on the transformer in the index, not on the alias, and applies to `As`
  and `Normalized`. Other companions and raw paths keep pruning. `Decode`
  rejects an index whose representation section names a different transformer,
  or different transformer params, than the config section.
- Reader-version boundary: v1.6.0 readers understand an unknown token for
  trigrams but still prune lowering companions. Upgrade all readers to this
  release before any writer records a new token.
- Warning: a caller on Go 1.27 that prepares query values for these companions
  with `strings.ToLower` can miss a match for the 55 runes whose lowercase
  differs between Unicode 15.0.0 and 17.0.0. Use `Normalized`, or
  `gin.ToLower`, `gin.EmailDomain` and `gin.URLHost`.
- Rebuild advisory: rebuild indexes that ami-gin v1.6.0 or older built with a
  binary compiled by Go 1.27 or newer, if the data can hold Unicode 16 or 17
  characters (`gin-index build` or `BuildFromParquet`, from the source JSON or
  Parquet). There is no in-place migration, and this release has no tool that
  detects affected indexes. Migration tooling is tracked in #112. Indexes
  built with Go 1.21-1.26 are not affected.
- New `make cross-toolchain-check` target and a `cross-toolchain` CI job. They
  exchange real encoded indexes between go1.26.9 and go1.27.3 in all four
  build and query combinations, and require the two builder artifacts to be
  byte-identical.
- Fixed (#113): the exported `gin.RegexExtractInt` and the function that a
  registered `RegexExtractInt` companion runs (builder, `Decode`, `Normalized`)
  now use one number parser. It checks a plain decimal grammar and then calls
  `strconv.ParseFloat`, so the value is correctly rounded and is the same on
  every CPU. Before, the stored parser accumulated digits in float64: it could
  round differently from `strconv.ParseFloat` (for example "1.14"), and it gave
  different values on arm64 and amd64 for captures of about 17 or more
  significant digits. An index built on one CPU and queried with `Normalized`
  on the other could prune a matching row group.
- Behaviour change (#113): `gin.RegexExtractInt` accepts only a plain decimal
  capture: an optional leading minus sign, ASCII digits, at most one dot, and
  at least one digit. The signature is the same. It used `strconv.ParseFloat`
  directly, so it also accepted `+5`, `1e3`, `1E3`, `0x1p4`, `1_000`, `Inf`,
  `-Inf` and `NaN`; it now returns `ok=false` for them. It already rejected an
  empty capture, spaces, `0x10` and a number that overflows float64.
- Behaviour change of the stored function (#113): it already rejected the forms
  above. Two long captures change. Before, a capture that overflowed float64
  (about 309 integer digits or more) gave `+Inf` or `-Inf`, and a fraction of
  about 309 digits or more gave `NaN`. The builder rejected both as a
  non-finite numeric value (an ingest error in the numeric layer, under
  `NumericFailureMode`). Now an overflowing capture returns `ok=false`, so the
  companion's transformer `FailureMode` applies: in hard mode (the default)
  `AddDocument` fails, and in soft mode only that companion value is skipped.
  A long fraction now gets its correctly rounded value.
- New reserved regex params key `number_parser` (#113). Every `RegexExtractInt`
  spec that the builder writes stores `"number_parser":"strict_decimal_v1"`;
  `RegexExtract` (string) specs never do. Registration rejects the key, and
  `Decode` rejects a wrong type, an empty or repeated value, another spelling
  of the key, and the key on a `RegexExtract` spec. A value that a reader does
  not know does not fail `Decode`: the companion returns all row groups.
- New degrade reason `legacy_number_parser` (#113). A decoded `RegexExtractInt`
  companion without the marker holds numbers from the old parser, so it returns
  all row groups for every predicate on it, and other predicates still prune.
  Its stored bytes are kept. If the companion is also degraded for one of the
  four #115 reasons, `DegradedCompanions` lists one entry with that reason, and
  its detail also names the number parser. Rebuild the index from source data
  to restore pruning. `NewBuilder` with a decoded config registers the
  numeric specs again with the marker, so a rebuild from that config writes
  the new parser; it does not change the decoded index. There is no in-place
  migration of an encoded index.
- Rollout order (#113): upgrade every reader before a writer builds new
  indexes. A reader older than this release ignores the marker and keeps its old
  parser, so `Normalized` there can compute a value that differs from the one
  stored by the new parser, and a matching row group can be pruned. The wire format stays v11.

- `RegexExtract` and `RegexExtractInt` companions no longer depend on the Go
  toolchain (#115). A pattern with `\p{..}`, `\P{..}`, `(?i)` with
  non-ASCII runes, or a char class with non-ASCII ranges that the detector
  classifies conservatively (for example `[é-ü]`, `[^é]` or `(?i)[^a-z]`,
  whose fold set includes `ſ` and `K`) is frozen when you register
  it: the builder expands it into explicit ranges with its own Unicode
  tables. The stored params hold `pattern` (the frozen pattern),
  `source_pattern` (your pattern) and `frozen_unicode` (the builder's Unicode
  version). Before, a builder on Go 1.27 and a reader on Go 1.26, or the
  reverse, could extract different values and prune a matching row group.
  For `RegexExtract` (string) companions, patterns that the detector does not
  flag, such as `order-(\d+)`, are stored byte for byte as before.
  `RegexExtractInt` companions also store the reserved `number_parser` key
  (#113): such a spec is stored as a new compact JSON buffer (pattern, group,
  the frozen fields if any, and `number_parser`), so unknown params keys and
  the original spacing are not kept. The wire format stays v11. `Normalized` runs the
  stored pattern. An `As` value that you prepare with `gin.RegexExtract(p, g)(raw)`
  on another Go version can still differ.
- On upgraded readers, legacy regex companions without frozen metadata stop
  pruning when their patterns are classified as potentially Unicode-sensitive.
  This includes Unicode classes, some non-ASCII case-insensitive patterns, and
  conservatively classified explicit ranges. Other companions retain pruning.
  Rebuild affected indexes from source data to restore pruning.
- `Decode` no longer fails when a stored regex does not compile (for example
  `\p{Garay}` on Go 1.26) or its compile times out. That companion returns
  all row groups, and other predicates still prune. Invalid regex params
  still fail `Decode`. A compile timeout can be transient: a later `Decode`
  can restore pruning. `NewBuilder` rejects a decoded config with such a
  companion and names the source path, alias and reason.
- New additive API `GINIndex.DegradedCompanions()`. It lists the companions
  that return all row groups, with the source path, alias, a reason code
  (`legacy_unfrozen_regex`, `regex_compile_failed`, `regex_compile_timeout`,
  `unverified_frozen_regex`) and a detail. `gin-index info` prints them.
- `Encode` now rejects a config section larger than 1 MiB, which readers
  reject. `NewConfig` and `NewBuilder` check both section limits early. The
  early representation check counts every registered companion, also one
  that holds no values, so it can reject a config that `Encode` alone would
  accept.
  Registration rejects the reserved regex params keys `source_pattern`,
  `frozen_unicode` and `number_parser`.
- New `make old-reader-check` target (local, not in CI). The pre-#115 reader
  and the v1.6.0 reader decode indexes that this release builds.

## v1.6.0 (2026-10-21)

- The Go floor is now 1.26 (#97).
- Trigram grams no longer depend on the Go toolchain (#99). `Contains`,
  `Regex`, `GenerateNGrams`, `GenerateTrigrams`, `GenerateBigrams` and
  `ExtractTrigrams` now lowercase text and drop whitespace-only and
  punctuation-or-symbol-only grams with in-tree tables frozen at Unicode
  15.0.0. Before, an index built with Go 1.26 (Unicode 15.0.0) and queried
  with Go 1.27 (Unicode 17.0.0), or the reverse, could prune a matching row
  group. Go 1.21-1.26 already used Unicode 15.0.0, so indexes built with Go
  1.21-1.26, and their encoded bytes, do not change. The wire format stays
  v11.
- The index config can record `trigram_unicode_version`. A fresh index writes
  no key, and an absent key means 15.0.0. When a reader does not know the
  recorded version, it skips trigram pruning for that index only. `Contains`
  and `Regex` return all row groups, and the other operators still prune.
- Reader-version boundary: ami-gin v1.5.x and older readers ignore the field
  and cannot apply that fallback. A future table upgrade therefore requires
  that you upgrade all readers before any writer records a new version.
- Rebuild note: rebuild indexes that ami-gin v1.5.x or older built with a
  binary compiled by Go 1.27 or newer, if the data can hold Unicode 16 or 17
  characters (`gin-index build` or `BuildFromParquet`). Indexes that these
  versions built with Go 1.21-1.26 are not affected.
- `gin-index info` prints the trigram Unicode version, and marks an unknown
  version as unsupported. The new read-only `GINIndex.TrigramUnicodeVersion()`
  accessor returns it (additive API).
- The `ToLower`, `EmailDomain` and `URLHost` transformers still lowercase with
  the builder's toolchain. #102 tracks this risk.

## v1.5.0 (2026-10-06)

- `IsNull` now selects a row group whose single document lacks the path, in
  aggregated indexes and in plain 1:1 indexes. An absent key counts as null
  whatever the row group's document count. This replaces the README rule that
  a one-document row group keeps the historical reading. Callers who read
  `IsNull` as "explicit null only" now get more row groups. This is safe for
  pruning, because it can only over-select.
- `IsNull` no longer under-selects a one-document row group without the path,
  so `NE` union `IsNull` is complete (#89). The answer is derived at query time
  from root presence (the `$` path's present row groups minus the path's present
  row groups). The wire format stays v11, and existing v11 indexes are fixed on
  read with no rebuild.

## v1.4.0 (2026-10-06)

- Add `EncoderProfileBoundedMemoryUncached` (#83), a third encoder profile
  for batch jobs that encode once and must not keep the shared encoder live.
  It builds a one-worker, low-memory zstd encoder for each call and drops it,
  so the heap retained after a level-15 encode is near zero instead of about
  42 MB. Do not use it in a process that encodes often: each call pays
  construction, about 2 ms and 44 MB allocated at level 15 on a small index.
  N concurrent calls build N encoders, about N x 44 MB at level 15, and the
  library sets no limit. Output is byte-identical at the same level and the
  wire format does not change. Select it with the existing `WithEncodeProfile`
  and `WithEncoderProfile`. There is no new option and no CLI flag.

## v1.3.0 (2026-09-27)

- Opt-in bounded-memory zstd encoder profile (#79). The shared encoder that
  `Encode` reuses keeps one worker per `GOMAXPROCS`, and each additional
  level-15 worker retains about 34 MB, so a 16-CPU host held roughly 560 MB
  after its first encode. `EncoderProfileBoundedMemory` keeps a single worker
  with zstd's lower-memory buffers (about 42 MB at level 15 regardless of
  `GOMAXPROCS`) while producing byte-identical output at the same level.
  Select it per call with `WithEncodeProfile` (an `EncodeOption`) or on the
  config with `WithEncoderProfile` (a `ConfigOption`) so `WriteSidecar`,
  `EncodeToMetadata` and S3 sidecars use it; the per-call option wins.
  `WriteSidecar`, `EncodeToMetadata`, `RebuildWithIndex` and
  `S3Client.WriteSidecar`/`WriteSidecarContext` accept trailing
  `EncodeOption`s, so a decoded index, which always carries the default
  profile, can be re-encoded with the bounded profile without a config.
  `gin-index build`, `extract` and `experiment` gain `-low-memory`. Encoders
  are cached by zstd mode and profile, so the two profiles never share an
  instance. The profile is
  runtime-only and not serialized; the default profile and the wire format
  (`v11`) are unchanged. `make bench-encoder-profile` reports retained memory,
  allocations, time and compressed size at `GOMAXPROCS` 1, 4 and 16.

## v1.2.0 (2026-09-16)

- `NIN` now drops a multi-value row group whose distinct values all fall
  inside the query list (#63). The `AggregateIndex` gains `DistinctCounts`,
  one `uint32` per multi-value row group: the number of distinct string,
  boolean, null and container (object or array) values, plus one for a
  single numeric value. A container value now also marks a two-document
  row group multi-value, so `NE` and `NIN` keep it. A row group whose
  numbers span a range has an unknown count (`0`) and stays kept. Wire
  format `v10` -> `v11`; rebuild serialized indexes.

## v1.1.1 (2026-09-16)

- `Regex` with `(?i)` no longer prunes a match that uses a non-ASCII case fold
  (#70). `(?i)sss` matches `ſſſ` (long s) but the trigram index lowercases with
  `strings.ToLower`, which keeps `ſ`. A case-folded literal is now skipped
  when any rune's `unicode.SimpleFold` orbit does not lower to one rune, so
  such patterns fall back to a full scan. Among ASCII letters, only `s`/`S`
  are affected — their fold orbit includes long s (`ſ`), which
  `unicode.ToLower` does not fold back to `s`. `k`/`K` (Kelvin sign orbit)
  and accented Latin letters still prune; Greek and a few Cyrillic letters
  are also affected. The index format is unchanged.
- `Regex` no longer prunes a row group that holds a match (#68). Literal
  extraction now tracks whether a node's literals are whole (the node matches
  exactly those strings) or fragments (every match contains one of them
  somewhere). Only whole sets are multiplied across a concatenation; an
  alternation with a branch that proves nothing yields nothing; an unbounded
  repetition (`+`, `{n,}`) contributes its literals as fragments; exceeding the
  expansion cap (100) yields nothing instead of a cut list, so such patterns
  fall back to a full scan. `ExtractLiterals("ab+c")` is now `a`, `b`, `c`
  (too short to prune) rather than `abc`; patterns such as `(error|warn)_msg`
  and `foo.*bar` are unchanged. Property tests against `regexp` over a small
  pattern grammar pin the superset.

## v1.1.0 (2026-09-14)

- `NE`, `NIN` and `IsNull` are now sound when several documents share one
  `DocID` (`RowGroupCodec`, repeated `AddDocument`). The builder records a
  per-path `AggregateIndex` (`MultiValueRGs`, `AbsentRGs`) for row groups
  holding more than one document; `NE`/`NIN` keep multi-value row groups and
  `IsNull` keeps row groups where a document lacks the path. One-document
  row groups keep their previous answers. Wire format `v9` -> `v10` (#60,
  #61).
- Array elements are indexed only under their canonical wildcard paths (for
  example, `$.items[*].id`), rather than private numeric paths such as
  `$.items[0].id`. Rebuild indexes containing arrays after upgrading: the
  exported `PathDirectory`, `Header.NumPaths`, `gin-index info` path listing,
  and serialized bytes will intentionally change, usually becoming smaller.
- Added `GINConfig.MaxStagedPaths` and `WithMaxStagedPaths(limit)` to bound
  all JSON paths staged for each document, including internal companion
  transformer paths. The root and object or array containers count. A limit
  failure is a hard `*IngestError` from `AddDocument`, with
  `Layer() == IngestLayerResource`; it is not affected by
  `WithParserFailureMode` and never appears at `Finalize`. Both
  `gin-index build` and `gin-index experiment` expose this bound via
  `--max-staged-paths`.
- Added the opt-in same-package `pure-simdjson` parser adapter. Builds compiled with `-tags simdjson` can call `NewSIMDParser() (CloseableParser, error)`, handle native construction errors, select the parser explicitly with `WithParser(p)`, and deterministically release its native handle with `Close`; its parser name is `pure-simdjson`. Ordinary builds and the default `NewBuilder` remain stdlib-only. Valid out-of-range numeric literals now follow the same path-aware `NumericFailureMode` behavior under both parsers, while malformed JSON remains governed by `ParserFailureMode`. See [`docs/simd-deployment.md`](docs/simd-deployment.md) for activation, ownership, loading, integrity, fallback, and numeric-limit details.
- The root package now exports `IngestError` for hard per-document ingest failures. Callers inspect it via `Path()`, `Layer()`, `Value()`, `Unwrap()`, and `Cause()`; `Layer()` uses `parser`, `transformer`, `numeric`, `schema`, and `resource` values. `Value()` is verbatim for document-data failures and empty for resource failures; resource diagnostics remain in `Cause()`. Document-data values are neither redacted nor truncated by the library, so callers own redaction and output-size policy. `gin-index experiment --on-error continue` text and JSON summaries now group structured failures by layer with at most 3 samples per layer, use an `unknown` bucket for non-`IngestError` failures, and emit `aborted:tragic` when continue mode aborts on a closed builder.
- `IngestFailureMode` / `IngestFailureHard` / `IngestFailureSoft` are the preferred failure-mode names. Deprecated source-compatible aliases `TransformerFailureMode` / `TransformerFailureStrict` / `TransformerFailureSoft` remain available for pre-phase-17 callers.
- Companion transformer soft mode is representation-scoped: `WithTransformerFailureMode(gin.IngestFailureSoft)` skips only the derived alias when a transformer returns `ok=false`; it does not drop the source document.

  Before: `gin.WithTransformerFailureMode(gin.TransformerFailureSoft)`

  After: `gin.WithTransformerFailureMode(gin.IngestFailureSoft)`

- New config options extend the taxonomy to parser and numeric failures:
  - `WithParserFailureMode(mode)` — drop documents that fail JSON parsing under `IngestFailureSoft`; surface the error under `IngestFailureHard` (default).
  - `WithNumericFailureMode(mode)` — drop documents that fail numeric coercion or hit unsupported mixed-numeric promotion under `IngestFailureSoft`; surface the error under `IngestFailureHard` (default).
- New builder observability:
  - `NumSoftSkippedDocuments()` returns the count of documents dropped by soft parser or numeric failures.
  - `NumSoftSkippedRepresentations()` returns the count of companion representations skipped by soft transformer failures.
  - `SoftSkippedDocuments()` is a deprecated alias for `NumSoftSkippedDocuments()`; prefer the new name.
