package gin

import (
	"strings"

	"github.com/pkg/errors"
)

// defaultTrigramN is the gram size the builder and NewTrigramIndex use.
const defaultTrigramN = 3

type NGramConfig struct {
	N       int
	Padding string
}

type NGramOption func(*NGramConfig) error

func WithN(n int) NGramOption {
	return func(c *NGramConfig) error {
		if n < 2 {
			return errors.Errorf("n must be at least 2, got %d", n)
		}
		c.N = n
		return nil
	}
}

// WithPadding sets the padding that Add puts on each side of a value, repeated
// N-1 times. Add stores the padding grams for each value that it indexes.
// Search adds no padding to the pattern, so a substring pattern finds the row
// group of a value that contains it (#125). A stored padding gram can still
// equal a pattern gram (padding "$", value "abc" stores "$ab"); that only
// adds candidate row groups. A padding that also occurs in the data or in
// patterns makes pruning weaker.
func WithPadding(pad string) NGramOption {
	return func(c *NGramConfig) error {
		c.Padding = pad
		return nil
	}
}

type TrigramIndex struct {
	Trigrams map[string]*RGSet
	NumRGs   int
	N        int
	// Padding is put on each side of each value that Add indexes, repeated
	// N-1 times, and Add stores the padding grams. Search adds no padding to
	// the pattern, so a substring pattern finds the row group of a value that
	// contains it (#125). A stored padding gram can still equal a pattern gram
	// (padding "$", value "abc" stores "$ab"); that only adds candidate row
	// groups. A padding that also occurs in the data or in patterns makes
	// pruning weaker.
	Padding string
	// MinLength is the character count below which Add skips a value. Add
	// uses min(MinLength, N), because Search looks up N-character grams, so
	// a MinLength above N is treated as N and a MinLength at or below N
	// keeps its behaviour (#132). NewTrigramIndex sets it to N; it is not
	// encoded, so Decode resets it to N.
	MinLength int
	// unicodeToken is Decode's copy of GINIndex.trigramUnicodeToken, the
	// table version Search must honour; "" means trigramUnicodeVersion. The
	// index owns the serialized token; Encode refuses this copy when it is
	// foreign and differs from the index token (#99).
	unicodeToken string
	// minLengthUnsafe is set by Decode when the stored TrigramMinLength
	// exceeds this index's N: the writer skipped terms shorter than that
	// value, so a gram absent from Trigrams proves nothing (#111). Search
	// then returns every row group. Encode keeps the guard (see
	// validateTrigramMinLengthGuards).
	minLengthUnsafe bool
}

func NewTrigramIndex(numRGs int, opts ...NGramOption) (*TrigramIndex, error) {
	cfg := &NGramConfig{N: defaultTrigramN}
	for _, opt := range opts {
		if err := opt(cfg); err != nil {
			return nil, err
		}
	}
	return &TrigramIndex{
		Trigrams:  make(map[string]*RGSet),
		NumRGs:    numRGs,
		N:         cfg.N,
		Padding:   cfg.Padding,
		MinLength: cfg.N,
	}, nil
}

func MustNewTrigramIndex(numRGs int, opts ...NGramOption) *TrigramIndex {
	ti, err := NewTrigramIndex(numRGs, opts...)
	if err != nil {
		panic(err)
	}
	return ti
}

func (ti *TrigramIndex) Add(value string, rgID int) {
	runes := trigramLowerRunes(value)
	// Skip only below min(MinLength, N): a value with N or more characters
	// makes grams that Search looks up (#132).
	if len(runes) < min(ti.MinLength, ti.N) {
		return
	}

	ngrams := ti.generateNGrams(runes)
	for _, ng := range ngrams {
		if _, ok := ti.Trigrams[ng]; !ok {
			ti.Trigrams[ng] = MustNewRGSet(ti.NumRGs)
		}
		ti.Trigrams[ng].Set(rgID)
	}
}

