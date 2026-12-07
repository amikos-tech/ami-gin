package gin

import (
	"bytes"
	"encoding/json"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/pkg/errors"
)

// The number_parser marker (#113): a RegexExtractInt spec that the builder
// writes carries number_parser=strict_decimal_v1. A stored spec without it
// holds numbers from the old parser, and its companion returns every row
// group.

const (
	regexNumberMarkerStrict = `"number_parser":"strict_decimal_v1"`
	regexNumberMarkerNumber = `{"pattern":"order-(\\d+)","group":1,` + regexNumberMarkerStrict + `}`
)

// regexNumberMarkerSections names the two Decode paths: the spec in the
// config section (and the representation section), or in the representation
// section only.
const (
	regexNumberMarkerConfigBacked = "config-backed"
	regexNumberMarkerRepOnly      = "representation-only"
	regexNumberMarkerAlias        = "num"
)

var regexNumberMarkerSections = []string{regexNumberMarkerConfigBacked, regexNumberMarkerRepOnly}

// regexNumberMarkerDecode encodes the fixture docs with spec registered raw
// and decodes the result. For "representation-only" the encoded config no
// longer lists the spec.
func regexNumberMarkerDecode(t *testing.T, section string, spec regexUnicodeRawSpec) (*GINIndex, error) {
	t.Helper()
	if section == regexNumberMarkerConfigBacked {
		return Decode(regexUnicodeRawIndex(t, spec))
	}
	idx := buildRegexUnicodeLegacyIndex(t, regexUnicodeRawConfig(t, spec))
	other := regexUnicodeRawConfig(t)
	idx.Config = &other
	return Decode(mustEncodeUncompressed(t, idx))
}

func regexNumberMarkerSpec(params string) regexUnicodeRawSpec {
	return regexUnicodeRawSpec{"$.code", "num", TransformerRegexExtractInt, params}
}

func TestRegexNumberMarkerRegistrationBytes(t *testing.T) {
	cfg, err := NewConfig(WithRegexExtractIntTransformer("$.code", "num", `order-(\d+)`, 1, WithTransformerFailureMode(IngestFailureSoft)))
	if err != nil {
		t.Fatal(err)
	}
	if got := string(regexUnicodeStoredParams(t, &cfg, "$.code", "num")); got != regexNumberMarkerNumber {
		t.Fatalf("config params = %s, want %s", got, regexNumberMarkerNumber)
	}
	idx := mustDecodeRegexUnicode(t, mustEncodeUncompressed(t, buildRegexUnicodeIndex(t, cfg)))
	configParams, repParams := regexUnicodeSectionParams(t, idx, "num")
	if string(configParams) != regexNumberMarkerNumber || string(repParams) != regexNumberMarkerNumber {
		t.Fatalf("encoded params: config %s, representation %s, want %s", configParams, repParams, regexNumberMarkerNumber)
	}

	// A frozen numeric pattern stores the frozen fields and the marker.
	frozen, err := NewConfig(WithRegexExtractIntTransformer("$.ref", "n2", regexUnicodeRefPattern, 1))
	if err != nil {
		t.Fatal(err)
	}
	wire, marked, err := decodeRegexWireParams(regexUnicodeStoredParams(t, &frozen, "$.ref", "n2"))
	if err != nil || !marked {
		t.Fatalf("frozen numeric params: marked %v err %v", marked, err)
	}
	if wire.SourcePattern != regexUnicodeRefPattern || wire.FrozenUnicode == "" || wire.NumberParser != regexNumberParserStrict || wire.Group != 1 {
		t.Fatalf("frozen numeric params %+v: want source_pattern, frozen_unicode and number_parser", wire)
	}

	// RegexExtract (string) specs never carry the marker.
	str, err := NewConfig(
		WithRegexExtractTransformer("$.code", "plain", `order-(\d+)`, 1),
		WithRegexExtractTransformer("$.name", "upper", regexUnicodeUpperPattern, 1),
	)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ path, alias string }{{"$.code", "plain"}, {"$.name", "upper"}} {
		if got := regexUnicodeStoredParams(t, &str, tc.path, tc.alias); bytes.Contains(got, []byte("number_parser")) {
			t.Fatalf("string spec %s params %s hold number_parser", tc.alias, got)
		}
	}

	// A custom function is not serializable and gets no marker.
	custom, err := NewConfig(WithCustomTransformer("$.code", "custom", RegexExtractInt(`order-(\d+)`, 1)))
	if err != nil {
		t.Fatal(err)
	}
	for _, registered := range custom.representations("$.code") {
		if registered.Transformer.Params != nil {
			t.Fatalf("custom transformer params = %s, want none", registered.Transformer.Params)
		}
	}
}

