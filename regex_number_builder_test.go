package gin

import (
	"bytes"
	"encoding/json"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

// NewBuilder upgrade of legacy RegexExtractInt specs (#113, D2b): a builder
// made from a decoded config registers marked copies of unmarked numeric
// specs. It never changes the decoded index.

const regexNumberBuilderMarkedRef = `{"pattern":"(\\d+)\\p{Lu}","group":1,"number_parser":"strict_decimal_v1"}`

// regexNumberBuilderDecodedLegacy decodes the fixture index that holds the
// unmarked num spec ($.code, healthy pattern) and the unmarked n2 spec
// ($.ref, legacy_unfrozen_regex pattern).
func regexNumberBuilderDecodedLegacy(t *testing.T) *GINIndex {
	t.Helper()
	return mustDecodeRegexUnicode(t, regexUnicodeRawIndex(t, regexUnicodeUnmarkedNum, regexUnicodeLegacyN2))
}

// regexNumberBuilderSpecBytes returns the params bytes of every serializable
// spec in the config (both maps) and in the index representations, keyed by
// "map:path:alias", copied.
func regexNumberBuilderSpecBytes(idx *GINIndex) map[string]string {
	out := map[string]string{}
	for path, list := range idx.Config.representationSpecs {
		for _, spec := range list {
			out["specs:"+path+":"+spec.Alias] = string(bytes.Clone(spec.Transformer.Params))
		}
	}
	for path, list := range idx.Config.representationTransformers {
		for _, registered := range list {
			out["registered:"+path+":"+registered.Alias] = string(bytes.Clone(registered.Transformer.Params))
		}
	}
	for _, representation := range idx.representations {
		out["representation:"+representation.SourcePath+":"+representation.Alias] = string(bytes.Clone(representation.Transformer.Params))
	}
	return out
}

func TestNewBuilderUpgradeMarksLegacyNumber(t *testing.T) {
	decoded := regexNumberBuilderDecodedLegacy(t)
	requireRegexUnicodeDegraded(t, decoded, map[string]DegradeReason{
		"$.code#num": DegradeReasonLegacyNumberParser,
		"$.ref#n2":   DegradeReasonLegacyUnfrozenRegex,
	})

	built := buildRegexUnicodeIndex(t, *decoded.Config)
	// The marker is written, so the num companion is healthy and prunes.
	requireRegexUnicodeDegraded(t, built, map[string]DegradeReason{"$.ref#n2": DegradeReasonLegacyUnfrozenRegex})
	requireRows(t, built, EQ("$.code", As("num", float64(7))), []int{0, 3})
	requireRows(t, built, EQ("$.code", Normalized("num", "order-8")), []int{1})

	// Finalize reports what a reader of the encoded index reports.
	roundTrip := mustDecodeRegexUnicode(t, mustEncodeUncompressed(t, built))
	if !reflect.DeepEqual(built.DegradedCompanions(), roundTrip.DegradedCompanions()) {
		t.Fatalf("Finalize DegradedCompanions = %+v, Decode(Encode) = %+v", built.DegradedCompanions(), roundTrip.DegradedCompanions())
	}
	requireRows(t, roundTrip, EQ("$.code", As("num", float64(7))), []int{0, 3})

	// The builder's index encodes the marker in both sections.
	configParams, repParams := regexUnicodeSectionParams(t, roundTrip, "num")
	if string(configParams) != regexUnicodeMarkedNumParams || string(repParams) != regexUnicodeMarkedNumParams {
		t.Fatalf("num params: config %s, representation %s, want %s", configParams, repParams, regexUnicodeMarkedNumParams)
	}
}

// TestNewBuilderUpgradeKeepsOtherDegradation: the upgrade clears only the
// number-parser cause. A numeric spec that is also legacy_unfrozen_regex or
// unverified_frozen_regex stays degraded for that reason, and its Detail no
// longer names the number parser.
func TestNewBuilderUpgradeKeepsOtherDegradation(t *testing.T) {
	t.Run("legacy_unfrozen_regex", func(t *testing.T) {
		decoded := regexNumberBuilderDecodedLegacy(t)
		for _, entry := range decoded.DegradedCompanions() {
			if entry.Alias == "n2" && !strings.Contains(entry.Detail, "pre-#113") {
				t.Fatalf("setup: decoded n2 detail %q must name the number-parser cause", entry.Detail)
			}
		}
		built := buildRegexUnicodeIndex(t, *decoded.Config)
		got := built.DegradedCompanions()
		if len(got) != 1 || got[0].Alias != "n2" || got[0].Reason != DegradeReasonLegacyUnfrozenRegex {
			t.Fatalf("DegradedCompanions = %+v, want only n2 as legacy_unfrozen_regex", got)
		}
		if strings.Contains(got[0].Detail, "pre-#113") || !strings.Contains(got[0].Detail, "Unicode tables") {
			t.Fatalf("n2 detail %q: want the legacy_unfrozen_regex detail only", got[0].Detail)
		}
		// The pattern is kept: the n2 spec has the marker and the same pattern.
		roundTrip := mustDecodeRegexUnicode(t, mustEncodeUncompressed(t, built))
		configParams, repParams := regexUnicodeSectionParams(t, roundTrip, "n2")
		if string(configParams) != regexNumberBuilderMarkedRef || string(repParams) != regexNumberBuilderMarkedRef {
			t.Fatalf("n2 params: config %s, representation %s, want %s", configParams, repParams, regexNumberBuilderMarkedRef)
		}
		// Still degraded: every row group for a predicate on it.
		requireRows(t, built, EQ("$.ref", As("n2", float64(1))), []int{0, 1, 2, 3})

	})

	// A frozen spec that fails verifyFrozenRegexText (its pattern holds \p) is
	// degraded but is not a placeholder, so the upgrade marks it and
	// classifies it again.
	t.Run("unverified_frozen_regex", func(t *testing.T) {
		spec := regexUnicodeRawSpec{"$.code", "num", TransformerRegexExtractInt,
			`{"pattern":"order-([0-9]+)\\p{Lu}*","group":1,"source_pattern":"order-([0-9]+)\\p{Lu}*","frozen_unicode":"17.0.0"}`}
		decoded := mustDecodeRegexUnicode(t, regexUnicodeRawIndex(t, spec))
		before := decoded.DegradedCompanions()
		if len(before) != 1 || before[0].Reason != DegradeReasonUnverifiedFrozenRegex || !strings.Contains(before[0].Detail, "pre-#113") {
			t.Fatalf("setup: decoded DegradedCompanions = %+v, want unverified_frozen_regex naming the number-parser cause", before)
		}

		built := buildRegexUnicodeIndex(t, *decoded.Config)
		got := built.DegradedCompanions()
		if len(got) != 1 || got[0].Alias != "num" || got[0].Reason != DegradeReasonUnverifiedFrozenRegex {
			t.Fatalf("DegradedCompanions = %+v, want only num as unverified_frozen_regex", got)
		}
		if strings.Contains(got[0].Detail, "pre-#113") {
			t.Fatalf("num detail %q: want the unverified_frozen_regex detail only", got[0].Detail)
		}

		roundTrip := mustDecodeRegexUnicode(t, mustEncodeUncompressed(t, built))
		if !reflect.DeepEqual(got, roundTrip.DegradedCompanions()) {
			t.Fatalf("Finalize DegradedCompanions = %+v, Decode(Encode) = %+v", got, roundTrip.DegradedCompanions())
		}
		want := regexWireParams{Pattern: `order-([0-9]+)\p{Lu}*`, Group: 1, SourcePattern: `order-([0-9]+)\p{Lu}*`, FrozenUnicode: "17.0.0", NumberParser: regexNumberParserStrict}
		configParams, repParams := regexUnicodeSectionParams(t, roundTrip, "num")
		for _, stored := range []json.RawMessage{configParams, repParams} {
			wire, _, err := decodeRegexWireParams(stored)
			if err != nil || wire != want {
				t.Fatalf("stored params %s: %+v err %v, want %+v", stored, wire, err, want)
			}
		}
		requireRows(t, built, EQ("$.code", As("num", float64(8))), []int{0, 1, 2, 3})
	})
}

// TestNewBuilderUpgradeRejectsPlaceholder: a companion whose regex did not
// compile at Decode is not upgraded and not reclassified, so NewBuilder still
// rejects it with its reason.
func TestNewBuilderUpgradeRejectsPlaceholder(t *testing.T) {
	invalid := regexUnicodeRawSpec{"$.code", "num", TransformerRegexExtractInt, `{"pattern":"[invalid","group":0}`}
	decoded := mustDecodeRegexUnicode(t, regexUnicodeRawIndex(t, invalid))
	before := regexNumberBuilderSpecBytes(decoded)
	_, err := NewBuilder(*decoded.Config, 4)
	if err == nil {
		t.Fatal("NewBuilder: err = nil, want a placeholder error")
	}
	for _, want := range []string{"$.code", `"num"`, string(DegradeReasonRegexCompileFailed), "no executable transformer"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("NewBuilder err = %v, want it to hold %q", err, want)
		}
	}
	if after := regexNumberBuilderSpecBytes(decoded); !reflect.DeepEqual(before, after) {
		t.Fatalf("NewBuilder changed the decoded specs: %v -> %v", before, after)
	}
}

