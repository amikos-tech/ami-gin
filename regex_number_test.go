package gin

import (
	"math"
	"strconv"
	"strings"
	"testing"
)

func TestParseRegexNumberGrammar(t *testing.T) {
	accepted := []struct {
		in   string
		want float64
	}{
		{"0", 0},
		{"007", 7},
		{"5.", 5},
		{".5", 0.5},
		{"-.5", -0.5},
		{"-5", -5},
		{"12.50", 12.5},
		{"123456", 123456},
		{"-0", math.Copysign(0, -1)},
		{"-0.0", math.Copysign(0, -1)},
	}
	for _, tc := range accepted {
		t.Run("accept/"+tc.in, func(t *testing.T) {
			got, ok := parseRegexNumber(tc.in)
			if !ok {
				t.Fatalf("parseRegexNumber(%q) ok = false, want true", tc.in)
			}
			if math.Float64bits(got) != math.Float64bits(tc.want) {
				t.Fatalf("parseRegexNumber(%q) = %v (bits %#x), want %v (bits %#x)",
					tc.in, got, math.Float64bits(got), tc.want, math.Float64bits(tc.want))
			}
		})
	}

	// A long fraction (#113): the pre-#113 parser gave NaN for about 309
	// fractional digits or more; the value must be the strconv one.
	t.Run("accept/long-fraction", func(t *testing.T) {
		in := "0." + strings.Repeat("1", 320)
		want, err := strconv.ParseFloat(in, 64)
		if err != nil {
			t.Fatalf("strconv.ParseFloat(%.30q) error = %v", in, err)
		}
		got, ok := parseRegexNumber(in)
		if !ok {
			t.Fatalf("parseRegexNumber(%.30q) ok = false, want true", in)
		}
		if math.IsNaN(got) || math.IsInf(got, 0) {
			t.Fatalf("parseRegexNumber(%.30q) = %v, want a finite value", in, got)
		}
		if math.Float64bits(got) != math.Float64bits(want) {
			t.Fatalf("parseRegexNumber(%.30q) = %v (bits %#x), want %v (bits %#x)",
				in, got, math.Float64bits(got), want, math.Float64bits(want))
		}
	})

	rejected := []string{
		"", "-", ".", "-.", "1.2.3", "..", "--5", "5-", "- 5",
		"+5", "1e3", "1E3", "1.5e3", "0x10", "0x1p4", "1_000",
		"Inf", "-Inf", "+Inf", "NaN", "nan", "infinity",
		" 5", "5 ", "5\n", "\t5",
		"٣", // ARABIC-INDIC DIGIT THREE: strconv would not take it either, the grammar must not
		"1٣",
		strings.Repeat("9", 400),        // overflow: ErrRange and +Inf
		"-" + strings.Repeat("9", 400),  // overflow, negative
		"1" + strings.Repeat("0", 400),  // overflow
		strings.Repeat("9", 400) + ".5", // overflow with a fraction
	}
	for _, in := range rejected {
		name := in
		if len(name) > 24 {
			name = name[:24] + "..."
		}
		t.Run("reject/"+name, func(t *testing.T) {
			got, ok := parseRegexNumber(in)
			// The grammar-valid inputs in this list must follow strconv: any
			// error or non-finite result means ok=false, and a nil error
			// means the strconv value.
			if isPlainDecimal(in) {
				want, err := strconv.ParseFloat(in, 64)
				wantOK := err == nil && !math.IsInf(want, 0) && !math.IsNaN(want)
				if ok != wantOK {
					t.Fatalf("parseRegexNumber(%.30q) ok = %v, want %v (strconv err = %v)", in, ok, wantOK, err)
				}
				if ok && math.Float64bits(got) != math.Float64bits(want) {
					t.Fatalf("parseRegexNumber(%.30q) = %v, want %v", in, got, want)
				}
				return
			}
			if ok {
				t.Fatalf("parseRegexNumber(%.30q) = %v, ok = true, want ok = false", in, got)
			}
		})
	}
}

// TestParseRegexNumberUnderflow: a value too small for float64 follows
// strconv. Any error means ok=false; a nil error gives the strconv bits.
func TestParseRegexNumberUnderflow(t *testing.T) {
	in := "0." + strings.Repeat("0", 400) + "1"
	want, err := strconv.ParseFloat(in, 64)
	got, ok := parseRegexNumber(in)
	if ok != (err == nil) {
		t.Fatalf("parseRegexNumber(underflow) ok = %v, strconv err = %v", ok, err)
	}
	if ok && math.Float64bits(got) != math.Float64bits(want) {
		t.Fatalf("parseRegexNumber(underflow) = %v, want %v", got, want)
	}
	t.Logf("strconv.ParseFloat(underflow) = %v, err = %v", want, err)
}

