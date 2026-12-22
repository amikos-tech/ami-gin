package gin

import (
	"fmt"
	"strconv"
	"strings"
	"testing"
)

const tnrgRepair = "raise Header.NumRowGroups if the added row groups exist and every other index holds them too, " +
	"or trim the trigram index to the header count (TrigramIndex.NumRGs, and for each wide bitmap its count and its bits at or above the header count)"

// tnrgHand builds a trigram index for 5 row groups with N=3 and hand-set bitmap
// counts. No Add call made it, so a gram that does not have 3 characters makes
// its gram size unknown.
func tnrgHand(counts map[string]int) *TrigramIndex {
	ti := &TrigramIndex{Trigrams: map[string]*RGSet{}, NumRGs: 5, N: 3, MinLength: 3}
	for gram, n := range counts {
		rs := MustNewRGSet(5)
		rs.Set(0)
		rs.NumRGs = n
		ti.Trigrams[gram] = rs
	}
	return ti
}

func TestTrigramEvaluateIgnoresNumRGsWrite(t *testing.T) {
	require := func(t *testing.T, idx *GINIndex, p Predicate, want []int) {
		t.Helper()
		requirePredicateResult(t, idx, []Predicate{p}, want, fmt.Sprintf("%v %v", p.Operator, p.Value))
	}

	for _, numRGs := range []int{2, 0, -1, 100} {
		t.Run(fmt.Sprintf("NumRGs=%d", numRGs), func(t *testing.T) {
			idx := buildTrigramUnicodeIndex(t, DefaultConfig(), tmlDocs)
			idx.TrigramIndexes[requirePathID(t, idx, "$.s")].NumRGs = numRGs
			require(t, idx, Contains("$.s", "ab"), tmlAllRGs)
			require(t, idx, Regex("$.s", `\.\.\.`), tmlAllRGs)
			require(t, idx, Contains("$.s", "abcd"), []int{0, 4})
			if numRGs == 0 {
				require(t, idx, Contains("$.s", "qqqq"), []int{})
			}
		})
	}

	// Each case answers without a stored bitmap, so only the header count can
	// give the row groups.
	fallbacks := []struct {
		name, path, literal string
		index               func(t *testing.T) *GINIndex
	}{
		{"foreign unicode token", "$.v", "hello", func(t *testing.T) *GINIndex {
			return decodeWithTrigramToken(t, trigramUnicodeForeignToken)
		}},
		{"unsafe minimum length", "$.s", "abcd", func(t *testing.T) *GINIndex {
			idx, err := Decode(buildLegacyTrigramMinLengthEncoded(t, DefaultConfig(), 5, tmlDocs))
			if err != nil {
				t.Fatalf("Decode() error = %v", err)
			}
			return idx
		}},
		{"unknown gram size", "$.s", "abcd", func(t *testing.T) *GINIndex {
			idx, _ := tpelIndex(t, tnrgHand(map[string]int{"abc": 5, "wxyz": 5}))
			return idx
		}},
		{"gram size 0", "$.s", "abcd", func(t *testing.T) *GINIndex {
			ti := tpelNew(t)
			ti.N = 0
			ti.Add("abcd", 0)
			idx, _ := tpelIndex(t, ti)
			return idx
		}},
	}
	for _, tc := range fallbacks {
		t.Run(tc.name, func(t *testing.T) {
			idx := tc.index(t)
			all := AllRGs(int(idx.Header.NumRowGroups)).ToSlice()
			for _, numRGs := range []int{1, 0, -1} {
				idx.TrigramIndexes[requirePathID(t, idx, tc.path)].NumRGs = numRGs
				require(t, idx, Contains(tc.path, tc.literal), all)
				require(t, idx, Regex(tc.path, tc.literal+".*"), all)
			}
		})
	}
}

func TestTrigramAddWidensBitmapAfterNumRGsRaise(t *testing.T) {
	ti := MustNewTrigramIndex(2)
	ti.Add("abcd", 1)
	ti.NumRGs = 4

	// A row group that fits the bitmap leaves its count.
	ti.Add("abcd", 0)
	if got := ti.Trigrams["abc"].NumRGs; got != 2 {
		t.Errorf("count after a row group that fits = %d, want 2", got)
	}
	// One at or above NumRGs does not widen it either.
	ti.Add("abcd", 4)
	if got := ti.Trigrams["abc"].NumRGs; got != 2 {
		t.Errorf("count after a row group equal to NumRGs = %d, want 2", got)
	}
	tnaaSearch(t, ti, "abcd", []int{0, 1})

	// Row group 2 is the first one that the bitmap count of 2 does not allow.
	ti.Add("abcd", 2)
	tnaaSearch(t, ti, "abcd", []int{0, 1, 2})
	if got := ti.Trigrams["abc"].NumRGs; got != 4 {
		t.Errorf("count after a widen = %d, want 4", got)
	}
}

