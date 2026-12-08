package gin

import (
	"math/rand/v2"
	"strings"
	"testing"
)

// This file uses only the public API and defines its own helpers, so the same
// file compiles unchanged against main for the A/B benchmark run (#113).

const (
	regexNumberBenchDocs = 10000
	regexNumberBenchRGs  = 100
)

// regexNumberBenchShapes are the capture shapes. Each shape goes in its own
// index: AddDocument rejects an index that mixes integers between 2^53 and
// 2^63 with integers at or above 2^63 or with fractions.
var regexNumberBenchShapes = []string{"int10", "int20_21", "ddd.dd", "0.d18"}

func regexNumberBenchDigits(r *rand.Rand, sb *strings.Builder, n int, leadNonZero bool) {
	for k := 0; k < n; k++ {
		if k == 0 && leadNonZero {
			sb.WriteByte(byte('1' + r.IntN(9)))
		} else {
			sb.WriteByte(byte('0' + r.IntN(10)))
		}
	}
}

// regexNumberBenchCaptures returns n captures of one shape. The seed is fixed,
// and the leading digit is never zero (except the "0." prefix of 0.d18).
func regexNumberBenchCaptures(shape string, n int) []string {
	idx := 0
	for i, name := range regexNumberBenchShapes {
		if name == shape {
			idx = i
		}
	}
	r := rand.New(rand.NewPCG(0x113, uint64(idx)))
	out := make([]string, n)
	for i := range out {
		var sb strings.Builder
		switch shape {
		case "int10":
			regexNumberBenchDigits(r, &sb, 1+r.IntN(10), true)
		case "int20_21":
			regexNumberBenchDigits(r, &sb, 20+r.IntN(2), true)
		case "ddd.dd":
			regexNumberBenchDigits(r, &sb, 3, true)
			sb.WriteByte('.')
			regexNumberBenchDigits(r, &sb, 2, false)
		case "0.d18":
			sb.WriteString("0.")
			regexNumberBenchDigits(r, &sb, 18, false)
		default:
			panic(shape)
		}
		out[i] = sb.String()
	}
	return out
}

// BenchmarkBuildRegexExtractInt measures one op = NewBuilder + 10,000
// AddDocument + Finalize of an index with one RegexExtractInt companion.
func BenchmarkBuildRegexExtractInt(b *testing.B) {
	cfg, err := NewConfig(WithRegexExtractIntTransformer("$.v", "num", `id-([0-9.]+)`, 1))
	if err != nil {
		b.Fatal(err)
	}
	for _, shape := range regexNumberBenchShapes {
		captures := regexNumberBenchCaptures(shape, regexNumberBenchDocs)
		docs := make([][]byte, len(captures))
		for i, capture := range captures {
			docs[i] = []byte(`{"v":"id-` + capture + `"}`)
		}
		b.Run(shape, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				builder, err := NewBuilder(cfg, regexNumberBenchRGs)
				if err != nil {
					b.Fatal(err)
				}
				for i, doc := range docs {
					if err := builder.AddDocument(DocID(i/(regexNumberBenchDocs/regexNumberBenchRGs)), doc); err != nil {
						b.Fatalf("AddDocument(%d): %v", i, err)
					}
				}
				builder.Finalize()
			}
		})
	}
}