// isPlainDecimal reports whether s fits the documented grammar, so the
// grammar test can tell "rejected by the grammar" from "rejected by strconv".
func isPlainDecimal(s string) bool {
	s = strings.TrimPrefix(s, "-")
	dots, digits := 0, 0
	for i := 0; i < len(s); i++ {
		switch {
		case s[i] >= '0' && s[i] <= '9':
			digits++
		case s[i] == '.':
			dots++
		default:
			return false
		}
	}
	return dots <= 1 && digits > 0
}

// regexNumberBitsTable holds each input with the bits that strconv.ParseFloat
// gives. The literals were taken once from strconv on the development machine
// and are pasted here, so the arm64 run and the amd64 run assert the same
// constants. The rows marked "legacy diverges" are inputs where the parser of
// the old stored closure gave other bits on both arm64 and amd64 v1.
var regexNumberBitsTable = []struct {
	in   string
	bits uint64
}{
	{"12345678901234567", 0x4345ee2a2eb5a5c4},
	{"90071992547409931", 0x4374000000000001},     // 17 digits, legacy diverges
	{"1234567890123456789", 0x43b12210f47de981},   // 19 digits, legacy diverges
	{"9223372036854775807", 0x43e0000000000000},   // 19 digits, legacy diverges
	{"16729999680474996926", 0x43ed059cc23de38c},  // 20 digits (spike 010), legacy diverges
	{"123456789012345678901", 0x441ac53a7e04bcda}, // 21 digits
	{"420281821839401099298", 0x4436c894fa36e383}, // 21 digits (spike 009), legacy diverges
	{"9007199254740993", 0x4340000000000000},      // 2^53+1 rounds to 2^53
	{"1.141592653589793", 0x3ff243f6a8885a2f},     // 15-digit fraction, legacy diverges
	{"0.123456789012345678", 0x3fbf9add3746f65f},  // 18-digit fraction, legacy diverges
	{"1.14", 0x3ff23d70a3d70a3d},                  // legacy diverges
	{"1.36", 0x3ff5c28f5c28f5c3},                  // legacy diverges
	{"1.39", 0x3ff63d70a3d70a3d},                  // legacy diverges
	{"1.57", 0x3ff91eb851eb851f},                  // legacy diverges
	{"1.59", 0x3ff970a3d70a3d71},                  // legacy diverges
	{"-1.14", 0xbff23d70a3d70a3d},                 // sign
	{"123.456", 0x405edd2f1a9fbe77},
	{"-0", 0x8000000000000000},   // sign bit kept
	{"-0.0", 0x8000000000000000}, // sign bit kept
}

func TestParseRegexNumberBits(t *testing.T) {
	for _, tc := range regexNumberBitsTable {
		t.Run(tc.in, func(t *testing.T) {
			got, ok := parseRegexNumber(tc.in)
			if !ok {
				t.Fatalf("parseRegexNumber(%q) ok = false", tc.in)
			}
			if bits := math.Float64bits(got); bits != tc.bits {
				t.Fatalf("parseRegexNumber(%q) bits = %#x, want literal %#x", tc.in, bits, tc.bits)
			}
			ref, err := strconv.ParseFloat(tc.in, 64)
			if err != nil {
				t.Fatalf("strconv.ParseFloat(%q): %v", tc.in, err)
			}
			if bits := math.Float64bits(ref); bits != tc.bits {
				t.Fatalf("strconv.ParseFloat(%q) bits = %#x, table literal %#x is stale", tc.in, bits, tc.bits)
			}
		})
	}
}

func TestRegexExtractIntRejectsNarrowedGrammar(t *testing.T) {
	fn := RegexExtractInt(`x: (\S+)`, 1)
	for _, in := range []string{"x: 1e3", "x: +5", "x: Inf", "x: NaN", "x: 1E3", "x: 0x10", "x: 0x1p4", "x: 1_000", "x: -Inf"} {
		t.Run(in, func(t *testing.T) {
			if got, ok := fn(in); ok {
				t.Fatalf("RegexExtractInt(%q) = %v, ok = true, want ok = false", in, got)
			}
		})
	}
	for in, want := range map[string]float64{"x: 5": 5, "x: -5.5": -5.5, "x: 1.14": 1.14} {
		got, ok := fn(in)
		if !ok || got.(float64) != want {
			t.Fatalf("RegexExtractInt(%q) = %v, %v, want %v, true", in, got, ok, want)
		}
	}
}