// TestNewBuilderUpgradeRejectsTimedOutPlaceholder (R1): a compile that timed
// out at Decode is a placeholder, even when a later compile would succeed.
// The upgrade must not compile again and hide it from NewBuilder.
func TestNewBuilderUpgradeRejectsTimedOutPlaceholder(t *testing.T) {
	data := regexUnicodeRawIndex(t, regexUnicodeUnmarkedNum)
	release := make(chan struct{})
	restore := stubRegexCompile(t, 20*time.Millisecond, func(pattern string) (*regexp.Regexp, error) {
		<-release
		return regexp.Compile(pattern)
	})
	decoded := mustDecodeRegexUnicode(t, data)
	close(release)
	restore()

	registered := decoded.Config.representations("$.code")
	if len(registered) != 1 || registered[0].degraded == nil ||
		registered[0].degraded.reason != DegradeReasonRegexCompileTimeout || !registered[0].degraded.placeholder {
		t.Fatalf("setup: registered = %+v, want a regex_compile_timeout placeholder", registered)
	}
	before := regexNumberBuilderSpecBytes(decoded)
	// Normal compilation is back: a second compile would succeed.
	_, err := NewBuilder(*decoded.Config, 4)
	if err == nil {
		t.Fatal("NewBuilder: err = nil, want the timed-out placeholder to be rejected")
	}
	for _, want := range []string{"$.code", `"num"`, string(DegradeReasonRegexCompileTimeout)} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("NewBuilder err = %v, want it to hold %q", err, want)
		}
	}
	if after := regexNumberBuilderSpecBytes(decoded); !reflect.DeepEqual(before, after) {
		t.Fatalf("NewBuilder changed the decoded specs: %v -> %v", before, after)
	}
}

