package gin

import (
	"fmt"
	"reflect"
	"slices"
	"testing"
	"unicode/utf8"
)

// Regression tests for #132: TrigramIndex.Add clamps its skip threshold to
// min(MinLength, N). Search looks up N-character grams, so a value with N or
// more characters must never be skipped, whatever MinLength says.

// tmaGrams returns every gram of ti with the row groups that hold it.
func tmaGrams(ti *TrigramIndex) map[string][]int {
	out := make(map[string][]int, len(ti.Trigrams))
	for gram, rgs := range ti.Trigrams {
		out[gram] = rgs.ToSlice()
	}
	return out
}

// tmaBuild adds values[i] to row group i of a new index with the given N,
// padding and MinLength. MinLength is set after construction, as in the issue.
func tmaBuild(t *testing.T, n int, padding string, minLength int, values []string) *TrigramIndex {
	t.Helper()
	opts := []NGramOption{WithN(n)}
	if padding != "" {
		opts = append(opts, WithPadding(padding))
	}
	ti, err := NewTrigramIndex(len(values), opts...)
	if err != nil {
		t.Fatalf("NewTrigramIndex(N=%d): %v", n, err)
	}
	ti.MinLength = minLength
	for i, v := range values {
		ti.Add(v, i)
	}
	return ti
}

func tmaSearch(t *testing.T, ti *TrigramIndex, query string, want []int) {
	t.Helper()
	got := ti.Search(query).ToSlice()
	if !slices.Equal(got, want) {
		t.Errorf("Search(%q) = %v, want %v", query, got, want)
	}
}

func TestTrigramIndexMinLengthAboveNIssueRepro(t *testing.T) {
	ti := tmaBuild(t, 3, "", 5, []string{"abcd", "abcdefgh", "zzzzzz"})

	tmaSearch(t, ti, "abc", []int{0, 1})
	tmaSearch(t, ti, "bcd", []int{0, 1})
	tmaSearch(t, ti, "efg", []int{1})
	tmaSearch(t, ti, "zzz", []int{2})
	tmaSearch(t, ti, "qqq", []int{})
}

func TestTrigramIndexMinLengthClampUsesOwnN(t *testing.T) {
	values := []string{"a", "ab", "abc", "abcd", "abcdefgh"}

	for _, n := range []int{2, 4} {
		for _, padding := range []string{"", "$"} {
			ref := tmaBuild(t, n, padding, n, values)
			refGrams := tmaGrams(ref)
			if len(refGrams) == 0 {
				t.Fatalf("N=%d padding=%q: reference index has no grams", n, padding)
			}

			for _, minLength := range []int{n, n + 1, n + 2, 10} {
				name := fmt.Sprintf("N=%d/pad=%q/min=%d", n, padding, minLength)
				t.Run(name, func(t *testing.T) {
					ti := tmaBuild(t, n, padding, minLength, values)
					grams := tmaGrams(ti)

					// (a) Same grams and row groups as MinLength = N.
					if !reflect.DeepEqual(grams, refGrams) {
						t.Errorf("grams differ from MinLength=N\n got: %v\nwant: %v", grams, refGrams)
					}

					// (b) Invariants, without the reference index: a value with
					// N or more runes is in some gram; a shorter one is in none.
					inGram := make(map[int]bool)
					for gram, rgs := range grams {
						for _, rg := range rgs {
							inGram[rg] = true
							if utf8.RuneCountInString(values[rg]) < n {
								t.Errorf("gram %q holds rg %d (%q) with fewer than %d runes", gram, rg, values[rg], n)
							}
						}
					}
					for rg, v := range values {
						if utf8.RuneCountInString(v) >= n && !inGram[rg] {
							t.Errorf("rg %d (%q) has %d or more runes but is in no gram", rg, v, n)
						}
					}

					// (c) Hard-coded exact checks. The N=2 "ab" case and the N=4
					// padded "abc" case fail if Add clamps to a fixed 3 instead
					// of the index's own N.
					switch {
					case n == 4 && padding == "$":
						if got := grams["$$$a"]; !slices.Equal(got, []int{3, 4}) {
							t.Errorf("gram $$$a = %v, want [3 4]", got)
						}
						if inGram[2] {
							t.Errorf("rg 2 (abc) is in a gram, want none")
						}
					case n == 2 && padding == "":
						tmaSearch(t, ti, "ab", []int{1, 2, 3, 4})
						tmaSearch(t, ti, "abcd", []int{3, 4})
					case n == 4 && padding == "":
						tmaSearch(t, ti, "abcd", []int{3, 4})
						tmaSearch(t, ti, "abcde", []int{4})
					}
				})
			}
		}
	}
}

