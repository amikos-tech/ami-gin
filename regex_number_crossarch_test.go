package gin

import (
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"
)

// Cross-architecture fixtures for RegexExtractInt (#113). See
// testdata/regex-number-crossarch/README.md for how to regenerate them and how
// to run these tests as amd64 v1 on an arm64 machine.
//
// Before #113 the stored RegexExtractInt closure parsed captures with a
// float64 multiply-add loop that the compiler fuses (FMA) on arm64 but not on
// amd64 v1. The captures below are the six inputs of spike 009 that gave other
// bits on the two CPUs: an index built on one CPU pruned all six matching row
// groups under EQ(path, Normalized(alias, raw)) on the other. The last two
// captures are controls that are exact on every CPU.
const (
	regexNumberXArchPath    = "$.v"
	regexNumberXArchAlias   = "num"
	regexNumberXArchPattern = `id-([0-9.]+)`

	// Legacy parser classes: fused multiply-add (arm64) or not (amd64 v1).
	regexNumberXArchFused = "fused"
	regexNumberXArchPlain = "plain"
)

var regexNumberXArchFixtures = map[string]string{
	"arm64":    filepath.Join("testdata", "regex-number-crossarch", "built-arm64.gin"),
	"amd64-v1": filepath.Join("testdata", "regex-number-crossarch", "built-amd64-v1.gin"),
}

// regexNumberXArchCaptures holds each capture with the bits of the pre-#113
// parser (legacyParseFloatSimple) with fused multiply-add (arm64) and without
// it (amd64 v1), and the strconv.ParseFloat bits, which are the same on every
// CPU. The literals come from the spike 009 emit runs on darwin/arm64 and on
// darwin/amd64 GOAMD64=v1 (Rosetta).
var regexNumberXArchCaptures = []struct {
	capture   string
	fusedBits uint64 // legacy parser, arm64
	plainBits uint64 // legacy parser, amd64 v1
	strconv   uint64
	control   bool
}{
	{"420281821839401099298", 0x4436c894fa36e385, 0x4436c894fa36e382, 0x4436c894fa36e383, false},
	{"680990206726366429722", 0x444275519c7d0a74, 0x444275519c7d0a73, 0x444275519c7d0a73, false},
	{"536830568294425611165", 0x443d1a054d9d1051, 0x443d1a054d9d1050, 0x443d1a054d9d1051, false},
	{"0.350123697234470738", 0x3fd6686d394b4e5b, 0x3fd6686d394b4e5c, 0x3fd6686d394b4e5b, false},
	{"0.446663016422574685", 0x3fdc962079f787e5, 0x3fdc962079f787e4, 0x3fdc962079f787e4, false},
	{"0.324730154442535138", 0x3fd4c860fc56c413, 0x3fd4c860fc56c414, 0x3fd4c860fc56c413, false},
	{"12345", 0x40c81c8000000000, 0x40c81c8000000000, 0x40c81c8000000000, true},
	{"6.5", 0x401a000000000000, 0x401a000000000000, 0x401a000000000000, true},
}

// regexNumberXArchBuild builds one row group per capture with the current
// builder, the way spike 009 did: document i is {"v":"id-<capture i>"}.
func regexNumberXArchBuild(t *testing.T) *GINIndex {
	t.Helper()
	raws := make([]string, len(regexNumberXArchCaptures))
	for i, c := range regexNumberXArchCaptures {
		raws[i] = c.capture
	}
	return regexNumberParityIndex(t, regexNumberXArchPattern, raws)
}

// regexNumberXArchLegacyClass reports which legacy column the running binary
// reproduces: regexNumberXArchFused (arm64, amd64 v3) or regexNumberXArchPlain (amd64 v1). It fails if the
// live legacy parser matches neither column, so the control cannot pass on a
// CPU it does not describe.
func regexNumberXArchLegacyClass(t *testing.T) string {
	t.Helper()
	fused, plain := true, true
	for _, c := range regexNumberXArchCaptures {
		got, err := legacyParseFloatSimple(c.capture)
		if err != nil {
			t.Fatalf("legacyParseFloatSimple(%q): %v", c.capture, err)
		}
		bits := math.Float64bits(got)
		fused = fused && bits == c.fusedBits
		plain = plain && bits == c.plainBits
	}
	switch {
	case fused:
		return regexNumberXArchFused
	case plain:
		return regexNumberXArchPlain
	default:
		t.Fatalf("legacyParseFloatSimple on %s matches neither the arm64 nor the amd64 v1 column", runtime.GOARCH)
		return ""
	}
}

// regexNumberXArchRequireKept asserts that EQ(Normalized(raw)) and
// EQ(As(strconv value)) keep exactly row group i for every capture. An exact
// set (not IsSet) also fails a fail-open AllRGs answer.
func regexNumberXArchRequireKept(t *testing.T, idx *GINIndex) {
	t.Helper()
	if degraded := idx.DegradedCompanions(); len(degraded) != 0 {
		t.Fatalf("DegradedCompanions() = %+v, want none", degraded)
	}
	for rg, c := range regexNumberXArchCaptures {
		requireRows(t, idx, EQ(regexNumberXArchPath, Normalized(regexNumberXArchAlias, "id-"+c.capture)), []int{rg})
		requireRows(t, idx, EQ(regexNumberXArchPath, As(regexNumberXArchAlias, math.Float64frombits(c.strconv))), []int{rg})
	}
}