// regexNumberBuilderSizeFixture builds an encoded index from the raw config
// cfg (seam builder, so the specs stay unmarked) with one document that every
// numeric spec matches.
func regexNumberBuilderEncode(t *testing.T, cfg GINConfig) []byte {
	t.Helper()
	builder := mustNewLegacyBuilder(t, cfg, 1)
	if err := builder.AddDocument(0, []byte(`{"code":"order-7"}`)); err != nil {
		t.Fatalf("AddDocument: %v", err)
	}
	return mustEncodeUncompressed(t, builder.Finalize())
}

// markerBytes is the size that the marker adds to one params payload.
var regexNumberBuilderMarkerBytes = len(`,"number_parser":"strict_decimal_v1"`)

// TestNewBuilderUpgradeSizeCheckAfterMarker (R2): the size checks run on the
// upgraded config. Each fixture fits its section before the upgrade (Encode
// accepts it, and so does the builder without the upgrade) and exceeds it after
// the marker is added.
//
// Measured sizes: Encode adds the trigram_unicode_version token (35 bytes) that
// the NewBuilder check does not count, and the marker adds 36 bytes to every
// spec in each section. A config section that Encode accepts and that the marker
// pushes over the limit therefore has exactly one size: limit-35. For the
// representation section the test uses ten specs; the measured sections are
// 1047667 bytes (config) and 1048471 bytes (representation) of 1048576, so the
// 360 bytes of marker cross only the representation limit.
func TestNewBuilderUpgradeSizeCheckAfterMarker(t *testing.T) {
	t.Run("config section", func(t *testing.T) {
		cfg := regexUnicodeRawConfig(t, regexUnicodeUnmarkedNum)
		cfg.ftsPaths = []string{"$.pad"}
		base, err := marshalSerializedConfig(&cfg, "")
		if err != nil {
			t.Fatal(err)
		}
		const tokenBytes = len(`,"trigram_unicode_version":"15.0.0"`)
		pad := maxConfigSize - tokenBytes - len(base)
		if pad < 0 {
			t.Fatalf("setup: base config %d bytes is already larger than the limit", len(base))
		}
		cfg.ftsPaths = []string{"$.pad" + strings.Repeat("p", pad)}
		if got, err := marshalSerializedConfig(&cfg, ""); err != nil || len(got) != maxConfigSize-tokenBytes {
			t.Fatalf("setup: config section = %d (err %v), want %d", len(got), err, maxConfigSize-tokenBytes)
		}
		data := regexNumberBuilderEncode(t, cfg)
		decoded := mustDecodeRegexUnicode(t, data)
		before := regexNumberBuilderSpecBytes(decoded)
		degradedBefore := decoded.DegradedCompanions()

		// The seam (no upgrade) builds the same config.
		if _, err := newBuilder(*decoded.Config, 4, false); err != nil {
			t.Fatalf("newBuilder without the upgrade: %v", err)
		}
		_, err = NewBuilder(*decoded.Config, 4)
		if err == nil || !strings.Contains(err.Error(), "config section size") || !strings.Contains(err.Error(), "exceeds max") {
			t.Fatalf("NewBuilder err = %v, want the config section size error", err)
		}
		if after := regexNumberBuilderSpecBytes(decoded); !reflect.DeepEqual(before, after) {
			t.Fatalf("NewBuilder changed the decoded specs")
		}
		if !reflect.DeepEqual(degradedBefore, decoded.DegradedCompanions()) {
			t.Fatalf("NewBuilder changed DegradedCompanions")
		}
	})

	t.Run("representation section", func(t *testing.T) {
		// 100 specs keep each padded pattern near 10 KB. With 10 specs a
		// pattern is near 100 KB, and under -race its compile can pass the
		// 100 ms regex compile timeout on a CI runner.
		const specs = 100
		build := func(padding int) GINConfig {
			// An optional literal ahead of the capture pads the pattern; the
			// document still matches.
			pattern := `(?:` + strings.Repeat("z", padding) + `)?order-(\d+)`
			raw := make([]regexUnicodeRawSpec, specs)
			for i := range raw {
				params, err := json.Marshal(RegexParams{Pattern: pattern, Group: 1})
				if err != nil {
					t.Fatal(err)
				}
				raw[i] = regexUnicodeRawSpec{"$.code", "n" + strconv.Itoa(i), TransformerRegexExtractInt, string(params)}
			}
			return regexUnicodeRawConfig(t, raw...)
		}
		sections := func(cfg GINConfig) (configSize, representationSize int) {
			config, err := marshalSerializedConfig(&cfg, "")
			if err != nil {
				t.Fatal(err)
			}
			representation, err := marshalRepresentationSection(collectRepresentationsFromConfig(&cfg))
			if err != nil {
				t.Fatal(err)
			}
			return len(config), len(representation)
		}
		_, base := sections(build(0))
		_, perPad := sections(build(1))
		perPad -= base
		// Land 100 bytes below the limit: the marker adds 36 bytes per spec.
		padding := (maxRepresentationSectionSize - 100 - base) / perPad
		cfg := build(padding)
		configSize, representationSize := sections(cfg)
		markerTotal := specs * regexNumberBuilderMarkerBytes
		t.Logf("config section %d, representation section %d, limit %d, marker adds %d per section",
			configSize, representationSize, maxRepresentationSectionSize, markerTotal)
		if representationSize > maxRepresentationSectionSize || representationSize+markerTotal <= maxRepresentationSectionSize {
			t.Fatalf("setup: representation section %d must fit and exceed the limit with the marker (+%d)", representationSize, markerTotal)
		}
		if configSize+markerTotal > maxConfigSize {
			t.Fatalf("setup: config section %d + %d would exceed the limit too; the test must name the representation section", configSize, markerTotal)
		}
		decoded := mustDecodeRegexUnicode(t, regexNumberBuilderEncode(t, cfg))
		before := regexNumberBuilderSpecBytes(decoded)
		degradedBefore := decoded.DegradedCompanions()

		if _, err := newBuilder(*decoded.Config, 4, false); err != nil {
			t.Fatalf("newBuilder without the upgrade: %v", err)
		}
		_, err := NewBuilder(*decoded.Config, 4)
		if err == nil || !strings.Contains(err.Error(), "representation section size") || !strings.Contains(err.Error(), "exceeds max") {
			t.Fatalf("NewBuilder err = %v, want the representation section size error", err)
		}
		if after := regexNumberBuilderSpecBytes(decoded); !reflect.DeepEqual(before, after) {
			t.Fatalf("NewBuilder changed the decoded specs")
		}
		if !reflect.DeepEqual(degradedBefore, decoded.DegradedCompanions()) {
			t.Fatalf("NewBuilder changed DegradedCompanions")
		}
	})
}