func TestTrigramNumRGsZeroOrLessNoPanic(t *testing.T) {
	for _, numRGs := range []int{0, -1} {
		t.Run(fmt.Sprintf("NumRGs=%d", numRGs), func(t *testing.T) {
			empty := MustNewTrigramIndex(numRGs)
			empty.Add("abcd", 0)
			for _, pattern := range []string{"ab", "abcd", "..."} {
				tnaaSearch(t, empty, pattern, []int{})
			}

			ti := MustNewTrigramIndex(2)
			ti.Add("abcd", 1)
			ti.NumRGs = numRGs
			before := ti.TrigramCount()
			ti.Add("wxyz", 0)
			if got := ti.TrigramCount(); got != before {
				t.Errorf("TrigramCount = %d, want %d", got, before)
			}
			ti.Add("abcd", 0)
			tnaaSearch(t, ti, "abcd", []int{0, 1})
		})
	}
}

func TestTrigramEncodeRejectsWideBitmap(t *testing.T) {
	t.Run("widened by Add", func(t *testing.T) {
		ti := tpelNew(t)
		ti.Add("abcd", 0)
		ti.NumRGs = 7
		ti.Add("abcd", 6)
		idx, pathID := tpelIndex(t, ti)
		msg := tnaaEncodeError(t, idx, fmt.Sprintf("path ID %d", pathID), "count of 7", "5 row groups", tnrgRepair)
		if strings.Contains(msg, "abc") {
			t.Errorf("error %q contains gram text", msg)
		}

		ti.NumRGs = 5
		tnaaEncodeError(t, idx, "count of 7")

		for _, rs := range ti.Trigrams {
			if rs.NumRGs > 5 {
				rs.NumRGs = 5
				rs.Roaring().RemoveRange(5, 1<<32)
			}
		}
		decoded := mustRoundTripIndex(t, idx)
		for gram, rs := range decoded.TrigramIndexes[pathID].Trigrams {
			if rs.NumRGs != 5 || fmt.Sprint(rs.ToSlice()) != "[0]" {
				t.Errorf("decoded bitmap %q: count %d, bits %v, want 5 and [0]", gram, rs.NumRGs, rs.ToSlice())
			}
		}
	})

	t.Run("negative count", func(t *testing.T) {
		idx, _ := tpelIndex(t, tnrgHand(map[string]int{"abc": -1}))
		msg := tnaaEncodeError(t, idx, "count of -1, want 0 to 5; build the index again")
		if strings.Contains(msg, "raise") || strings.Contains(msg, "trim") {
			t.Errorf("error %q names a repair that does not work", msg)
		}
	})

	t.Run("lowered header count", func(t *testing.T) {
		docs := append(append([]map[string]any{}, tmlDocs...), map[string]any{"s": "abcdxy"}, map[string]any{"n": 1})
		idx := buildTrigramUnicodeIndex(t, DefaultConfig(), docs)
		idx.Header.NumRowGroups = 5
		tnaaEncodeError(t, idx, "count of 7", "5 row groups", tnrgRepair)

		// Every index holds row groups 5 and 6, so the raise is a true repair.
		idx.Header.NumRowGroups = 7
		decoded := mustRoundTripIndex(t, idx)
		for _, tc := range []struct {
			p    Predicate
			want []int
		}{
			{Contains("$.s", "abcd"), []int{0, 4, 5}},
			{EQ("$.s", "abcdxy"), []int{5}},
			{IsNotNull("$.s"), []int{0, 1, 2, 3, 4, 5}},
		} {
			requirePredicateResult(t, decoded, []Predicate{tc.p}, tc.want, fmt.Sprintf("%v %v", tc.p.Operator, tc.p.Value))
		}
	})

	t.Run("count of one above the header count", func(t *testing.T) {
		idx, _ := tpelIndex(t, tnrgHand(map[string]int{"abc": 6}))
		tnaaEncodeError(t, idx, "count of 6", "5 row groups", tnrgRepair)
	})

	t.Run("count above 32 bits", func(t *testing.T) {
		if strconv.IntSize < 64 {
			t.Skip("needs a 64-bit int")
		}
		// A uint32 cast of this count is 0.
		wide := uint64(1) << 32
		idx, _ := tpelIndex(t, tnrgHand(map[string]int{"abc": int(wide)}))
		tnaaEncodeError(t, idx, "count of 4294967296")
	})

	t.Run("same error on each run", func(t *testing.T) {
		idx, low, high := tpelTwoPaths(t)
		idx.TrigramIndexes = map[uint16]*TrigramIndex{
			low:  tnrgHand(map[string]int{"abc": 7, "bcd": 9}),
			high: tnrgHand(map[string]int{"abc": 11}),
		}
		first := tnaaEncodeError(t, idx, fmt.Sprintf("path ID %d", low), "count of 7")
		for i := 0; i < 50; i++ {
			if got := tnaaEncodeError(t, idx); got != first {
				t.Fatalf("run %d: error %q, want %q", i, got, first)
			}
		}

		// The smallest gram decides between the two texts too.
		for i := 0; i < 50; i++ {
			idx, _ := tpelIndex(t, tnrgHand(map[string]int{"abc": -1, "bcd": 7}))
			tnaaEncodeError(t, idx, "count of -1,")
			idx, _ = tpelIndex(t, tnrgHand(map[string]int{"abc": 7, "bcd": -1}))
			tnaaEncodeError(t, idx, "count of 7,")
			if t.Failed() {
				return
			}
		}
	})
}

