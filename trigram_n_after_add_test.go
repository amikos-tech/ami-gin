package gin

import (
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
)

// tnaaSL builds an index with a struct literal and a hand-filled map, so no
// Add call has recorded a gram size (#140). Each gram is at row group 1.
func tnaaSL(grams ...string) *TrigramIndex {
	ti := &TrigramIndex{Trigrams: map[string]*RGSet{}, NumRGs: 5, N: 3, MinLength: 3}
	for _, g := range grams {
		rs := MustNewRGSet(5)
		rs.Set(1)
		ti.Trigrams[g] = rs
	}
	return ti
}

func tnaaSearch(t *testing.T, ti *TrigramIndex, pattern string, want []int) {
	t.Helper()
	if got := ti.Search(pattern).ToSlice(); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("Search(%q) with N=%d = %v, want %v", pattern, ti.N, got, want)
	}
}

// tnaaEncodeError requires that Encode writes no bytes and that the error
// holds each of want.
func tnaaEncodeError(t *testing.T, idx *GINIndex, want ...string) string {
	t.Helper()
	encoded, err := Encode(idx)
	if err == nil {
		t.Fatalf("Encode returned no error and %d bytes", len(encoded))
	}
	if encoded != nil {
		t.Errorf("Encode returned %d bytes with an error", len(encoded))
	}
	for _, w := range want {
		if !strings.Contains(err.Error(), w) {
			t.Errorf("error %q does not contain %q", err, w)
		}
	}
	return err.Error()
}

// tnaaBuilt builds the index of tmlDocs and returns the trigram index of "$.s"
// and its path ID.
func tnaaBuilt(t *testing.T) (*GINIndex, *TrigramIndex, uint16) {
	t.Helper()
	idx := buildTrigramUnicodeIndex(t, DefaultConfig(), tmlDocs)
	pathID := requirePathID(t, idx, "$.s")
	return idx, idx.TrigramIndexes[pathID], pathID
}

func tnaaPredicates(t *testing.T, idx *GINIndex) {
	t.Helper()
	for _, p := range []Predicate{
		Contains("$.s", "abcd"),
		Regex("$.s", "abcd.*"),
		Regex("$.s", "abc.*"),
	} {
		requireRows(t, idx, p, []int{0, 4})
	}
}

func TestTrigramNChangedAfterAddSearch(t *testing.T) {
	for _, n := range []int{4, 1, 2, 0, -1} {
		t.Run(fmt.Sprintf("N=%d", n), func(t *testing.T) {
			ti := MustNewTrigramIndex(2)
			ti.Add("abcd", 1)
			ti.N = n
			tnaaSearch(t, ti, "abcd", []int{1})
		})
	}

	t.Run("310 characters, N=300", func(t *testing.T) {
		long := strings.Repeat("a", 310)
		ti := MustNewTrigramIndex(2)
		ti.Add(long, 1)
		ti.N = 300
		tnaaSearch(t, ti, long, []int{1})
	})

	t.Run("padded", func(t *testing.T) {
		ti := MustNewTrigramIndex(2, WithN(2), WithPadding("$"))
		ti.Add("abcd", 1)
		ti.N = 3
		tnaaSearch(t, ti, "abcd", []int{1})
	})

	t.Run("Add after the change", func(t *testing.T) {
		ti := MustNewTrigramIndex(2, WithN(2))
		ti.Add("abcd", 1)
		ti.N = 3
		ti.Add("abcd", 0)
		tnaaSearch(t, ti, "abcd", []int{0, 1})
	})

	t.Run("padded Add with N=0", func(t *testing.T) {
		ti := MustNewTrigramIndex(3, WithPadding("$"))
		control := MustNewTrigramIndex(3, WithPadding("$"))
		for _, x := range []*TrigramIndex{ti, control} {
			x.Add("abcd", 1)
			if x == ti {
				x.N = 0
			}
			x.Add("abcd", 0)
			x.Add("wxyz", 2)
		}
		tnaaSearch(t, ti, "abcd", []int{0, 1})
		tnaaSearch(t, ti, "wxyz", []int{2})
		if got, want := tmaGrams(ti), tmaGrams(control); !reflect.DeepEqual(got, want) {
			t.Errorf("stored grams = %v, want %v", got, want)
		}
	})
}