// TestNewBuilderUpgradeKeepsFrozenParams (R3): the upgrade keeps the executable
// pattern, group, source_pattern and frozen_unicode of a frozen numeric spec,
// whether the marker is absent or unknown. An upgrade that kept source_pattern
// as the executable pattern would extract nothing from "ref-12".
func TestNewBuilderUpgradeKeepsFrozenParams(t *testing.T) {
	docs := []string{`{"code":"ref-12"}`, `{"code":"ref-7"}`, `{"code":"src-12"}`}
	for _, tc := range []struct{ name, numberParser string }{
		{"no marker", ""},
		{"unknown marker", "strict_decimal_v9"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			params, err := json.Marshal(regexWireParams{
				Pattern:       `ref-([0-9]+)`,
				Group:         1,
				SourcePattern: `src-(\d+)`,
				FrozenUnicode: regexUnicodeV15,
				NumberParser:  tc.numberParser,
			})
			if err != nil {
				t.Fatal(err)
			}
			spec := regexUnicodeRawSpec{"$.code", "num", TransformerRegexExtractInt, string(params)}
			legacy := mustNewLegacyBuilder(t, regexUnicodeRawConfig(t, spec), len(docs))
			for rg, doc := range docs {
				if err := legacy.AddDocument(DocID(rg), []byte(doc)); err != nil {
					t.Fatalf("AddDocument(%d): %v", rg, err)
				}
			}
			decoded := mustDecodeRegexUnicode(t, mustEncodeUncompressed(t, legacy.Finalize()))
			requireRegexUnicodeDegraded(t, decoded, map[string]DegradeReason{"$.code#num": DegradeReasonLegacyNumberParser})

			builder := mustNewBuilder(t, *decoded.Config, len(docs))
			for rg, doc := range docs {
				if err := builder.AddDocument(DocID(rg), []byte(doc)); err != nil {
					t.Fatalf("AddDocument(%d): %v", rg, err)
				}
			}
			built := builder.Finalize()
			roundTrip := mustDecodeRegexUnicode(t, mustEncodeUncompressed(t, built))
			for label, idx := range map[string]*GINIndex{"built": built, "decoded": roundTrip} {
				if got := idx.DegradedCompanions(); len(got) != 0 {
					t.Fatalf("%s: DegradedCompanions = %+v, want none", label, got)
				}
				configParams, repParams := regexUnicodeSectionParams(t, idx, "num")
				for _, stored := range []json.RawMessage{configParams, repParams} {
					wire, marked, err := decodeRegexWireParams(stored)
					if err != nil || !marked {
						t.Fatalf("%s: stored params %s: marked %v err %v, want a frozen spec", label, stored, marked, err)
					}
					want := regexWireParams{Pattern: `ref-([0-9]+)`, Group: 1, SourcePattern: `src-(\d+)`, FrozenUnicode: regexUnicodeV15, NumberParser: regexNumberParserStrict}
					if wire != want {
						t.Fatalf("%s: stored %+v, want %+v", label, wire, want)
					}
				}
				requireRows(t, idx, EQ("$.code", Normalized("num", "ref-12")), []int{0})
				requireRows(t, idx, EQ("$.code", As("num", float64(12))), []int{0})
				requireRows(t, idx, EQ("$.code", As("num", float64(7))), []int{1})
			}
		})
	}
}

