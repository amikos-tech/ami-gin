package gin

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"unicode"
)

// Goldens in testdata/regex-unicode (see its README.md).
var (
	regexUnicodeLegacyRegexGoldens = []string{
		filepath.Join("testdata", "regex-unicode", "legacy-regex-go1.26.9.gin"),
		filepath.Join("testdata", "regex-unicode", "legacy-regex-go1.27.3.gin"),
	}
	regexUnicodeLegacySafeGolden   = filepath.Join("testdata", "regex-unicode", "legacy-safe-go1.26.9.gin")
	regexUnicodeLegacyGarayGolden  = filepath.Join("testdata", "regex-unicode", "legacy-garay-go1.27.3.gin")
	regexUnicodeFrozenGarayGolden  = filepath.Join("testdata", "regex-unicode", "frozen-garay-go1.27.3.gin")
	regexUnicodeGarayPattern       = `(\p{Garay}+)`
	regexUnicodeSafeNumParamsBytes = `{"pattern":"order-(\\d+)","group":1}`
)

func TestRegexUnicodeLegacyRegexGoldens(t *testing.T) {
	all := []int{0, 1, 2, 3}
	for _, path := range regexUnicodeLegacyRegexGoldens {
		idx := mustDecodeRegexUnicode(t, readTestFile(t, path))
		// The goldens predate #113: their numeric companions carry no
		// number_parser marker, so $.code#num is degraded too. The list is
		// sorted by source path, then alias.
		requireRegexUnicodeDegraded(t, idx, map[string]DegradeReason{
			"$.code#num":   DegradeReasonLegacyNumberParser,
			"$.name#upper": DegradeReasonLegacyUnfrozenRegex,
			"$.ref#n2":     DegradeReasonLegacyUnfrozenRegex,
		})
		got := idx.DegradedCompanions()
		if got[0].Alias != "num" || got[1].Alias != "upper" || got[2].Alias != "n2" {
			t.Fatalf("%s: DegradedCompanions order %+v", path, got)
		}
		// n2 is degraded for both causes: one entry, the #115 reason, both
		// causes in Detail.
		if !strings.Contains(got[2].Detail, "Unicode tables") || !strings.Contains(got[2].Detail, "pre-#113") {
			t.Fatalf("%s: n2 detail %q must name both causes", path, got[2].Detail)
		}
		for _, query := range regexUnicodeQueries() {
			if len(query.predicates) > 1 {
				continue
			}
			if rows := idx.Evaluate(query.predicates).ToSlice(); !reflect.DeepEqual(rows, all) {
				t.Errorf("%s: %s = %v, want every row group", path, query.name, rows)
			}
		}
		requireRows(t, idx, EQ("$.code", As("num", float64(7))), all)
		if rows := idx.Evaluate([]Predicate{EQ("$.name", Normalized("upper", "ABCꟜ")), EQ("$.status", "error")}).ToSlice(); !reflect.DeepEqual(rows, []int{0, 2}) {
			t.Errorf("%s: upper AND status error = %v, want [0 2]", path, rows)
		}
	}
}