func TestRegexNumberMarkerRejectsReservedKeys(t *testing.T) {
	for _, id := range []TransformerID{TransformerRegexExtract, TransformerRegexExtractInt} {
		for _, params := range []string{
			`{"pattern":"x","group":0,"number_parser":"strict_decimal_v1"}`,
			`{"pattern":"x","group":0,"NUMBER_PARSER":"strict_decimal_v1"}`,
			`{"pattern":"x","group":0,"Number_Parser":"other"}`,
			`{"pattern":"x","group":0,"number_parser":null}`,
			`{"pattern":"x","group":0,"number_parser":""}`,
			`{"pattern":"x","group":0,"number_parser":1}`,
			`{"pattern":"x","group":0,"number_parser":"a","number_parser":"a"}`,
		} {
			_, err := NewConfig(WithRegisteredTransformer("$.name", "a", id, []byte(params)))
			if err == nil || !strings.Contains(err.Error(), "builder owns") || !strings.Contains(err.Error(), regexParamNumberParser) {
				t.Errorf("id %d params %s: err = %v, want a reserved key error that names %s", id, params, err, regexParamNumberParser)
			}
		}
	}
}

func TestRegexNumberMarkerDecodeRules(t *testing.T) {
	for _, section := range regexNumberMarkerSections {
		t.Run(section, func(t *testing.T) {
			// Healthy: the known marker value.
			idx, err := regexNumberMarkerDecode(t, section, regexNumberMarkerSpec(regexNumberMarkerNumber))
			if err != nil {
				t.Fatalf("marked spec: Decode: %v", err)
			}
			if got := idx.DegradedCompanions(); len(got) != 0 {
				t.Fatalf("marked spec: DegradedCompanions = %+v, want none", got)
			}
			requireRows(t, idx, EQ("$.code", As("num", float64(8))), []int{1})

			// Legacy: no marker.
			idx, err = regexNumberMarkerDecode(t, section, regexUnicodeUnmarkedNum)
			if err != nil {
				t.Fatalf("unmarked spec: Decode: %v", err)
			}
			requireRegexUnicodeDegraded(t, idx, map[string]DegradeReason{"$.code#num": DegradeReasonLegacyNumberParser})

			// Unknown value: fail open, Decode succeeds, Detail names the value.
			idx, err = regexNumberMarkerDecode(t, section, regexNumberMarkerSpec(`{"pattern":"order-(\\d+)","group":1,"number_parser":"strict_decimal_v9"}`))
			if err != nil {
				t.Fatalf("unknown marker: Decode: %v", err)
			}
			requireRegexUnicodeDegraded(t, idx, map[string]DegradeReason{"$.code#num": DegradeReasonLegacyNumberParser})
			if detail := idx.DegradedCompanions()[0].Detail; !strings.Contains(detail, "strict_decimal_v9") {
				t.Fatalf("unknown marker detail %q does not name the value", detail)
			}
			requireRows(t, idx, EQ("$.code", As("num", float64(8))), []int{0, 1, 2, 3})

			// Invalid: each of these fails Decode with ErrInvalidFormat, and
			// the error names the cause.
			for _, tc := range []struct {
				spec regexUnicodeRawSpec
				msg  string
			}{
				{regexNumberMarkerSpec(`{"pattern":"order-(\\d+)","group":1,"number_parser":1}`), "unmarshal regex params"},
				{regexNumberMarkerSpec(`{"pattern":"order-(\\d+)","group":1,"number_parser":null}`), "non-empty string"},
				{regexNumberMarkerSpec(`{"pattern":"order-(\\d+)","group":1,"number_parser":""}`), "non-empty string"},
				{regexNumberMarkerSpec(`{"pattern":"order-(\\d+)","group":1,"number_parser":{"a":1}}`), "unmarshal regex params"},
				{regexNumberMarkerSpec(`{"pattern":"order-(\\d+)","group":1,"number_parser":"strict_decimal_v1","number_parser":"strict_decimal_v1"}`), "more than once"},
				{regexNumberMarkerSpec(`{"pattern":"order-(\\d+)","group":1,"number_parser":"strict_decimal_v1","NUMBER_PARSER":"strict_decimal_v1"}`), "more than once"},
				{regexNumberMarkerSpec(`{"pattern":"order-(\\d+)","group":1,"NUMBER_PARSER":"strict_decimal_v1"}`), "different spelling"},
				{regexNumberMarkerSpec(`{"pattern":"order-(\\d+)","group":1,"Number_Parser":"strict_decimal_v1"}`), "different spelling"},
				{regexUnicodeRawSpec{"$.name", "up", TransformerRegexExtract, `{"pattern":"([A-Z]+)","group":1,` + regexNumberMarkerStrict + `}`}, "regex_extract_int spec only"},
				{regexUnicodeRawSpec{"$.name", "up", TransformerRegexExtract, `{"pattern":"([A-Z]+)","group":1,"number_parser":"anything"}`}, "regex_extract_int spec only"},
			} {
				_, err := regexNumberMarkerDecode(t, section, tc.spec)
				if !errors.Is(err, ErrInvalidFormat) || !strings.Contains(err.Error(), tc.msg) {
					t.Errorf("params %s id %d: Decode err = %v, want ErrInvalidFormat naming %q", tc.spec.params, tc.spec.id, err, tc.msg)
				}
			}
		})
	}
}