func TestTrigramNFirstAddCallRecordsSize(t *testing.T) {
	t.Run("a skipped value records the size", func(t *testing.T) {
		ti := MustNewTrigramIndex(2)
		ti.Add("ab", 0)
		ti.N = 2
		ti.Add("abcd", 1)
		tnaaSearch(t, ti, "ab", []int{0, 1})
	})

	t.Run("a write before the first Add counts", func(t *testing.T) {
		ti := MustNewTrigramIndex(2)
		ti.N = 2
		ti.Add("abcd", 1)
		ti.N = 3
		tnaaSearch(t, ti, "bc", []int{1})
		// MinLength is still 3, so only the recorded size keeps "xy".
		ti.Add("xy", 0)
		tnaaSearch(t, ti, "xy", []int{0})
	})
}

func TestTrigramNChangedAfterAddContainsAndRegex(t *testing.T) {
	idx, ti, _ := tnaaBuilt(t)
	ti.N = 4
	tnaaPredicates(t, idx)
}

func TestTrigramNChangedAfterDecode(t *testing.T) {
	idx := mustRoundTripIndex(t, buildTrigramUnicodeIndex(t, DefaultConfig(), tmlDocs))
	ti := idx.TrigramIndexes[requirePathID(t, idx, "$.s")]
	ti.N = 4
	tnaaPredicates(t, idx)
	ti.Add("qrstu", 1)
	tnaaSearch(t, ti, "qrs", []int{1})
}

func TestTrigramRecordedSizeZeroOrLess(t *testing.T) {
	for _, n := range []int{0, -1} {
		t.Run(fmt.Sprintf("N=%d", n), func(t *testing.T) {
			ti := MustNewTrigramIndex(2, WithPadding("$"))
			ti.N = n
			for _, later := range []int{n, 3} {
				ti.N = later
				ti.Add("abcd", 1)
				if got := ti.TrigramCount(); got != 0 {
					t.Errorf("TrigramCount with N=%d = %d, want 0", later, got)
				}
				tnaaSearch(t, ti, "abcd", []int{0, 1})
			}
		})
	}

	// Encode refuses each of these sizes, so setting N back repairs nothing.
	for _, n := range []int{0, 1, 256} {
		t.Run(fmt.Sprintf("Encode, size %d", n), func(t *testing.T) {
			ti := tpelNew(t, WithPadding("$"))
			ti.N = n
			ti.Add("abcd", 1)
			ti.N = 3
			idx, _ := tpelIndex(t, ti)
			msg := tnaaEncodeError(t, idx, "N=3", fmt.Sprintf("recorded a gram size of %d; fill a new TrigramIndex with Add", n))
			if strings.Contains(msg, "set N back") {
				t.Errorf("error %q names a repair that does not work", msg)
			}
		})
	}

	t.Run("N=1 before the first Add", func(t *testing.T) {
		ti := tpelNew(t)
		ti.N = 1
		ti.Add("abcd", 1)
		tnaaSearch(t, ti, "abcd", []int{1})
		idx, _ := tpelIndex(t, ti)
		tnaaEncodeError(t, idx, "N=1, want 2 to 255")
	})

	t.Run("N=300 before the first Add", func(t *testing.T) {
		long := strings.Repeat("a", 310)
		ti := tpelNew(t)
		ti.N = 300
		ti.Add(long, 1)
		tnaaSearch(t, ti, long, []int{1})
		idx, _ := tpelIndex(t, ti)
		tnaaEncodeError(t, idx, "N=300, want 2 to 255")
	})
}