func TestRegexUnicodeLegacySafeGolden(t *testing.T) {
	golden := readTestFile(t, regexUnicodeLegacySafeGolden)
	idx := mustDecodeRegexUnicode(t, golden)
	configParams, repParams := regexUnicodeSectionParams(t, idx, "num")
	if string(configParams) != regexUnicodeSafeNumParamsBytes || string(repParams) != regexUnicodeSafeNumParamsBytes {
		t.Fatalf("stored params: config %s, representation %s", configParams, repParams)
	}
	// The golden predates #113: its numeric companion has no number_parser
	// marker, so it returns every row group until the index is rebuilt.
	requireRegexUnicodeDegraded(t, idx, map[string]DegradeReason{"$.code#num": DegradeReasonLegacyNumberParser})
	requireRows(t, idx, EQ("$.code", As("num", float64(7))), []int{0, 1, 2, 3})
	if unicode.Version != regexUnicodeV15 {
		t.Logf("byte identity is checked on 15.0.0 only (running %s)", unicode.Version)
		return
	}
	// The legacy bytes are kept exactly through Decode and Encode.
	if data := mustEncodeUncompressed(t, idx); !bytes.Equal(data, golden) {
		t.Fatalf("Decode -> Encode is %d bytes, golden %d: legacy bytes must be kept", len(data), len(golden))
	}
	// The current builder writes the same index with the marker as its only
	// difference, and the companion is healthy.
	cfg, err := NewConfig(WithRegexExtractIntTransformer("$.code", "num", regexUnicodeCodePattern, 1, WithTransformerFailureMode(IngestFailureSoft)))
	if err != nil {
		t.Fatal(err)
	}
	current := mustDecodeRegexUnicode(t, mustEncodeUncompressed(t, buildRegexUnicodeIndex(t, cfg)))
	if got := current.DegradedCompanions(); len(got) != 0 {
		t.Fatalf("current builder: DegradedCompanions = %+v, want none", got)
	}
	currentConfig, currentRep := regexUnicodeSectionParams(t, current, "num")
	wantParams := strings.TrimSuffix(regexUnicodeSafeNumParamsBytes, "}") + `,"number_parser":"strict_decimal_v1"}`
	if string(currentConfig) != wantParams || string(currentRep) != wantParams {
		t.Fatalf("current params: config %s, representation %s, want legacy bytes plus the marker %s", currentConfig, currentRep, wantParams)
	}
	requireRows(t, current, EQ("$.code", As("num", float64(7))), []int{0, 3})
}

func TestRegexUnicodeLegacyGarayGolden(t *testing.T) {
	idx := mustDecodeRegexUnicode(t, readTestFile(t, regexUnicodeLegacyGarayGolden))
	var reason DegradeReason
	switch unicode.Version {
	case regexUnicodeV15:
		reason = DegradeReasonRegexCompileFailed
	case regexUnicodeV17:
		reason = DegradeReasonLegacyUnfrozenRegex
	default:
		t.Fatalf("unicode.Version %s has no literal expectation", unicode.Version)
	}
	requireRegexUnicodeDegraded(t, idx, map[string]DegradeReason{"$.name#garay": reason})
	requireRows(t, idx, EQ("$.name", As("garay", "\U00010D4A\U00010D4B")), []int{0, 1, 2})
	requireRows(t, idx, EQ("$.name", Normalized("garay", "x\U00010D4Cy")), []int{0, 1, 2})
}

func TestRegexUnicodeFrozenGarayGolden(t *testing.T) {
	golden := readTestFile(t, regexUnicodeFrozenGarayGolden)
	idx := mustDecodeRegexUnicode(t, golden)
	if got := idx.DegradedCompanions(); len(got) != 0 {
		t.Fatalf("DegradedCompanions = %+v, want none", got)
	}
	requireRows(t, idx, EQ("$.name", As("garay", "\U00010D4A\U00010D4B")), []int{0})
	requireRows(t, idx, EQ("$.name", Normalized("garay", "x\U00010D4Cy")), []int{2})

	configParams, repParams := regexUnicodeSectionParams(t, idx, "garay")
	wire, marked, err := decodeRegexWireParams(configParams)
	if err != nil || !marked || wire.SourcePattern != regexUnicodeGarayPattern || wire.FrozenUnicode != regexUnicodeV17 {
		t.Fatalf("stored params %s: marked %v err %v", configParams, marked, err)
	}
	reencoded := mustEncodeUncompressed(t, idx)
	if !bytes.Equal(reencoded, golden) {
		t.Fatalf("Decode -> Encode is %d bytes, golden %d: not byte-identical", len(reencoded), len(golden))
	}
	again := mustDecodeRegexUnicode(t, reencoded)
	againConfig, againRep := regexUnicodeSectionParams(t, again, "garay")
	if !bytes.Equal(againConfig, configParams) || !bytes.Equal(againRep, repParams) {
		t.Fatalf("params changed on re-encode: %s / %s", againConfig, againRep)
	}
	if !json.Valid(configParams) {
		t.Fatalf("params are not valid JSON: %s", configParams)
	}
}
