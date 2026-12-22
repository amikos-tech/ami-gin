package gin

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pkg/errors"
)

// Regression tests for #147: Decode drops the trigram index of a path whose
// stored grams do not all have N characters. See
// testdata/trigram-n-mismatch/README.md for the files of an older writer.

func tnmLoad(t *testing.T, name string) *GINIndex {
	t.Helper()
	idx, err := Decode(readTestFile(t, filepath.Join("testdata", "trigram-n-mismatch", name)))
	if err != nil {
		t.Fatalf("Decode(%s): %v", name, err)
	}
	return idx
}

// tnmWriteN sets N and the recorded gram size, so Encode accepts the index as
// a writer without the #140 checks did.
func tnmWriteN(ti *TrigramIndex, n int) {
	ti.N = n
	ti.recordGramSize(n, true)
}

func tnmRequireDropped(t *testing.T, idx *GINIndex, path string) {
	t.Helper()
	if ti, ok := idx.TrigramIndexes[requirePathID(t, idx, path)]; ok {
		t.Errorf("trigram index of %s is present with N=%d, want it dropped", path, ti.N)
	}
}

func TestTrigramNMismatchLegacyFile(t *testing.T) {
	all := []int{0, 1, 2, 3}
	decoded := tnmLoad(t, "legacy-n3to4.gin")
	for name, idx := range map[string]*GINIndex{"decoded": decoded, "encoded again": mustRoundTripIndex(t, decoded)} {
		t.Run(name, func(t *testing.T) {
			tnmRequireDropped(t, idx, "$.s")
			requireRows(t, idx, Contains("$.s", "hello"), all)
			requireRows(t, idx, Regex("$.s", "hello.*"), all)

			// Other operators and other paths keep pruning.
			requireRows(t, idx, EQ("$.s", "hello world"), []int{0})
			requireRows(t, idx, Contains("$.t", "alpha"), []int{0, 2})
			requireRows(t, idx, Regex("$.t", "gamma|delta"), []int{1, 3})
		})
	}
}

func TestTrigramNMismatchLegacyPaddedFileKeepsPruning(t *testing.T) {
	idx := tnmLoad(t, "legacy-padded.gin")
	requireRows(t, idx, Contains("$.s", "hello"), []int{0, 3})
	requireRows(t, idx, Regex("$.s", "日本語.*"), []int{2})
}

func TestTrigramNMismatchDropsIndex(t *testing.T) {
	tests := []struct {
		name  string
		n     int
		build func(ti *TrigramIndex)
	}{
		{"N raised", 3, func(ti *TrigramIndex) {
			ti.Add("abcd", 0)
			tnmWriteN(ti, 4)
		}},
		{"N lowered", 4, func(ti *TrigramIndex) {
			ti.Add("abcd", 0)
			tnmWriteN(ti, 3)
		}},
		{"mixed sizes", 3, func(ti *TrigramIndex) {
			ti.Add("abcd", 0)
			tnmWriteN(ti, 4)
			ti.Add("abcdefgh", 4)
		}},
		// Three bytes, but one character.
		{"one wrong gram, N bytes long", 3, func(ti *TrigramIndex) {
			ti.Add("abcdefgh", 4)
			ti.Trigrams["日"] = MustNewRGSet(ti.NumRGs)
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ti := tpelNew(t, WithN(tt.n))
			tt.build(ti)
			idx, _ := tpelIndex(t, ti)

			decoded := mustRoundTripIndex(t, idx)
			for _, idx := range []*GINIndex{decoded, mustRoundTripIndex(t, decoded)} {
				tnmRequireDropped(t, idx, "$.s")
				requireRows(t, idx, Contains("$.s", "abcd"), tmlAllRGs)
				requireRows(t, idx, Regex("$.s", "abcd"), tmlAllRGs)
				requireRows(t, idx, EQ("$.s", "abcd"), []int{0})
			}
		})
	}
}