func TestTrigramIndexMinLengthAtOrBelowNUnchanged(t *testing.T) {
	values := []string{"a", "ab", "abc", "abcd"}

	t.Run("unpadded", func(t *testing.T) {
		want := map[string][]int{"abc": {2, 3}, "bcd": {3}}
		for _, minLength := range []int{3, 2, 1, 0, -1} {
			ti := tmaBuild(t, 3, "", minLength, values)
			if got := tmaGrams(ti); !reflect.DeepEqual(got, want) {
				t.Errorf("min=%d grams = %v, want %v", minLength, got, want)
			}
		}
	})

	t.Run("padded", func(t *testing.T) {
		min3 := map[string][]int{
			"$$a": {2, 3}, "$ab": {2, 3}, "abc": {2, 3}, "bc$": {2}, "c$$": {2},
			"bcd": {3}, "cd$": {3}, "d$$": {3},
		}
		min2 := map[string][]int{
			"$$a": {1, 2, 3}, "$ab": {1, 2, 3}, "abc": {2, 3}, "bc$": {2}, "c$$": {2},
			"bcd": {3}, "cd$": {3}, "d$$": {3},
			"ab$": {1}, "b$$": {1},
		}
		min1 := map[string][]int{
			"$$a": {0, 1, 2, 3}, "$ab": {1, 2, 3}, "abc": {2, 3}, "bc$": {2}, "c$$": {2},
			"bcd": {3}, "cd$": {3}, "d$$": {3},
			"ab$": {1}, "b$$": {1},
			"$a$": {0}, "a$$": {0},
		}
		cases := []struct {
			minLength int
			want      map[string][]int
		}{
			{3, min3},
			{2, min2},
			{1, min1},
			{0, min1},
			{-1, min1},
		}
		for _, tc := range cases {
			ti := tmaBuild(t, 3, "$", tc.minLength, values)
			if got := tmaGrams(ti); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("min=%d grams = %v, want %v", tc.minLength, got, tc.want)
			}
		}
	})
}

func TestTrigramIndexMinLengthShortValueNoGram(t *testing.T) {
	cases := []struct {
		n      int
		values []string
		query  string
	}{
		{3, []string{"a", "ab"}, "abc"},
		{4, []string{"a", "ab", "abc"}, "abcd"},
	}
	for _, tc := range cases {
		for _, minLength := range []int{tc.n + 1, tc.n + 2, 10} {
			t.Run(fmt.Sprintf("N=%d/min=%d", tc.n, minLength), func(t *testing.T) {
				ti := tmaBuild(t, tc.n, "", minLength, tc.values)
				if got := ti.TrigramCount(); got != 0 {
					t.Errorf("TrigramCount() = %d, want 0", got)
				}
				tmaSearch(t, ti, tc.query, []int{})
			})
		}
	}
}

func TestTrigramIndexMinLengthAboveNEncodeDecode(t *testing.T) {
	idx := buildTrigramUnicodeIndex(t, DefaultConfig(), tmlDocs)

	ti := MustNewTrigramIndex(len(tmlDocs))
	ti.MinLength = 5
	for i, doc := range tmlDocs {
		ti.Add(doc["s"].(string), i)
	}
	idx.TrigramIndexes[requirePathID(t, idx, "$.s")] = ti
	// Config.TrigramMinLength stays at the default 3, so the #111 fallback
	// (minLengthUnsafe) stays off and pruning must be exact.

	decoded := mustRoundTripIndex(t, idx)
	for name, got := range map[string]*GINIndex{"fresh": idx, "decoded": decoded} {
		tmlRows(t, got, Contains("$.s", "abc"), []int{0, 4}, name+" Contains abc")
		tmlRows(t, got, Regex("$.s", "abc"), []int{0, 4}, name+" Regex abc")
		tmlRows(t, got, Contains("$.s", "ééé"), []int{3}, name+" Contains ééé")
		tmlRows(t, got, Contains("$.s", "日本語"), []int{2}, name+" Contains 日本語")
		tmlRows(t, got, Contains("$.s", "qqq"), []int{}, name+" Contains qqq")
		tmlRows(t, got, Regex("$.s", "qqq"), []int{}, name+" Regex qqq")
	}
}