// TestNewBuilderUpgradeDoesNotMutateDecoded: NewBuilder works on copies. The
// decoded config, its two registration maps and the decoded index keep their
// bytes and their degradation, and the decoded index still returns every row
// group for the legacy companion.
func TestNewBuilderUpgradeDoesNotMutateDecoded(t *testing.T) {
	decoded := regexNumberBuilderDecodedLegacy(t)
	before := regexNumberBuilderSpecBytes(decoded)
	degradedBefore := decoded.DegradedCompanions()
	specsBefore := reflect.ValueOf(decoded.Config.representationSpecs).Pointer()
	registeredBefore := reflect.ValueOf(decoded.Config.representationTransformers).Pointer()

	builder := mustNewBuilder(t, *decoded.Config, len(regexUnicodeDocs))
	if reflect.ValueOf(builder.config.representationSpecs).Pointer() == specsBefore ||
		reflect.ValueOf(builder.config.representationTransformers).Pointer() == registeredBefore {
		t.Fatal("the builder shares a registration map with the decoded config")
	}
	for rg, doc := range regexUnicodeDocs {
		if err := builder.AddDocument(DocID(rg), []byte(doc)); err != nil {
			t.Fatalf("AddDocument(%d): %v", rg, err)
		}
	}
	builder.Finalize()

	if after := regexNumberBuilderSpecBytes(decoded); !reflect.DeepEqual(before, after) {
		t.Fatalf("the decoded specs changed: %v -> %v", before, after)
	}
	if !reflect.DeepEqual(degradedBefore, decoded.DegradedCompanions()) {
		t.Fatalf("the decoded DegradedCompanions changed: %+v -> %+v", degradedBefore, decoded.DegradedCompanions())
	}
	if reflect.ValueOf(decoded.Config.representationSpecs).Pointer() != specsBefore ||
		reflect.ValueOf(decoded.Config.representationTransformers).Pointer() != registeredBefore {
		t.Fatal("the decoded config has other registration maps")
	}
	for _, registered := range decoded.Config.representations("$.code") {
		if registered.degraded == nil || registered.degraded.reason != DegradeReasonLegacyNumberParser {
			t.Fatalf("the decoded num registration lost its degradation: %+v", registered.degraded)
		}
	}
	requireRows(t, decoded, EQ("$.code", As("num", float64(7))), []int{0, 1, 2, 3})
}