func TestTrigramNoRecordIndex(t *testing.T) {
	t.Run("grams of N characters", func(t *testing.T) {
		ti := tnaaSL("abc", "bcd")
		tnaaSearch(t, ti, "abcd", []int{1})

		// Search must not write to the index.
		var wg sync.WaitGroup
		for i := 0; i < 4; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				tnaaSearch(t, ti, "abcd", []int{1})
			}()
		}
		wg.Wait()

		ti.N = 4
		tnaaSearch(t, ti, "abcd", tmlAllRGs)
		idx, pathID := tpelIndex(t, ti)
		msg := tnaaEncodeError(t, idx, fmt.Sprintf("path ID %d", pathID), "N=4",
			"unknown: they did not all have N characters when it was checked; fill a new TrigramIndex with Add")
		if strings.Contains(msg, "recorded a gram size of") || strings.Contains(msg, "abc") {
			t.Errorf("error %q names a recorded size or a gram", msg)
		}
	})

	t.Run("grams of two lengths", func(t *testing.T) {
		// Map order decides which gram a one-gram rule would read.
		for i := 0; i < 100; i++ {
			tnaaSearch(t, tnaaSL("abc", "wxyz"), "wxyz", tmlAllRGs)
			if t.Failed() {
				return
			}
		}
	})

	t.Run("Add records the unknown size", func(t *testing.T) {
		ti := tnaaSL("abc", "bcd")
		ti.N = 4
		for _, n := range []int{4, 3} {
			ti.N = n
			ti.Add("qrst", 0)
			if got := ti.TrigramCount(); got != 2 {
				t.Errorf("TrigramCount with N=%d = %d, want 2", n, got)
			}
		}
		tnaaSearch(t, ti, "abcd", tmlAllRGs)
		idx, _ := tpelIndex(t, ti)
		tnaaEncodeError(t, idx, "unknown")
	})

	t.Run("no stored gram", func(t *testing.T) {
		ti := tnaaSL()
		ti.Add("abcd", 1)
		ti.N = 4
		tnaaSearch(t, ti, "abcd", []int{1})
	})

	t.Run("characters, not bytes", func(t *testing.T) {
		ti := tnaaSL("日本語")
		tnaaSearch(t, ti, "日本語", []int{1})
		idx, _ := tpelIndex(t, ti)
		if _, err := Encode(idx); err != nil {
			t.Errorf("Encode() error = %v", err)
		}
	})
}

func TestTrigramEncodeRejectsChangedN(t *testing.T) {
	built := buildTrigramUnicodeIndex(t, DefaultConfig(), tmlDocs)
	decoded := mustRoundTripIndex(t, built)
	for name, idx := range map[string]*GINIndex{"built": built, "decoded": decoded} {
		t.Run(name, func(t *testing.T) {
			pathID := requirePathID(t, idx, "$.s")
			idx.TrigramIndexes[pathID].N = 4
			tnaaEncodeError(t, idx, fmt.Sprintf("path ID %d", pathID), "N=4",
				"the first Add or Decode recorded a gram size of 3; set N back to 3 if Trigrams still holds the grams that Add or Decode stored, or fill a new TrigramIndex with Add")
			idx.TrigramIndexes[pathID].N = 3
			tnaaPredicates(t, mustRoundTripIndex(t, idx))
		})
	}

	t.Run("a lower N", func(t *testing.T) {
		ti := tpelNew(t, WithN(4))
		ti.Add("abcd", 0)
		ti.N = 3
		idx, _ := tpelIndex(t, ti)
		tnaaEncodeError(t, idx, "N=3", "gram size of 4")
	})

	// The range error keeps its text and comes first.
	t.Run("N=1", func(t *testing.T) {
		ti := tpelNew(t)
		ti.Add("abcd", 0)
		ti.N = 1
		idx, _ := tpelIndex(t, ti)
		tnaaEncodeError(t, idx, "N=1, want 2 to 255")
	})
}

func TestTrigramEncodeSizeErrorBeforeGuardError(t *testing.T) {
	idx := tmlLoadLegacy(t)
	idx.TrigramIndexes[requirePathID(t, idx, "$.s")].N = 5
	msg := tnaaEncodeError(t, idx, "N=5", "gram size of 3")
	if strings.Contains(msg, "TrigramMinLength") {
		t.Errorf("error %q is the minimum-length guard error", msg)
	}
}
