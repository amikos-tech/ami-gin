package gin

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
)

// Tests for the Encode limits of #125: writeTrigramIndexes writes N, the
// padding length and each gram length in one byte, so Encode must refuse
// values that do not fit.

// tpelIndex returns a builder index whose "$.s" trigram index is ti, and the
// path ID of "$.s".
func tpelIndex(t *testing.T, ti *TrigramIndex) (*GINIndex, uint16) {
	t.Helper()
	idx := buildTrigramUnicodeIndex(t, DefaultConfig(), tmlDocs)
	pathID := requirePathID(t, idx, "$.s")
	idx.TrigramIndexes[pathID] = ti
	return idx, pathID
}

// tpelNew makes a trigram index for len(tmlDocs) row groups, which is what
// Decode reads each bitmap with.
func tpelNew(t *testing.T, opts ...NGramOption) *TrigramIndex {
	t.Helper()
	ti, err := NewTrigramIndex(len(tmlDocs), opts...)
	if err != nil {
		t.Fatalf("NewTrigramIndex: %v", err)
	}
	return ti
}

func TestTrigramPaddingEncodeAcceptsLimits(t *testing.T) {
	tests := []struct {
		name    string
		n       int
		padding string
		values  []string
	}{
		{"N=255", 255, "", []string{strings.Repeat("a", 255)}},
		{"padding 255 bytes", 2, strings.Repeat("a", 255), []string{"bcd"}},
		{"gram 255 bytes", 85, "", []string{strings.Repeat("日", 85)}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ti := tpelNew(t, WithN(tc.n), WithPadding(tc.padding))
			for i, v := range tc.values {
				ti.Add(v, i)
			}
			if len(ti.Trigrams) == 0 {
				t.Fatal("fixture stored no grams")
			}
			idx, pathID := tpelIndex(t, ti)

			decoded := mustRoundTripIndex(t, idx)
			got := decoded.TrigramIndexes[pathID]
			if got == nil {
				t.Fatal("decoded index lost the trigram index")
			}
			if got.N != ti.N || got.Padding != ti.Padding || got.NumRGs != ti.NumRGs {
				t.Errorf("decoded N=%d padding len=%d NumRGs=%d, want N=%d padding len=%d NumRGs=%d",
					got.N, len(got.Padding), got.NumRGs, ti.N, len(ti.Padding), ti.NumRGs)
			}
			if !reflect.DeepEqual(tmaGrams(got), tmaGrams(ti)) {
				t.Errorf("decoded grams differ from the encoded grams")
			}
		})
	}
}

func TestTrigramPaddingEncodeRejectsOverLimit(t *testing.T) {
	tests := []struct {
		name  string
		build func(t *testing.T) *TrigramIndex
		want  string // text that the message must contain
		leak  string // text that the message must not contain
	}{
		{"N=256", func(t *testing.T) *TrigramIndex { return tpelNew(t, WithN(256)) }, "N=256", ""},
		{"padding 256 bytes", func(t *testing.T) *TrigramIndex {
			return tpelNew(t, WithN(2), WithPadding(strings.Repeat("a", 256)))
		}, "padding of 256 bytes", strings.Repeat("a", 256)},
		{"padding 128 characters, 256 bytes", func(t *testing.T) *TrigramIndex {
			return tpelNew(t, WithN(2), WithPadding(strings.Repeat("é", 128)))
		}, "padding of 256 bytes", "éé"},
		{"gram 256 bytes", func(t *testing.T) *TrigramIndex {
			ti := tpelNew(t, WithN(128))
			ti.Add(strings.Repeat("é", 128), 0)
			return ti
		}, "gram of 256 bytes", "éé"},
		{"N=1", func(t *testing.T) *TrigramIndex { ti := tpelNew(t); ti.N = 1; return ti }, "N=1", ""},
		{"N=0", func(t *testing.T) *TrigramIndex { ti := tpelNew(t); ti.N = 0; return ti }, "N=0", ""},
		{"N=-1", func(t *testing.T) *TrigramIndex { ti := tpelNew(t); ti.N = -1; return ti }, "N=-1", ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			idx, pathID := tpelIndex(t, tc.build(t))
			encoded, err := Encode(idx)
			if err == nil {
				t.Fatalf("Encode returned no error and %d bytes", len(encoded))
			}
			msg := err.Error()
			if !strings.Contains(msg, fmt.Sprintf("path ID %d", pathID)) {
				t.Errorf("error %q does not name path ID %d", msg, pathID)
			}
			if !strings.Contains(msg, tc.want) {
				t.Errorf("error %q does not contain %q", msg, tc.want)
			}
			if tc.leak != "" && strings.Contains(msg, tc.leak) {
				t.Errorf("error %q contains the gram or padding text", msg)
			}
		})
	}
}