// tnrgRows requires that Contains and Regex for literal on "$.s" return want.
func tnrgRows(t *testing.T, idx *GINIndex, literal string, want []int) {
	t.Helper()
	for _, p := range []Predicate{Contains("$.s", literal), Regex("$.s", literal+".*")} {
		if got := idx.Evaluate([]Predicate{p}).ToSlice(); fmt.Sprint(got) != fmt.Sprint(want) {
			t.Errorf("%v %v = %v, want %v", p.Operator, p.Value, got, want)
		}
	}
}

// tnrgDropped requires that the index with path ID pathID answers queries with
// every row group, and that Encode names the missing row group and no gram.
func tnrgDropped(t *testing.T, idx *GINIndex, pathID uint16, rgID int) {
	t.Helper()
	all := AllRGs(int(idx.Header.NumRowGroups)).ToSlice()
	for _, literal := range []string{"qrst", "abcd", "nope"} {
		tnrgRows(t, idx, literal, all)
	}
	msg := tnaaEncodeError(t, idx, fmt.Sprintf("path ID %d can lack grams for row group %d,", pathID, rgID),
		"at an earlier Add; a repeated Add does not clear this; build the index again")
	for _, gram := range []string{"qrs", "rst"} {
		if strings.Contains(msg, gram) {
			t.Errorf("error %q contains gram text", msg)
		}
	}
}