func TestRegexNumberMarkerSectionsMustAgree(t *testing.T) {
	idx := buildRegexUnicodeLegacyIndex(t, regexUnicodeRawConfig(t, regexNumberMarkerSpec(regexNumberMarkerNumber)))
	found := false
	for i := range idx.representations {
		if idx.representations[i].Alias == regexNumberMarkerAlias {
			idx.representations[i].Transformer.Params = json.RawMessage(regexUnicodeUnmarkedNum.params)
			found = true
		}
	}
	if !found {
		t.Fatal("setup: no num representation")
	}
	if _, err := Decode(mustEncodeUncompressed(t, idx)); !errors.Is(err, ErrInvalidFormat) {
		t.Fatalf("Decode err = %v, want ErrInvalidFormat for a marker that differs between sections", err)
	}

	// The wire comparison names the field.
	err := regexWireParamsAgree(json.RawMessage(regexNumberMarkerNumber), json.RawMessage(regexUnicodeUnmarkedNum.params))
	if err == nil || !strings.Contains(err.Error(), regexParamNumberParser) {
		t.Fatalf("regexWireParamsAgree err = %v, want it to name %s", err, regexParamNumberParser)
	}
}

func TestRegexNumberMarkerDegradesLegacy(t *testing.T) {
	safeUpper := regexUnicodeRawSpec{"$.name", "upper", TransformerRegexExtract, `{"pattern":"([A-Z]+)","group":1}`}
	for _, section := range regexNumberMarkerSections {
		t.Run(section, func(t *testing.T) {
			var idx *GINIndex
			var data []byte
			if section == regexNumberMarkerConfigBacked {
				data = regexUnicodeRawIndex(t, regexUnicodeUnmarkedNum, safeUpper)
				idx = mustDecodeRegexUnicode(t, data)
			} else {
				built := buildRegexUnicodeLegacyIndex(t, regexUnicodeRawConfig(t, regexUnicodeUnmarkedNum, safeUpper))
				other := regexUnicodeRawConfig(t, safeUpper)
				built.Config = &other
				data = mustEncodeUncompressed(t, built)
				idx = mustDecodeRegexUnicode(t, data)
			}
			requireRegexUnicodeDegraded(t, idx, map[string]DegradeReason{"$.code#num": DegradeReasonLegacyNumberParser})

			all := []int{0, 1, 2, 3}
			numeric := map[string]Predicate{
				"EQ":        EQ("$.code", As("num", float64(7))),
				"NE":        NE("$.code", As("num", float64(7))),
				"GT":        GT("$.code", As("num", float64(7))),
				"GTE":       GTE("$.code", As("num", float64(100))),
				"LT":        LT("$.code", As("num", float64(0))),
				"LTE":       LTE("$.code", As("num", float64(0))),
				"IN":        IN("$.code", As("num", float64(7))),
				"NIN":       NIN("$.code", As("num", float64(7))),
				"IsNull":    {Path: "$.code", Operator: OpIsNull, Value: As("num", nil)},
				"Normalize": EQ("$.code", Normalized("num", "order-7")),
			}
			for label, predicate := range numeric {
				if got := idx.Evaluate([]Predicate{predicate}).ToSlice(); !reflect.DeepEqual(got, all) {
					t.Errorf("%s on the degraded companion = %v, want every row group", label, got)
				}
			}
			// Other predicates still prune, also in the same Evaluate call.
			requireRows(t, idx, EQ("$.status", "error"), []int{0, 2})
			got := idx.Evaluate([]Predicate{EQ("$.code", As("num", float64(7))), EQ("$.status", "error")}).ToSlice()
			if !reflect.DeepEqual(got, []int{0, 2}) {
				t.Fatalf("degraded AND status error = %v, want [0 2]", got)
			}

			// The companion keeps its compiled function: it is not a placeholder.
			if section == regexNumberMarkerConfigBacked {
				registered := idx.Config.representations("$.code")
				if len(registered) != 1 || registered[0].degraded == nil || registered[0].degraded.placeholder {
					t.Fatalf("registered = %+v, want one degraded non-placeholder companion", registered)
				}
				if value, ok := registered[0].FieldTransformer("order-7"); !ok || value != float64(7) {
					t.Fatalf("kept function(order-7) = %v, %v, want 7, true", value, ok)
				}
			}

			// The stored bytes are unchanged through Decode and Encode.
			again := mustDecodeRegexUnicode(t, mustEncodeUncompressed(t, idx))
			for _, representation := range again.representations {
				if representation.Alias == regexNumberMarkerAlias && string(representation.Transformer.Params) != regexUnicodeUnmarkedNum.params {
					t.Fatalf("representation params changed: %s, want %s", representation.Transformer.Params, regexUnicodeUnmarkedNum.params)
				}
			}
			if section == regexNumberMarkerConfigBacked {
				configParams, _ := regexUnicodeSectionParams(t, again, "num")
				if string(configParams) != regexUnicodeUnmarkedNum.params {
					t.Fatalf("config params changed: %s, want %s", configParams, regexUnicodeUnmarkedNum.params)
				}
			}
		})
	}
}