func TestTrigramPaddingEncodeDeterministic(t *testing.T) {
	t.Run("lowest path ID first", func(t *testing.T) {
		idx := buildTrigramUnicodeIndex(t, DefaultConfig(), tmlDocs)
		low, high := requirePathID(t, idx, "$.s"), requirePathID(t, idx, "$.n")
		if low > high {
			low, high = high, low
		}
		if low == high {
			t.Fatal("fixture needs two distinct path IDs")
		}
		for i := 0; i < 20; i++ {
			idx.TrigramIndexes = map[uint16]*TrigramIndex{}
			idx.TrigramIndexes[high] = tpelNew(t, WithN(300))
			idx.TrigramIndexes[low] = tpelNew(t, WithN(300))
			_, err := Encode(idx)
			if err == nil {
				t.Fatal("Encode returned no error")
			}
			if !strings.Contains(err.Error(), fmt.Sprintf("path ID %d", low)) {
				t.Fatalf("run %d: error %q does not name the lowest path ID %d", i, err, low)
			}
		}
	})

	t.Run("invalid index behind a valid one", func(t *testing.T) {
		idx := buildTrigramUnicodeIndex(t, DefaultConfig(), tmlDocs)
		low, high := requirePathID(t, idx, "$.s"), requirePathID(t, idx, "$.n")
		if low > high {
			low, high = high, low
		}
		if low == high {
			t.Fatal("fixture needs two distinct path IDs")
		}
		idx.TrigramIndexes = map[uint16]*TrigramIndex{low: tpelNew(t), high: tpelNew(t, WithN(300))}
		_, err := Encode(idx)
		if err == nil {
			t.Fatal("Encode returned no error")
		}
		if !strings.Contains(err.Error(), fmt.Sprintf("path ID %d", high)) {
			t.Fatalf("error %q does not name the invalid path ID %d", err, high)
		}
	})

	t.Run("oversized gram among grams that fit", func(t *testing.T) {
		// Map order decides which gram the check sees first.
		for i := 0; i < 20; i++ {
			ti := tpelNew(t, WithN(128))
			ti.Add(strings.Repeat("a", 128), 0)
			ti.Add(strings.Repeat("b", 128), 1)
			ti.Add(strings.Repeat("c", 128), 2)
			ti.Add(strings.Repeat("é", 128), 3)
			idx, _ := tpelIndex(t, ti)
			_, err := Encode(idx)
			if err == nil {
				t.Fatalf("run %d: Encode returned no error", i)
			}
			if !strings.Contains(err.Error(), "gram of 256 bytes") {
				t.Fatalf("run %d: error %q, want the 256-byte gram", i, err)
			}
		}
	})

	t.Run("smallest oversized gram first", func(t *testing.T) {
		for i := 0; i < 20; i++ {
			ti := tpelNew(t, WithN(128))
			ti.Add(strings.Repeat("日", 128), 1)
			ti.Add(strings.Repeat("é", 128), 0)
			idx, _ := tpelIndex(t, ti)
			_, err := Encode(idx)
			if err == nil {
				t.Fatal("Encode returned no error")
			}
			if !strings.Contains(err.Error(), "256 bytes") || strings.Contains(err.Error(), "384") {
				t.Fatalf("run %d: error %q, want the 256-byte gram", i, err)
			}
		}
	})

	t.Run("nil entry", func(t *testing.T) {
		idx := buildTrigramUnicodeIndex(t, DefaultConfig(), tmlDocs)
		idx.TrigramIndexes = map[uint16]*TrigramIndex{0: nil}
		if err := validateTrigramWireLimits(idx); err != nil {
			t.Fatalf("validateTrigramWireLimits with a nil entry = %v, want nil", err)
		}
	})
}
