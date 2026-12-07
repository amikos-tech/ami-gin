package gin

import (
	"errors"
	"math"
	"strconv"
	"testing"
)

// legacyParseFloatSimple is a verbatim copy of the number parser that the
// stored RegexExtractInt closure used before #113. It is kept only here, to
// show that the D5 table inputs still tell the two parsers apart and to
// benchmark the new helper against it. It is not correctly rounded, and the
// compiler may fuse its multiply-add on some CPUs (arm64), so its result
// depends on the CPU.
func legacyParseFloatSimple(s string) (float64, error) {
	var negative bool
	if len(s) > 0 && s[0] == '-' {
		negative = true
		s = s[1:]
	}
	var intPart, fracPart float64
	var fracDiv float64 = 1
	digits := 0
	seenDot := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '.' {
			if seenDot {
				return 0, errors.New("invalid number")
			}
			seenDot = true
			continue
		}
		if c < '0' || c > '9' {
			return 0, errors.New("invalid number")
		}
		digits++
		if seenDot {
			fracPart = fracPart*10 + float64(c-'0')
			fracDiv *= 10
		} else {
			intPart = intPart*10 + float64(c-'0')
		}
	}
	if digits == 0 {
		return 0, errors.New("invalid number")
	}
	result := intPart + fracPart/fracDiv
	if negative {
		result = -result
	}
	return result, nil
}

// TestLegacyParserStillDivergesFromStrconv is the vacuity guard of
// TestParseRegexNumberBits: these inputs gave other bits than strconv with the
// legacy parser on both arm64 and amd64 v1. If they stop diverging on the
// current architecture, the table cannot prove that the new parser differs
// from the old one.
func TestLegacyParserStillDivergesFromStrconv(t *testing.T) {
	for _, in := range []string{
		"1.14", "1.36", "1.39", "1.57", "1.59",
		"0.123456789012345678", "1.141592653589793",
		"90071992547409931", "1234567890123456789", "9223372036854775807",
		"16729999680474996926", "420281821839401099298",
	} {
		legacy, err := legacyParseFloatSimple(in)
		if err != nil {
			t.Fatalf("legacyParseFloatSimple(%q): %v", in, err)
		}
		want, err := strconv.ParseFloat(in, 64)
		if err != nil {
			t.Fatalf("strconv.ParseFloat(%q): %v", in, err)
		}
		if math.Float64bits(legacy) == math.Float64bits(want) {
			t.Errorf("legacyParseFloatSimple(%q) = strconv bits %#x: the guard input no longer diverges", in, math.Float64bits(want))
		}
	}
}

var regexNumberBenchSink float64

// BenchmarkParseRegexNumber compares the helper (new-) with the legacy parser
// (old-). One op parses 10,000 captures of one shape.
func BenchmarkParseRegexNumber(b *testing.B) {
	for _, shape := range regexNumberBenchShapes {
		captures := regexNumberBenchCaptures(shape, regexNumberBenchDocs)
		b.Run("old-"+shape, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				for _, s := range captures {
					f, err := legacyParseFloatSimple(s)
					if err != nil {
						b.Fatal(err)
					}
					regexNumberBenchSink += f
				}
			}
		})
		b.Run("new-"+shape, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				for _, s := range captures {
					f, ok := parseRegexNumber(s)
					if !ok {
						b.Fatal("parseRegexNumber rejected a capture")
					}
					regexNumberBenchSink += f
				}
			}
		})
	}
}