// TestNewBuilderUpgradeLeavesMarkedConfigAlone: a config without a legacy
// numeric spec is not copied or changed. Custom functions get no marker, and a
// RegexExtract (string) spec is not touched.
func TestNewBuilderUpgradeLeavesMarkedConfigAlone(t *testing.T) {
	cfg, err := NewConfig(
		WithRegexExtractIntTransformer("$.code", "num", regexUnicodeCodePattern, 1),
		WithRegexExtractTransformer("$.name", "plain", `([A-Z]+)`, 1),
		WithCustomTransformer("$.status", "custom", ToLower),
	)
	if err != nil {
		t.Fatal(err)
	}
	specs := reflect.ValueOf(cfg.representationSpecs).Pointer()
	registered := reflect.ValueOf(cfg.representationTransformers).Pointer()
	builder := mustNewBuilder(t, cfg, 1)
	if reflect.ValueOf(builder.config.representationSpecs).Pointer() != specs ||
		reflect.ValueOf(builder.config.representationTransformers).Pointer() != registered {
		t.Fatal("NewBuilder copied the maps of a config that needs no upgrade")
	}

	// A decoded config with a RegexExtract (string) spec and no number spec.
	plain := regexUnicodeRawSpec{"$.name", "plain", TransformerRegexExtract, `{"pattern":"([A-Z]+)","group":1}`}
	decoded := mustDecodeRegexUnicode(t, regexUnicodeRawIndex(t, plain, regexUnicodeSafeNum))
	before := regexNumberBuilderSpecBytes(decoded)
	specs = reflect.ValueOf(decoded.Config.representationSpecs).Pointer()
	builder = mustNewBuilder(t, *decoded.Config, 1)
	if reflect.ValueOf(builder.config.representationSpecs).Pointer() != specs {
		t.Fatal("NewBuilder copied the maps of a decoded config that needs no upgrade")
	}
	if after := regexNumberBuilderSpecBytes(decoded); !reflect.DeepEqual(before, after) {
		t.Fatalf("the decoded specs changed: %v -> %v", before, after)
	}
	for _, registered := range builder.config.representations("$.name") {
		if string(registered.Transformer.Params) != plain.params {
			t.Fatalf("string spec params = %s, want %s", registered.Transformer.Params, plain.params)
		}
	}
}