// TestRegexExtractIntCrossArchFixtures (#113, H3): an index built on arm64 and
// an index built on amd64 GOAMD64=v1 decode on the running CPU, and EQ with
// Normalized(alias, raw) keeps exactly the matching row group for each of the
// six spike 009 captures and both controls. On arm64 the amd64 v1 fixture is
// the cross-architecture case; run as amd64 v1 (see the README) the arm64
// fixture is.
func TestRegexExtractIntCrossArchFixtures(t *testing.T) {
	class := regexNumberXArchLegacyClass(t)
	for builtOn, path := range regexNumberXArchFixtures {
		t.Run("built-"+builtOn, func(t *testing.T) {
			cross := (builtOn == "arm64") != (class == regexNumberXArchFused)
			t.Logf("fixture built on %s, queried on %s (legacy class %s), cross-architecture = %v", builtOn, runtime.GOARCH, class, cross)
			idx, err := Decode(readTestFile(t, path))
			if err != nil {
				t.Fatalf("Decode(%s): %v", path, err)
			}
			regexNumberXArchRequireKept(t, idx)
		})
	}
}

// TestRegexExtractIntCrossArchRoundTrip builds the same index on the running
// CPU, writes it to a temp file, reads it back, decodes and queries it.
func TestRegexExtractIntCrossArchRoundTrip(t *testing.T) {
	built := regexNumberXArchBuild(t)
	regexNumberXArchRequireKept(t, built)

	file := filepath.Join(t.TempDir(), "built-"+runtime.GOARCH+".gin")
	if err := os.WriteFile(file, mustEncodeUncompressed(t, built), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	decoded, err := Decode(readTestFile(t, file))
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	regexNumberXArchRequireKept(t, decoded)
}

// TestRegexExtractIntCrossArchLegacyControl reconstructs the pre-#113 failure
// in the suite. The index stores the legacy values of the other CPU (via a
// custom transformer that returns the committed bits), and the query sends
// the value the legacy parser gives on the running CPU, which is what the old
// Normalized did. It must prune all six divergent row groups and keep both
// controls. The same index queried with the other CPU's own legacy values
// keeps every row group, so the pruning comes from the bits alone. The real
// run against origin/main is the spike 009 harness, not this test.
func TestRegexExtractIntCrossArchLegacyControl(t *testing.T) {
	class := regexNumberXArchLegacyClass(t)
	stored := make(map[string]float64, len(regexNumberXArchCaptures))
	for _, c := range regexNumberXArchCaptures {
		other := c.fusedBits
		if class == regexNumberXArchFused {
			other = c.plainBits
		}
		stored["id-"+c.capture] = math.Float64frombits(other)
	}
	otherCPU := func(value any) (any, bool) {
		f, ok := stored[value.(string)]
		return f, ok
	}
	cfg, err := NewConfig(WithCustomTransformer(regexNumberXArchPath, regexNumberXArchAlias, otherCPU))
	if err != nil {
		t.Fatalf("NewConfig: %v", err)
	}
	builder := mustNewBuilder(t, cfg, len(regexNumberXArchCaptures))
	for rg, c := range regexNumberXArchCaptures {
		if err := builder.AddDocument(DocID(rg), []byte(`{"v":"id-`+c.capture+`"}`)); err != nil {
			t.Fatalf("AddDocument(%d): %v", rg, err)
		}
	}
	idx := builder.Finalize()

	pruned, kept := 0, 0
	for rg, c := range regexNumberXArchCaptures {
		local, err := legacyParseFloatSimple(c.capture)
		if err != nil {
			t.Fatalf("legacyParseFloatSimple(%q): %v", c.capture, err)
		}
		want := []int{}
		if c.control {
			want = []int{rg}
			kept++
		} else {
			pruned++
		}
		requireRows(t, idx, EQ(regexNumberXArchPath, As(regexNumberXArchAlias, local)), want)
		requireRows(t, idx, EQ(regexNumberXArchPath, As(regexNumberXArchAlias, stored["id-"+c.capture])), []int{rg})
	}
	if pruned != 6 || kept != 2 {
		t.Fatalf("legacy control: %d divergent and %d control row groups, want 6 and 2", pruned, kept)
	}
	t.Logf("legacy control on %s (class %s): %d of 6 divergent row groups pruned, %d of 2 controls kept", runtime.GOARCH, class, pruned, kept)
}

// TestRegexExtractIntCrossArchCaptureBits checks the committed strconv column
// and that every divergent capture really differs between the two legacy
// columns, so the fixtures exercise the spike 009 divergence.
func TestRegexExtractIntCrossArchCaptureBits(t *testing.T) {
	for _, c := range regexNumberXArchCaptures {
		ref, err := strconv.ParseFloat(c.capture, 64)
		if err != nil {
			t.Fatalf("strconv.ParseFloat(%q): %v", c.capture, err)
		}
		if bits := math.Float64bits(ref); bits != c.strconv {
			t.Fatalf("strconv.ParseFloat(%q) bits = %#x, table %#x", c.capture, bits, c.strconv)
		}
		if got, ok := parseRegexNumber(c.capture); !ok || math.Float64bits(got) != c.strconv {
			t.Fatalf("parseRegexNumber(%q) = %v, %v, want bits %#x", c.capture, got, ok, c.strconv)
		}
		if diverges := c.fusedBits != c.plainBits; diverges == c.control {
			t.Fatalf("capture %q: legacy columns differ = %v, control = %v", c.capture, diverges, c.control)
		}
	}
}