// TestRegexNumberMarkerCombinesWithRegexReasons: an unmarked numeric spec that
// also has one of the four #115 reasons is one entry with the #115 reason, and
// its Detail also names the number-parser cause. This holds for the early
// return of a compile failure or timeout, too.
func TestRegexNumberMarkerCombinesWithRegexReasons(t *testing.T) {
	requireCombined := func(t *testing.T, idx *GINIndex, want DegradeReason) {
		t.Helper()
		got := idx.DegradedCompanions()
		if len(got) != 1 {
			t.Fatalf("DegradedCompanions = %+v, want one entry", got)
		}
		if got[0].Reason != want {
			t.Fatalf("Reason = %s, want %s", got[0].Reason, want)
		}
		if !strings.Contains(got[0].Detail, "pre-#113") || !strings.Contains(got[0].Detail, "; ") {
			t.Fatalf("Detail %q does not name the number-parser cause", got[0].Detail)
		}
		if strings.HasPrefix(got[0].Detail, "stored numbers come from") {
			t.Fatalf("Detail %q must start with the %s detail", got[0].Detail, want)
		}
	}

	t.Run("legacy_unfrozen_regex", func(t *testing.T) {
		idx := mustDecodeRegexUnicode(t, regexUnicodeRawIndex(t, regexUnicodeLegacyN2))
		requireCombined(t, idx, DegradeReasonLegacyUnfrozenRegex)
	})

	t.Run("regex_compile_failed", func(t *testing.T) {
		spec := regexUnicodeRawSpec{"$.code", "num", TransformerRegexExtractInt, `{"pattern":"[invalid","group":0}`}
		idx := mustDecodeRegexUnicode(t, regexUnicodeRawIndex(t, spec))
		requireCombined(t, idx, DegradeReasonRegexCompileFailed)
		registered := idx.Config.representations("$.code")
		if len(registered) != 1 || registered[0].degraded == nil || !registered[0].degraded.placeholder {
			t.Fatalf("registered = %+v, want a placeholder", registered)
		}
	})

	t.Run("regex_compile_timeout", func(t *testing.T) {
		data := regexUnicodeRawIndex(t, regexUnicodeUnmarkedNum)
		release := make(chan struct{})
		restore := stubRegexCompile(t, 20*time.Millisecond, func(pattern string) (*regexp.Regexp, error) {
			<-release
			return regexp.Compile(pattern)
		})
		idx := mustDecodeRegexUnicode(t, data)
		close(release)
		restore()
		requireCombined(t, idx, DegradeReasonRegexCompileTimeout)
	})

	t.Run("unverified_frozen_regex", func(t *testing.T) {
		spec := regexUnicodeRawSpec{"$.code", "num", TransformerRegexExtractInt,
			`{"pattern":"(\\p{Lu}+)","group":1,"source_pattern":"(\\p{Lu}+)","frozen_unicode":"17.0.0"}`}
		idx := mustDecodeRegexUnicode(t, regexUnicodeRawIndex(t, spec))
		requireCombined(t, idx, DegradeReasonUnverifiedFrozenRegex)
	})

	// A marked numeric spec with a #115 reason keeps its detail unchanged.
	t.Run("marked keeps the plain detail", func(t *testing.T) {
		spec := regexUnicodeRawSpec{"$.ref", "n2", TransformerRegexExtractInt, `{"pattern":"(\\d+)\\p{Lu}","group":1,` + regexNumberMarkerStrict + `}`}
		idx := mustDecodeRegexUnicode(t, regexUnicodeRawIndex(t, spec))
		got := idx.DegradedCompanions()
		if len(got) != 1 || got[0].Reason != DegradeReasonLegacyUnfrozenRegex || strings.Contains(got[0].Detail, "pre-#113") {
			t.Fatalf("DegradedCompanions = %+v, want legacy_unfrozen_regex without the number-parser cause", got)
		}
	})
}

