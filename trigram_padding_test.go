package gin

import (
	"fmt"
	"math/rand"
	"slices"
	"strings"
	"testing"
)

// Regression tests for #125: TrigramIndex.Search must not pad the pattern.
// Add stores padding grams for a value, but a substring of that value is
// made of interior grams only, so Search looks up the pattern grams as they
// are.

// tpadBuild makes an index with the given N and padding and adds values[i]
// to row group i.
func tpadBuild(t *testing.T, n int, padding string, values []string) *TrigramIndex {
	t.Helper()
	ti, err := NewTrigramIndex(len(values), WithN(n), WithPadding(padding))
	if err != nil {
		t.Fatalf("NewTrigramIndex(N=%d, padding=%q): %v", n, padding, err)
	}
	for i, v := range values {
		ti.Add(v, i)
	}
	return ti
}

func tpadRequire(t *testing.T, ti *TrigramIndex, pattern string, want []int, label string) {
	t.Helper()
	got := ti.Search(pattern).ToSlice()
	if !slices.Equal(got, want) {
		t.Errorf("%s: Search(%q) = %v, want %v", label, pattern, got, want)
	}
}

func TestTrigramPaddingIssueExample(t *testing.T) {
	ti := tpadBuild(t, 3, "$", []string{"xabcx", "zzzzz"})
	tpadRequire(t, ti, "abc", []int{0}, "issue example")
}

// tpadPatterns returns the first n characters of value, the last n, the n
// that start at the second character, and value itself.
func tpadPatterns(value string, n int) (prefix, suffix, interior, whole string) {
	runes := []rune(value)
	return string(runes[:n]), string(runes[len(runes)-n:]), string(runes[1 : 1+n]), value
}

func TestTrigramPaddingSearchSubstrings(t *testing.T) {
	const value = "xabcdx"
	for _, n := range []int{2, 3, 4} {
		for _, padding := range []string{"$", "pq"} {
			t.Run(fmt.Sprintf("N=%d/pad=%q", n, padding), func(t *testing.T) {
				ti := tpadBuild(t, n, padding, []string{value, "zzzzzz"})
				prefix, suffix, interior, whole := tpadPatterns(value, n)
				patterns := map[string]string{
					"prefix":   prefix,
					"suffix":   suffix,
					"interior": interior,
					"whole":    whole,
				}
				for name, p := range patterns {
					tpadRequire(t, ti, p, []int{0}, name)
				}
			})
		}
	}
}

func TestTrigramPaddingSearchCollidingPadding(t *testing.T) {
	const value = "xabcdx"
	for _, n := range []int{2, 3, 4} {
		for _, padding := range []string{"ab", "é", " "} {
			ti := tpadBuild(t, n, padding, []string{value, "zzzzzz"})
			prefix, suffix, interior, whole := tpadPatterns(value, n)
			for _, p := range []string{prefix, suffix, interior, whole} {
				want := []int{0}
				// N=2, padding "ab": Add pads "zzzzzz" to "abzzzzzzab", so
				// row group 1 also stores the gram "ab".
				if n == 2 && padding == "ab" && p == "ab" {
					want = []int{0, 1}
				}
				tpadRequire(t, ti, p, want, fmt.Sprintf("N=%d pad=%q", n, padding))
			}
		}
	}
}

// tpadEvaluateIndex returns an index from the builder whose "$.s" trigram
// index is replaced by a padded one that holds every tmlDocs value.
func tpadEvaluateIndex(t *testing.T) *GINIndex {
	t.Helper()
	vals := make([]string, len(tmlDocs))
	for i, doc := range tmlDocs {
		vals[i] = doc["s"].(string)
	}
	idx, _ := tpelIndex(t, tpadBuild(t, 3, "$", vals))
	return idx
}

func TestTrigramPaddingEvaluate(t *testing.T) {
	fresh := tpadEvaluateIndex(t)
	decoded := mustRoundTripIndex(t, fresh)

	ti := decoded.TrigramIndexes[requirePathID(t, decoded, "$.s")]
	if ti == nil || ti.Padding != "$" || ti.N != 3 {
		t.Fatalf("decoded trigram index = %+v, want Padding \"$\" and N 3", ti)
	}

	for name, idx := range map[string]*GINIndex{"fresh": fresh, "decoded": decoded} {
		tmlRows(t, idx, Contains("$.s", "abc"), []int{0, 4}, name+" Contains abc")
		tmlRows(t, idx, Regex("$.s", "abc"), []int{0, 4}, name+" Regex abc")
		tmlRows(t, idx, Contains("$.s", "日本語"), []int{2}, name+" Contains 日本語")
		tmlRows(t, idx, Contains("$.s", "qqq"), []int{}, name+" Contains qqq")
		tmlRows(t, idx, Regex("$.s", "qqq"), []int{}, name+" Regex qqq")
	}
}

