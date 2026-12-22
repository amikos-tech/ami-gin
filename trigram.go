package gin

import (
	"math"
	"strings"
	"unicode/utf8"

	"github.com/RoaringBitmap/roaring/v2"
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
// N-1 times, where N is the gram size that the first Add records. Add stores
// the padding grams for each value that it indexes. Search adds no padding to
// the pattern, so a substring pattern finds the row group of a value that
// contains it (#125). A stored padding gram can still equal a pattern gram
// (padding "$", value "abc" stores "$ab"); that only adds candidate row groups.
// A padding that also occurs in the data or in patterns makes pruning weaker.
func WithPadding(pad string) NGramOption {
	return func(c *NGramConfig) error {
		c.Padding = pad
		return nil
	}
}

type TrigramIndex struct {
	Trigrams map[string]*RGSet
	// NumRGs is the row-group count that Add gives a new bitmap, and that
	// Search uses for an answer that holds no stored bitmap. A write alone does
	// not change what GINIndex.Evaluate returns (#140). After a raise, Add
	// widens a stored bitmap when the row group needs it. Encode refuses a
	// bitmap count above the header count.
	//
	// When a row group fits neither NumRGs nor the stored bitmap of a gram, Add
	// cannot store the row group for that gram, and the index remembers it.
	// Queries that cover that row group then return every row group, and Encode
	// refuses an index whose header count covers it, until the index is built
	// again.
	//
	// A bare Search is not covered while a row group that was added is at or
	// above NumRGs, for example after NumRGs was lowered, or when it was 0 from
	// the start. It can then lose row groups.
	NumRGs int
	// N is the gram size. The first Add call records it, also when that call
	// skips the value, and Decode records the stored N. A write to N before that
	// counts. After it, Add, Search and the query path ignore N, and Encode
	// refuses an N that differs from the record (#140). With a recorded size of
	// 0 or less, Add stores nothing and Search returns every row group.
	//
	// An index whose Trigrams were filled by hand, with no Add call and no
	// Decode, has no record. N then counts only if every stored gram has N
	// characters. Otherwise the size is unknown: Search returns every row group,
	// Encode refuses the index, and an Add stores nothing and makes that
	// permanent. With no record, a Search can read the length of every gram. For
	// a known size, one Add or a round trip through a file ends that cost.
	//
	// To change the gram size, or to replace Trigrams with grams of another
	// size, make a new TrigramIndex.
	N int
	// Padding is put on each side of each value that Add indexes, repeated N-1
	// times, where N is the recorded gram size, and Add stores the padding
	// grams. Search adds no padding to the pattern, so a substring pattern finds
	// the row group of a value that contains it (#125). A stored padding gram
	// can still equal a pattern gram (padding "$", value "abc" stores "$ab");
	// that only adds candidate row groups. A padding that also occurs in the
	// data or in patterns makes pruning weaker.
	Padding string
	// MinLength is the character count below which Add skips a value. Add uses
	// the smaller of MinLength and the recorded gram size (see N), because
	// Search looks up grams of the recorded size. A MinLength above the recorded
	// size thus acts as that size, and one at or below it keeps its behaviour
	// (#132). NewTrigramIndex sets MinLength to N. It is not encoded, so Decode
	// resets it to N.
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
	// The gram size record (#140), see gramSizeInUse. gramSize counts only when
	// gramSizeSet is true. It is 0 when gramSizeUnknown is true, and Add relies
	// on that.
	gramSizeSet     bool
	gramSizeUnknown bool
	// rgDropped and minDroppedRG record the lowest row group whose grams Add
	// could not store (#140), see incompleteWithin.
	rgDropped    bool
	minDroppedRG uint32
	gramSize     int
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

// gramSizeInUse returns the recorded gram size. With no record it returns N if
// every stored gram has N characters (#140). Otherwise the size is unknown: it
// returns 0 and known=false. Add, searchWithin and evaluateRegex rely on the 0:
// with it Add stores nothing and searchWithin returns every row group. It never
// writes, so Search and Encode may call it concurrently.
func (ti *TrigramIndex) gramSizeInUse() (n int, known bool) {
	if ti.gramSizeSet {
		return ti.gramSize, !ti.gramSizeUnknown
	}
	for gram := range ti.Trigrams {
		if utf8.RuneCountInString(gram) != ti.N {
			return 0, false
		}
	}
	return ti.N, true
}

func (ti *TrigramIndex) recordGramSize(n int) {
	ti.gramSize = n
	ti.gramSizeSet = true
}

// noteDroppedRG records that Add could not store a gram for rgID, and keeps the
// lowest such row group. Header counts are uint32, so no index has a row group
// that is negative or above that range.
func (ti *TrigramIndex) noteDroppedRG(rgID int) {
	if rgID < 0 || uint64(rgID) > math.MaxUint32 {
		return
	}
	if dropped := uint32(rgID); !ti.rgDropped || dropped < ti.minDroppedRG {
		ti.rgDropped, ti.minDroppedRG = true, dropped
	}
}

// incompleteWithin reports whether Add could not store a gram for one of the
// first numRGs row groups, so that an absent gram proves nothing (#140).
func (ti *TrigramIndex) incompleteWithin(numRGs int) bool {
	return ti.rgDropped && int64(ti.minDroppedRG) < int64(numRGs)
}

func (ti *TrigramIndex) Add(value string, rgID int) {
	// Record before any skip, so a later write to N changes nothing (#140).
	if !ti.gramSizeSet {
		n, known := ti.gramSizeInUse()
		ti.recordGramSize(n)
		ti.gramSizeUnknown = !known
	}
	n := ti.gramSize
	if n < 1 {
		return
	}
	runes := trigramLowerRunes(value)
	// Skip only below min(MinLength, n): a value with n or more characters
	// makes grams that Search looks up (#132).
	if len(runes) < min(ti.MinLength, n) {
		return
	}

	ngrams := ti.generateNGrams(runes, n)
	for _, ng := range ngrams {
		rgSet, ok := ti.Trigrams[ng]
		if !ok {
			// NewRGSet refuses a count of 0 or less.
			if ti.NumRGs <= 0 {
				ti.noteDroppedRG(rgID)
				continue
			}
			rgSet = MustNewRGSet(ti.NumRGs)
			ti.Trigrams[ng] = rgSet
		} else if rgID >= rgSet.NumRGs && rgID >= 0 && rgID < ti.NumRGs {
			// NumRGs was raised after this bitmap was made, or a hand-filled or
			// decoded bitmap was narrower from the start (#140).
			rgSet.NumRGs = ti.NumRGs
		}
		if rgID >= rgSet.NumRGs {
			ti.noteDroppedRG(rgID) // Set ignores this row group.
		}
		rgSet.Set(rgID)
	}
}

// Search returns the row groups that may hold pattern. It looks up the grams
// of the pattern itself and adds no padding: every gram that Search looks up
// for a substring of a stored value is an interior gram that Add stored (both
// use ngramsOf), while padded pattern grams need not be stored (#125).
func (ti *TrigramIndex) Search(pattern string) *RGSet {
	return ti.searchWithin(pattern, ti.NumRGs)
}

// searchWithin is Search with numRGs as the row-group count of each answer
// that holds no stored bitmap. The query path passes the header count, so a
// write to NumRGs does not change its answers (#140). It does not write to ti.
func (ti *TrigramIndex) searchWithin(pattern string, numRGs int) *RGSet {
	// Grams written with unknown tables cannot be matched safely.
	if !trigramUnicodeTokenSupported(ti.unicodeToken) {
		return allRGsWithin(numRGs)
	}
	// The writer skipped terms, so absent grams prove nothing (#111).
	if ti.minLengthUnsafe {
		return allRGsWithin(numRGs)
	}
	// Add could not store some grams, so absent grams prove nothing (#140).
	if ti.incompleteWithin(numRGs) {
		return allRGsWithin(numRGs)
	}
	n, _ := ti.gramSizeInUse()
	if n < 1 {
		return allRGsWithin(numRGs)
	}
	runes := trigramLowerRunes(pattern)
	if len(runes) < n {
		return allRGsWithin(numRGs)
	}

	ngrams := ngramsOf(runes, n)
	if len(ngrams) == 0 {
		return allRGsWithin(numRGs)
	}

	var result *RGSet
	for _, ng := range ngrams {
		rgSet, ok := ti.Trigrams[ng]
		if !ok {
			return noRGsWithin(numRGs)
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

// allRGsWithin and noRGsWithin give an empty set for a count of 0 or less.
// NoRGs panics on such a count, and AllRGs panics on a negative one (#140).
func allRGsWithin(n int) *RGSet {
	if n <= 0 {
		return RGSetFromRoaring(roaring.New(), 0)
	}
	return AllRGs(n)
}

func noRGsWithin(n int) *RGSet {
	if n <= 0 {
		return RGSetFromRoaring(roaring.New(), 0)
	}
	return NoRGs(n)
}

// generateNGrams returns the grams that Add stores for a value: the grams of
// the value with Padding repeated n-1 times on each side, or of the value
// alone when Padding is empty.
func (ti *TrigramIndex) generateNGrams(runes []rune, n int) []string {
	text := runes
	if ti.Padding != "" {
		padRunes := []rune(strings.Repeat(ti.Padding, n-1))
		text = make([]rune, 0, len(padRunes)*2+len(runes))
		text = append(text, padRunes...)
		text = append(text, runes...)
		text = append(text, padRunes...)
	}
	return ngramsOf(text, n)
}

// ngramsOf returns the distinct n-rune windows of text, in order, without
// grams that hold only whitespace, or only punctuation and symbol characters.
func ngramsOf(text []rune, n int) []string {
	if len(text) < n {
		return nil
	}

	seen := make(map[string]struct{})
	result := make([]string, 0, len(text)-n+1)

	for i := 0; i <= len(text)-n; i++ {
		gram := string(text[i : i+n])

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