// TestRegexNumberMarkerSurvivesRoundTrip: a builder-created index holds the
// marker in both sections, and Decode and Encode keep it.
func TestRegexNumberMarkerSurvivesRoundTrip(t *testing.T) {
	built := buildRegexUnicodeIndex(t, regexUnicodeConfig(t))
	if got := built.DegradedCompanions(); got != nil {
		t.Fatalf("built DegradedCompanions = %+v, want nil", got)
	}
	data := mustEncodeUncompressed(t, built)
	decoded := mustDecodeRegexUnicode(t, data)
	if got := decoded.DegradedCompanions(); got != nil {
		t.Fatalf("decoded DegradedCompanions = %+v, want nil", got)
	}
	for _, alias := range []string{"num", "n2"} {
		configParams, repParams := regexUnicodeSectionParams(t, decoded, alias)
		for _, params := range []json.RawMessage{configParams, repParams} {
			wire, _, err := decodeRegexWireParams(params)
			if err != nil || wire.NumberParser != regexNumberParserStrict {
				t.Fatalf("%s params %s: number_parser = %q err %v", alias, params, wire.NumberParser, err)
			}
		}
	}
	if again := mustEncodeUncompressed(t, decoded); !bytes.Equal(again, data) {
		t.Fatalf("Decode -> Encode changed the bytes: %d -> %d", len(data), len(again))
	}
	requireRows(t, decoded, EQ("$.code", As("num", float64(7))), []int{0, 3})
	requireRows(t, decoded, EQ("$.code", Normalized("num", "order-8")), []int{1})
}