// Search returns the row groups that may hold pattern. It looks up the grams
// of the pattern itself and adds no padding: every gram that Search looks up
// for a substring of a stored value is an interior gram that Add stored (both
// use ngramsOf), while padded pattern grams need not be stored (#125).
func (ti *TrigramIndex) Search(pattern string) *RGSet {
	// Grams written with unknown tables cannot be matched safely.
	if !trigramUnicodeTokenSupported(ti.unicodeToken) {
		return AllRGs(ti.NumRGs)
	}
	// The writer skipped terms, so absent grams prove nothing (#111).
	if ti.minLengthUnsafe {
		return AllRGs(ti.NumRGs)
	}
	runes := trigramLowerRunes(pattern)
	if len(runes) < ti.N {
		return AllRGs(ti.NumRGs)
	}

	ngrams := ti.ngramsOf(runes)
	if len(ngrams) == 0 {
		return AllRGs(ti.NumRGs)
	}

	var result *RGSet
	for _, ng := range ngrams {
		rgSet, ok := ti.Trigrams[ng]
		if !ok {
			return NoRGs(ti.NumRGs)
		}
		if result == nil {
			result = rgSet.Clone()
		} else {
			result = result.Intersect(rgSet)
		}
		if result.IsEmpty() {
			return result
		}
	}

	return result
}

// generateNGrams returns the grams that Add stores for a value: the grams of
// the value with Padding repeated N-1 times on each side, or of the value
// alone when Padding is empty.
func (ti *TrigramIndex) generateNGrams(runes []rune) []string {
	text := runes
	if ti.Padding != "" {
		padRunes := []rune(strings.Repeat(ti.Padding, ti.N-1))
		text = make([]rune, 0, len(padRunes)*2+len(runes))
		text = append(text, padRunes...)
		text = append(text, runes...)
		text = append(text, padRunes...)
	}
	return ti.ngramsOf(text)
}

// ngramsOf returns the distinct N-rune windows of text, in order, without
// grams that hold only whitespace, or only punctuation and symbol characters.
func (ti *TrigramIndex) ngramsOf(text []rune) []string {
	if len(text) < ti.N {
		return nil
	}

	seen := make(map[string]struct{})
	result := make([]string, 0, len(text)-ti.N+1)

	for i := 0; i <= len(text)-ti.N; i++ {
		gram := string(text[i : i+ti.N])

		if isWhitespaceOnly(gram) || isPunctuationOnly(gram) {
			continue
		}

		if _, ok := seen[gram]; !ok {
			seen[gram] = struct{}{}
			result = append(result, gram)
		}
	}

	return result
}

func (ti *TrigramIndex) TrigramCount() int {
	return len(ti.Trigrams)
}

func isWhitespaceOnly(s string) bool {
	for _, r := range s {
		if !trigramIsSpace(r) {
			return false
		}
	}
	return true
}

func isPunctuationOnly(s string) bool {
	for _, r := range s {
		if !trigramIsPunctOrSymbol(r) {
			return false
		}
	}
	return true
}

func GenerateNGrams(text string, n int, opts ...NGramOption) ([]string, error) {
	cfg := &NGramConfig{N: n}
	for _, opt := range opts {
		if err := opt(cfg); err != nil {
			return nil, err
		}
	}

	runes := trigramLowerRunes(text)

	if cfg.Padding != "" {
		padRunes := []rune(strings.Repeat(cfg.Padding, n-1))
		padded := make([]rune, 0, len(padRunes)*2+len(runes))
		padded = append(padded, padRunes...)
		padded = append(padded, runes...)
		padded = append(padded, padRunes...)
		runes = padded
	}

	if len(runes) < n {
		return nil, nil
	}

	seen := make(map[string]struct{})
	result := make([]string, 0, len(runes)-n+1)

	for i := 0; i <= len(runes)-n; i++ {
		gram := string(runes[i : i+n])
		if isWhitespaceOnly(gram) || isPunctuationOnly(gram) {
			continue
		}
		if _, ok := seen[gram]; !ok {
			seen[gram] = struct{}{}
			result = append(result, gram)
		}
	}

	return result, nil
}

func GenerateTrigrams(text string) []string {
	result, _ := GenerateNGrams(text, 3)
	return result
}

func GenerateBigrams(text string) []string {
	result, _ := GenerateNGrams(text, 2)
	return result
}

func ExtractTrigrams(s string) []string {
	return GenerateTrigrams(s)
}