func TestTrigramAddThatNumRGsDoesNotAllow(t *testing.T) {
	for _, numRGs := range []int{2, 0, -1} {
		for _, stored := range []bool{false, true} {
			for _, setBack := range []bool{false, true} {
				t.Run(fmt.Sprintf("NumRGs=%d,stored=%v,setBack=%v", numRGs, stored, setBack), func(t *testing.T) {
					ti := tpelNew(t)
					ti.Add("abcd", 0)
					if stored {
						// Bitmaps with a count of 2 for the grams of "qrst".
						ti.NumRGs = 2
						ti.Add("qrst", 1)
					}
					ti.NumRGs = numRGs
					ti.Add("qrst", 4)
					if setBack {
						ti.NumRGs = 5
					}
					idx, pathID := tpelIndex(t, ti)
					tnrgDropped(t, idx, pathID, 4)
				})
			}
		}

		t.Run(fmt.Sprintf("builder index, NumRGs=%d", numRGs), func(t *testing.T) {
			for _, setBack := range []bool{false, true} {
				idx := buildTrigramUnicodeIndex(t, DefaultConfig(), tmlDocs)
				pathID := requirePathID(t, idx, "$.s")
				ti := idx.TrigramIndexes[pathID]
				ti.NumRGs = numRGs
				ti.Add("qrst", 4)
				if setBack {
					ti.NumRGs = 5
				}
				tnrgDropped(t, idx, pathID, 4)
			}
		})

		// The bitmap of "abc" allows row group 3; the other grams are new.
		t.Run(fmt.Sprintf("only some grams of a value, NumRGs=%d", numRGs), func(t *testing.T) {
			idx := buildTrigramUnicodeIndex(t, DefaultConfig(), tmlDocs)
			pathID := requirePathID(t, idx, "$.s")
			ti := idx.TrigramIndexes[pathID]
			ti.NumRGs = numRGs
			ti.Add("abcqrst", 3)
			if !ti.Trigrams["abc"].IsSet(3) {
				t.Error("Add did not store row group 3 for a gram whose bitmap allows it")
			}
			tnrgDropped(t, idx, pathID, 3)
		})

		t.Run(fmt.Sprintf("no record for an Add that fits or is skipped, NumRGs=%d", numRGs), func(t *testing.T) {
			idx := buildTrigramUnicodeIndex(t, DefaultConfig(), tmlDocs)
			ti := idx.TrigramIndexes[requirePathID(t, idx, "$.s")]
			ti.NumRGs = numRGs
			ti.Add("abcd", 3)
			ti.Add("ab", 3)
			tnrgRows(t, idx, "abcd", []int{0, 3, 4})
			ti.NumRGs = 5
			tnrgRows(t, mustRoundTripIndex(t, idx), "abcd", []int{0, 3, 4})
		})
	}

	for _, numRGs := range []int{0, -1} {
		t.Run(fmt.Sprintf("row group 0, NumRGs=%d", numRGs), func(t *testing.T) {
			idx := buildTrigramUnicodeIndex(t, DefaultConfig(), tmlDocs)
			pathID := requirePathID(t, idx, "$.s")
			ti := idx.TrigramIndexes[pathID]
			ti.NumRGs = numRGs
			ti.Add("qrst", 0)
			tnrgDropped(t, idx, pathID, 0)
		})
	}

	t.Run("a later Add that fits keeps the record", func(t *testing.T) {
		ti := tpelNew(t)
		ti.NumRGs = 2
		ti.Add("qrst", 4)
		ti.NumRGs = 5
		// This stores "qrs" for row group 4, but "rst" still lacks it.
		ti.Add("qrsz", 4)
		idx, pathID := tpelIndex(t, ti)
		tnrgDropped(t, idx, pathID, 4)
	})

	t.Run("the lowest row group is kept", func(t *testing.T) {
		for _, order := range [][]int{{4, 3}, {3, 4}} {
			ti := tpelNew(t)
			ti.NumRGs = 2
			for _, rgID := range order {
				ti.Add("qrst", rgID)
			}
			idx, pathID := tpelIndex(t, ti)
			tnrgDropped(t, idx, pathID, 3)
		}
	})

	t.Run("header raised above NumRGs", func(t *testing.T) {
		for _, value := range []string{"qrst", "abcd"} {
			idx := buildTrigramUnicodeIndex(t, DefaultConfig(), tmlDocs)
			pathID := requirePathID(t, idx, "$.s")
			idx.Header.NumRowGroups = 7
			idx.TrigramIndexes[pathID].Add(value, 5)
			tnrgDropped(t, idx, pathID, 5)
		}
	})

	t.Run("decoded index with a count of 0", func(t *testing.T) {
		built := buildTrigramUnicodeIndex(t, DefaultConfig(), tmlDocs)
		pathID := requirePathID(t, built, "$.s")
		built.TrigramIndexes[pathID].NumRGs = 0
		idx := mustRoundTripIndex(t, built)
		idx.TrigramIndexes[pathID].Add("qrst", 2)
		tnrgDropped(t, idx, pathID, 2)
	})

	t.Run("no effect for a row group that the index does not have", func(t *testing.T) {
		rgIDs := []int{5, 7, -1}
		if strconv.IntSize == 64 {
			// A uint32 cast of this row group is 0.
			wide := uint64(1) << 32
			rgIDs = append(rgIDs, int(wide))
		}
		for _, rgID := range rgIDs {
			idx := buildTrigramUnicodeIndex(t, DefaultConfig(), tmlDocs)
			ti := idx.TrigramIndexes[requirePathID(t, idx, "$.s")]
			ti.Add("abcd", rgID)
			ti.Add("qrst", rgID)
			ti.NumRGs = 0
			ti.Add("wxyz", rgID)
			tnrgRows(t, idx, "abcd", []int{0, 4})
			tnrgRows(t, idx, "qrst", []int{})
			tnrgRows(t, idx, "wxyz", []int{})
			tnrgRows(t, mustRoundTripIndex(t, idx), "abcd", []int{0, 4})
		}
	})

	t.Run("bare Search", func(t *testing.T) {
		ti := MustNewTrigramIndex(5)
		ti.Add("abcd", 0)
		ti.NumRGs = 2
		ti.Add("qrst", 4)
		// Row group 4 is not in the range that this Search answers for.
		tnaaSearch(t, ti, "abcd", []int{0})
		tnaaSearch(t, ti, "nope", []int{})
		ti.NumRGs = 5
		tnaaSearch(t, ti, "qrst", tmlAllRGs)
		tnaaSearch(t, ti, "abcd", tmlAllRGs)
	})
}
