package gin

import (
	"math"
	"strings"
	"testing"
)

// TestRegexExtractIntStoredCompanionMatchesExported (#113, H6): for a
// table-independent pattern whose capture can be empty, the stored companion
// function that Normalized runs gives the same ok result and the same value
// bits as the exported RegexExtractInt, on an in-memory and on a decoded
// index. The control: a capture that the exported function rejects makes
// Normalized return every row group.
func TestRegexExtractIntStoredCompanionMatchesExported(t *testing.T) {
	const pattern = `^id-(.*)$`
	exported := RegexExtractInt(pattern, 1)

	rejected := []string{"1e3", "+5", "1_000", "0x10", "Inf", "NaN", "", "1" + strings.Repeat("0", 399)}
	accepted := map[string]float64{"-12.5": -12.5, "007": 7, "42": 42}
	// Row group i holds "id-"+docs[i]. The builder fails a document whose
	// capture the companion rejects, so every document holds an accepted one.
	docs := []string{"-12.5", "007", "42", "100"}
	acceptedRG := map[string]int{"-12.5": 0, "007": 1, "42": 2}
	allRGs := []int{0, 1, 2, 3}

	build := func() *GINIndex {
		cfg, err := NewConfig(WithRegexExtractIntTransformer("$.v", "num", pattern, 1))
		if err != nil {
			t.Fatalf("NewConfig: %v", err)
		}
		builder := mustNewBuilder(t, cfg, len(docs))
		for rg, raw := range docs {
			if err := builder.AddDocument(DocID(rg), []byte(`{"v":"id-`+raw+`"}`)); err != nil {
				t.Fatalf("AddDocument(%d, %q): %v", rg, raw, err)
			}
		}
		return builder.Finalize()
	}

	forEachVariant(t, build, func(t *testing.T, idx *GINIndex) {
		if degraded := idx.DegradedCompanions(); len(degraded) != 0 {
			t.Fatalf("DegradedCompanions() = %+v, want none", degraded)
		}
		pathID, ok := idx.pathLookup[representationTargetPath("$.v", "num")]
		if !ok {
			t.Fatalf("companion path not found")
		}
		companion, ok := idx.companionTransformers[pathID]
		if !ok || companion.fn == nil {
			t.Fatalf("stored companion function missing")
		}

		check := func(raw string) (any, bool) {
			t.Helper()
			wantV, wantOK := exported("id-" + raw)
			gotV, gotOK := callCompanionTransformer(companion.fn, "id-"+raw)
			if gotOK != wantOK {
				t.Fatalf("capture %.20q: stored ok = %v, exported ok = %v", raw, gotOK, wantOK)
			}
			if wantOK && math.Float64bits(gotV.(float64)) != math.Float64bits(wantV.(float64)) {
				t.Fatalf("capture %q: stored = %v, exported = %v", raw, gotV, wantV)
			}
			return wantV, wantOK
		}

		for _, raw := range rejected {
			if _, ok := check(raw); ok {
				t.Fatalf("capture %.20q: exported ok = true, want false", raw)
			}
			// Control: a rejected capture makes Normalized return every row group.
			requireRows(t, idx, EQ("$.v", Normalized("num", "id-"+raw)), allRGs)
		}
		for raw, want := range accepted {
			value, ok := check(raw)
			if !ok || value.(float64) != want {
				t.Fatalf("capture %q: exported = %v, %v, want %v, true", raw, value, ok, want)
			}
			rg := acceptedRG[raw]
			requireRows(t, idx, EQ("$.v", Normalized("num", "id-"+raw)), []int{rg})
			requireRows(t, idx, EQ("$.v", As("num", value)), []int{rg})
		}
	})
}