// TestNewBuilderLegacySeamKeepsBytes: the builder without the upgrade (tests
// only) writes unmarked numeric specs as it found them, so legacy fixtures stay
// legacy; NewBuilder on the same config marks them.
func TestNewBuilderLegacySeamKeepsBytes(t *testing.T) {
	cfg := regexUnicodeRawConfig(t, regexUnicodeUnmarkedNum)
	legacy := mustDecodeRegexUnicode(t, mustEncodeUncompressed(t, buildRegexUnicodeLegacyIndex(t, cfg)))
	configParams, repParams := regexUnicodeSectionParams(t, legacy, "num")
	if string(configParams) != regexUnicodeUnmarkedNum.params || string(repParams) != regexUnicodeUnmarkedNum.params {
		t.Fatalf("seam params: config %s, representation %s, want %s", configParams, repParams, regexUnicodeUnmarkedNum.params)
	}
	requireRegexUnicodeDegraded(t, legacy, map[string]DegradeReason{"$.code#num": DegradeReasonLegacyNumberParser})

	marked := mustDecodeRegexUnicode(t, mustEncodeUncompressed(t, buildRegexUnicodeIndex(t, cfg)))
	configParams, repParams = regexUnicodeSectionParams(t, marked, "num")
	if string(configParams) != regexUnicodeMarkedNumParams || string(repParams) != regexUnicodeMarkedNumParams {
		t.Fatalf("NewBuilder params: config %s, representation %s, want %s", configParams, repParams, regexUnicodeMarkedNumParams)
	}
	if got := marked.DegradedCompanions(); len(got) != 0 {
		t.Fatalf("NewBuilder DegradedCompanions = %+v, want none", got)
	}
}

// TestUpgradeLegacyNumberParsersReportsBadParams: params that do not decode
// fail the upgrade with the source path and alias. The spec is not skipped and
// left unmarked.
func TestUpgradeLegacyNumberParsersReportsBadParams(t *testing.T) {
	spec := RepresentationSpec{
		SourcePath:   "$.code",
		Alias:        "num",
		TargetPath:   "__derived:$.code#num",
		Transformer:  TransformerSpec{ID: TransformerRegexExtractInt, Params: json.RawMessage(`{"pattern":`)},
		Serializable: true,
	}
	cfg := GINConfig{
		representationSpecs:        map[string][]RepresentationSpec{"$.code": {spec}},
		representationTransformers: map[string][]registeredRepresentation{"$.code": {{RepresentationSpec: spec}}},
	}
	err := cfg.upgradeLegacyNumberParsers()
	if err == nil {
		t.Fatal("upgradeLegacyNumberParsers: err = nil, want a params decode error")
	}
	for _, want := range []string{"upgrade number parser", "$.code", `"num"`} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("err = %v, want it to hold %q", err, want)
		}
	}
	if got := string(cfg.representationSpecs["$.code"][0].Transformer.Params); got != `{"pattern":` {
		t.Fatalf("spec params changed to %s", got)
	}
}
