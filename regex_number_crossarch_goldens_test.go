//go:build regenerate_goldens

package gin

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// TestRegenerateRegexNumberCrossArchGoldens writes the fixture of the running
// CPU with the current builder. Run it once natively on arm64 and once as
// amd64 v1 (Rosetta on Apple silicon):
//
//	go test -tags regenerate_goldens -run TestRegenerateRegexNumberCrossArchGoldens .
//	GOARCH=amd64 GOAMD64=v1 go test -tags regenerate_goldens -run TestRegenerateRegexNumberCrossArchGoldens .
//
// The CPU is identified by the legacy parser bits: arm64 must reproduce the
// fused column and amd64 the plain (v1) column, so an amd64 v3 build fails.
func TestRegenerateRegexNumberCrossArchGoldens(t *testing.T) {
	class := regexNumberXArchLegacyClass(t)
	var builtOn string
	switch {
	case class == regexNumberXArchFused && runtime.GOARCH == "arm64":
		builtOn = "arm64"
	case class == regexNumberXArchPlain && runtime.GOARCH == "amd64":
		builtOn = "amd64-v1"
	default:
		t.Fatalf("GOARCH %s with legacy class %s has no fixture", runtime.GOARCH, class)
	}
	path := regexNumberXArchFixtures[builtOn]
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, mustEncodeUncompressed(t, regexNumberXArchBuild(t)), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Logf("wrote %s", path)
}