// The drop also covers an index that has the guards of #111 and #99.
func TestTrigramNMismatchWithOtherGuards(t *testing.T) {
	ti := tpelNew(t)
	ti.Add("abcd", 0)
	tnmWriteN(ti, 4)
	idx, _ := tpelIndex(t, ti)
	idx.Config.TrigramMinLength = 5
	idx.trigramUnicodeToken = trigramUnicodeForeignToken

	decoded := mustRoundTripIndex(t, idx)
	for _, idx := range []*GINIndex{decoded, mustRoundTripIndex(t, decoded)} {
		tnmRequireDropped(t, idx, "$.s")
		requireRows(t, idx, Contains("$.s", "abcd"), tmlAllRGs)
		requireRows(t, idx, EQ("$.s", "abcd"), []int{0})
		if version, _ := idx.TrigramUnicodeVersion(); version != trigramUnicodeForeignToken {
			t.Errorf("TrigramUnicodeVersion() = %q, want %q", version, trigramUnicodeForeignToken)
		}
	}
}

func TestTrigramNMismatchKeepsHealthyIndex(t *testing.T) {
	const value = "abcdefgh日本語éßabcdefgh"
	for _, n := range []int{3, 4, 20} {
		for _, padding := range []string{"", "$", "日", "ab", "\xff"} {
			t.Run(fmt.Sprintf("N=%d padding %q", n, padding), func(t *testing.T) {
				ti := tpelNew(t, WithN(n), WithPadding(padding))
				ti.Add(value, 1)
				idx, pathID := tpelIndex(t, ti)
				encoded, err := Encode(idx)
				if err != nil {
					t.Fatalf("Encode: %v", err)
				}
				decoded, err := Decode(encoded)
				if err != nil {
					t.Fatalf("Decode: %v", err)
				}
				if decoded.TrigramIndexes[pathID] == nil {
					t.Error("Decode dropped a healthy trigram index")
				}
				requireRows(t, decoded, Contains("$.s", value), []int{1})
				again, err := Encode(decoded)
				if err != nil {
					t.Fatalf("second Encode: %v", err)
				}
				if !bytes.Equal(again, encoded) {
					t.Error("the bytes changed after Decode and Encode")
				}
			})
		}
	}
}

// A damaged section must still count for the duplicate path check.
func TestTrigramNMismatchDuplicatePathRejected(t *testing.T) {
	ti := tpelNew(t)
	ti.Add("abcd", 0)
	tnmWriteN(ti, 4)
	idx := NewGINIndex()
	idx.Header.NumRowGroups = uint32(ti.NumRGs)
	idx.TrigramIndexes[7] = ti

	var buf bytes.Buffer
	if err := writeTrigramIndexes(&buf, idx); err != nil {
		t.Fatalf("writeTrigramIndexes: %v", err)
	}
	section := buf.Bytes()[4:] // after the path count
	twice := binary.LittleEndian.AppendUint32(nil, 2)
	twice = append(append(twice, section...), section...)

	got := NewGINIndex()
	got.Header.NumRowGroups = uint32(ti.NumRGs)
	err := readTrigramIndexes(bytes.NewReader(twice), got)
	if !errors.Is(err, ErrInvalidFormat) || !strings.Contains(err.Error(), "duplicate") {
		t.Errorf("readTrigramIndexes error = %v, want ErrInvalidFormat for a duplicate path", err)
	}
}

// A damaged section must still count for the path reference check.
func TestTrigramNMismatchUnknownPathRejected(t *testing.T) {
	ti := tpelNew(t)
	ti.Add("abcd", 0)
	tnmWriteN(ti, 4)
	idx, pathID := tpelIndex(t, ti)
	encoded, err := EncodeWithLevel(idx, CompressionNone)
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}

	var section bytes.Buffer
	if err := writeTrigramIndexes(&section, idx); err != nil {
		t.Fatalf("writeTrigramIndexes: %v", err)
	}
	at := bytes.Index(encoded, section.Bytes())
	if at < 0 {
		t.Fatal("trigram section not found in the encoded index")
	}
	at += 4 // the path count
	if got := binary.LittleEndian.Uint16(encoded[at:]); got != pathID {
		t.Fatalf("path ID in the section = %d, want %d", got, pathID)
	}
	binary.LittleEndian.PutUint16(encoded[at:], 999)

	if _, err := Decode(encoded); !errors.Is(err, ErrInvalidFormat) {
		t.Errorf("Decode error = %v, want ErrInvalidFormat for an unknown path", err)
	}
}