// regexNumberParityIndex builds one index with one document per row group,
// where document i holds "id-"+raws[i], and a RegexExtractInt companion.
func regexNumberParityIndex(t *testing.T, pattern string, raws []string) *GINIndex {
	t.Helper()
	cfg, err := NewConfig(WithRegexExtractIntTransformer("$.v", "num", pattern, 1))
	if err != nil {
		t.Fatalf("NewConfig: %v", err)
	}
	builder := mustNewBuilder(t, cfg, len(raws))
	for rg, raw := range raws {
		if err := builder.AddDocument(DocID(rg), []byte(`{"v":"id-`+raw+`"}`)); err != nil {
			t.Fatalf("AddDocument(%d, %q): %v", rg, raw, err)
		}
	}
	return builder.Finalize()
}

// TestRegexExtractIntParity (D6): the exported function and the stored
// closure give the same value, so As(exported(raw)) and Normalized(raw) prune
// the same row groups on an in-memory and on a decoded index.
func TestRegexExtractIntParity(t *testing.T) {
	const pattern = `id-([0-9.]+)`
	exported := RegexExtractInt(pattern, 1)
	// AddDocument rejects an index that mixes integers between 2^53 and 2^63,
	// or at and above 2^63, with fractions, so each family has its own index.
	families := map[string][]string{
		"decimals": {"1.14", "0.123456789012345678", "1.36", "123.456", "6.5"},
		"integers": {"123456789012345678901", "420281821839401099298", "900000000000000000000", "555555555555555555555", "700000000000000000007"},
	}
	for name, raws := range families {
		t.Run(name, func(t *testing.T) {
			forEachVariant(t, func() *GINIndex { return regexNumberParityIndex(t, pattern, raws) }, func(t *testing.T, idx *GINIndex) {
				for rg, raw := range raws {
					value, ok := exported("id-" + raw)
					if !ok {
						t.Fatalf("exported(%q) ok = false", raw)
					}
					requireRows(t, idx, EQ("$.v", As("num", value)), []int{rg})
					requireRows(t, idx, EQ("$.v", Normalized("num", "id-"+raw)), []int{rg})
				}
			})
		})
	}

	t.Run("narrowed captures", func(t *testing.T) {
		raws := []string{"5", "6"}
		rejecting := RegexExtractInt(`id-(\S+)`, 1)
		cfg, err := NewConfig(WithRegexExtractIntTransformer("$.v", "num", `id-(\S+)`, 1))
		if err != nil {
			t.Fatalf("NewConfig: %v", err)
		}
		forEachVariant(t, func() *GINIndex {
			builder := mustNewBuilder(t, cfg, len(raws))
			for rg, raw := range raws {
				if err := builder.AddDocument(DocID(rg), []byte(`{"v":"id-`+raw+`"}`)); err != nil {
					t.Fatalf("AddDocument: %v", err)
				}
			}
			return builder.Finalize()
		}, func(t *testing.T, idx *GINIndex) {
			for _, raw := range []string{"1e3", "+5", "Inf", "NaN"} {
				if got, ok := rejecting("id-" + raw); ok {
					t.Fatalf("exported(%q) = %v, want ok = false", raw, got)
				}
				requireRows(t, idx, EQ("$.v", Normalized("num", "id-"+raw)), []int{0, 1})
			}
		})
	})
}

// TestRegexExtractIntAsLiteralKeepsRowGroup (#113): a RegexExtractInt
// companion over the capture "1.14" stores the strconv value, so EQ with the
// Go literal As("num", 1.14) keeps the row group that holds the document, in
// memory and after Encode/Decode. The control As("num", 1.15) prunes it.
func TestRegexExtractIntAsLiteralKeepsRowGroup(t *testing.T) {
	raws := []string{"1.14", "2.5"}
	built := regexNumberParityIndex(t, `id-([0-9.]+)`, raws)

	encoded, err := Encode(built)
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	decoded, err := Decode(encoded)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if degraded := decoded.DegradedCompanions(); len(degraded) != 0 {
		t.Fatalf("decoded DegradedCompanions() = %+v, want none", degraded)
	}

	for name, idx := range map[string]*GINIndex{"built": built, "decoded": decoded} {
		t.Run(name, func(t *testing.T) {
			requireRows(t, idx, EQ("$.v", As("num", 1.14)), []int{0})
			// Control: a value that no document holds prunes row group 0.
			requireRows(t, idx, EQ("$.v", As("num", 1.15)), []int{})
		})
	}
}