func TestTrigramPaddingProperty(t *testing.T) {
	const seed = 125
	cases := 20000
	if testing.Short() {
		cases = 10000
	}
	rng := rand.New(rand.NewSource(seed))
	alphabet := []rune("abcABC$ é!1")
	paddings := []string{"", "$", "ab", " ", "é", "!!", "a"}

	randValue := func(maxLen int) string {
		n := rng.Intn(maxLen + 1)
		out := make([]rune, n)
		for i := range out {
			out[i] = alphabet[rng.Intn(len(alphabet))]
		}
		return string(out)
	}

	tested := 0
	for i := 0; i < cases; i++ {
		n := 2 + rng.Intn(4)
		padding := paddings[rng.Intn(len(paddings))]
		value := randValue(12)
		runes := []rune(value)
		if len(runes) < n {
			continue
		}
		length := n + rng.Intn(len(runes)-n+1)
		start := rng.Intn(len(runes) - length + 1)
		pattern := string(runes[start : start+length])
		if rng.Intn(2) == 0 {
			pattern = strings.ToUpper(pattern)
		}

		ti := tpadBuild(t, n, padding, []string{value, randValue(12)})
		got := ti.Search(pattern).ToSlice()
		if !slices.Contains(got, 0) {
			t.Fatalf("seed=%d case=%d N=%d padding=%q value=%q pattern=%q: Search = %v, missing row group 0",
				seed, i, n, padding, value, pattern, got)
		}
		tested++
	}
	if tested < cases/4 {
		t.Fatalf("only %d of %d cases had a pattern of N or more runes", tested, cases)
	}
}

func tpadGuardIndex(t *testing.T) *TrigramIndex {
	t.Helper()
	return tpadBuild(t, 3, "$", []string{"abcdef", "zzzzzz"})
}

func TestTrigramPaddingGuards(t *testing.T) {
	tpadRequire(t, tpadGuardIndex(t), "zzz", []int{1}, "control")
	tpadRequire(t, tpadGuardIndex(t), "qqq", []int{}, "control, absent gram")

	unknown := tpadGuardIndex(t)
	unknown.unicodeToken = "99.0.0"
	tpadRequire(t, unknown, "zzz", []int{0, 1}, "unknown unicode token")
	tpadRequire(t, unknown, "qqq", []int{0, 1}, "unknown unicode token, absent gram")

	unsafe := tpadGuardIndex(t)
	unsafe.minLengthUnsafe = true
	tpadRequire(t, unsafe, "zzz", []int{0, 1}, "minLengthUnsafe")
	tpadRequire(t, unsafe, "qqq", []int{0, 1}, "minLengthUnsafe, absent gram")
}

func TestTrigramPaddingShortCircuits(t *testing.T) {
	ti := tpadGuardIndex(t)
	tpadRequire(t, ti, "ab", []int{0, 1}, "pattern shorter than N")
	tpadRequire(t, ti, "qqq", []int{}, "gram no value stored")

	noGram := []struct {
		name, padding, pattern, value string
	}{
		{"punctuation-only pattern, letter padding", "a", "!!!", "x!!!x"},
		{"spaces-only pattern, symbol padding", "$", "   ", "x   x"},
	}
	for _, tc := range noGram {
		ti := tpadBuild(t, 3, tc.padding, []string{tc.value, "zzzzzz"})
		tpadRequire(t, ti, tc.pattern, []int{0, 1}, tc.name)
	}
}

func TestTrigramPaddingChangedAfterAdd(t *testing.T) {
	// (i) built unpadded, padding set afterwards.
	ti := tpadBuild(t, 3, "", []string{"xabcx", "zzzzz"})
	ti.Padding = "$"
	tpadRequire(t, ti, "abc", []int{0}, "padding set after Add")

	// (ii) built padded, padding cleared afterwards.
	ti = tpadBuild(t, 3, "$", []string{"xabcx", "zzzzz"})
	ti.Padding = ""
	tpadRequire(t, ti, "abc", []int{0}, "padding cleared after Add")
}

func TestTrigramPaddingStoredGramCanMatchPattern(t *testing.T) {
	ti := tpadBuild(t, 3, "$", []string{"abc", "zzzzzz"})
	rgs, ok := ti.Trigrams["$ab"]
	if !ok || !rgs.IsSet(0) {
		t.Fatalf("Trigrams[\"$ab\"] = %v, want row group 0 set", rgs)
	}
	tpadRequire(t, ti, "$ab", []int{0}, "pattern equal to a padding gram")
}
