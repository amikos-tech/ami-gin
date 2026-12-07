# RegexExtractInt cross-architecture fixtures (#113)

Before #113, the stored `RegexExtractInt` closure parsed captures with a
float64 loop that the compiler fuses into FMA on arm64 but not on amd64
`GOAMD64=v1`. Spike 009 found captures that gave other bits on the two CPUs.
An index built on one CPU then pruned the matching row group under
`EQ(path, Normalized(alias, raw))` on the other (6 of 6). The parser now uses
`strconv.ParseFloat`, which gives the same bits on every CPU.

## Files

| File | Built on | Content |
|------|----------|---------|
| `built-arm64.gin` | darwin/arm64 | 8 row groups, one document `{"v":"id-<capture>"}` each, with `WithRegexExtractIntTransformer("$.v", "num", "id-([0-9.]+)", 1)` |
| `built-amd64-v1.gin` | darwin/amd64 `GOAMD64=v1` (Rosetta) | Same documents |

The captures are the six divergent spike 009 inputs (three 21-digit integers,
three 18-digit fractions) and two controls (`12345`, `6.5`). They are listed
with their bits in `regex_number_crossarch_test.go`. The indexes are encoded
without compression. With the #113 parser the two files are byte-identical.

## Tests

`regex_number_crossarch_test.go` decodes both files and requires that
`EQ("$.v", Normalized("num", "id-"+capture))` keeps exactly row group `i` for
every capture. It also builds the index on the running CPU and round-trips it
through a temp file. `TestRegexExtractIntCrossArchLegacyControl` rebuilds the
pre-#113 failure from the committed legacy bits and requires that it prunes
6 of 6.

Run on arm64 (the amd64 v1 fixture is the cross-architecture case):

```sh
go test -count=1 -run 'TestRegexExtractIntCrossArch' -v .
```

Run as amd64 v1 (the arm64 fixture is the cross-architecture case). On Apple
silicon this runs under Rosetta:

```sh
GOARCH=amd64 GOAMD64=v1 go test -count=1 -run 'TestRegexExtractIntCrossArch' -v .
```

## Regenerate

One run per CPU. The generator fails unless the legacy parser bits match the
CPU (fused on arm64, plain on amd64 v1):

```sh
go test -tags regenerate_goldens -run TestRegenerateRegexNumberCrossArchGoldens .
GOARCH=amd64 GOAMD64=v1 go test -tags regenerate_goldens -run TestRegenerateRegexNumberCrossArchGoldens .
```
