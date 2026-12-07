package main

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/parquet-go/parquet-go"

	gin "github.com/amikos-tech/ami-gin"
)

type cliTestRecord struct {
	ID         int64  `parquet:"id"`
	Attributes string `parquet:"attributes"`
}

const windowsOS = "windows"

func createCLIParquetFile(t *testing.T, path string, records []cliTestRecord) {
	t.Helper()

	f, err := os.Create(path)
	if err != nil {
		t.Fatalf("create parquet file: %v", err)
	}
	defer f.Close()

	writer := parquet.NewGenericWriter[cliTestRecord](f,
		parquet.MaxRowsPerRowGroup(1),
	)

	for _, record := range records {
		if _, err := writer.Write([]cliTestRecord{record}); err != nil {
			t.Fatalf("write parquet record: %v", err)
		}
	}

	if err := writer.Close(); err != nil {
		t.Fatalf("close parquet writer: %v", err)
	}
}

func TestFinalizeExperimentIndexResultWrapsBuilderErr(t *testing.T) {
	tragicErr := errors.New("simulated tragic failure")

	result, err := finalizeExperimentIndexResult(nil, tragicErr, experimentBuildResult{})
	if result.idx != nil {
		t.Fatalf("finalizeExperimentIndexResult() index = %v, want nil", result.idx)
	}
	if err == nil {
		t.Fatal("finalizeExperimentIndexResult() error = nil, want error")
	}
	if !errors.Is(err, tragicErr) {
		t.Fatalf("finalizeExperimentIndexResult() error = %v, want wrapped builder error", err)
	}
	if !strings.Contains(err.Error(), "finalize experiment index") {
		t.Fatalf("finalizeExperimentIndexResult() error = %v, want experiment finalize context", err)
	}
}

func TestRunParseErrorHelper(t *testing.T) {
	helper := os.Getenv("GIN_INDEX_PARSE_HELPER")
	if helper == "" {
		return
	}

	var stdout bytes.Buffer
	var stderr bytes.Buffer
	args := []string{"-definitely-invalid-flag"}

	var code int
	switch helper {
	case commandBuild:
		code = runBuild(args, &stdout, &stderr)
	case commandQuery:
		code = runQuery(args, &stdout, &stderr)
	case commandInfo:
		code = runInfo(args, &stdout, &stderr)
	case commandExtract:
		code = runExtract(args, &stdout, &stderr)
	case commandExperiment:
		code = runExperiment(args, bytes.NewReader(nil), &stdout, &stderr)
	default:
		t.Fatalf("unknown helper command %q", helper)
	}

	_, _ = os.Stdout.Write(stdout.Bytes())
	_, _ = os.Stderr.Write(stderr.Bytes())
	os.Exit(code)
}

func buildAdaptiveCLIInfoIndex(t *testing.T) *gin.GINIndex {
	t.Helper()

	config := gin.DefaultConfig()
	config.CardinalityThreshold = 3
	config.AdaptiveMinRGCoverage = 2
	config.AdaptivePromotedTermCap = 8
	config.AdaptiveCoverageCeiling = 0.75
	config.AdaptiveBucketCount = 16

	builder, err := gin.NewBuilder(config, 6)
	if err != nil {
		t.Fatalf("NewBuilder: %v", err)
	}

	docs := []struct {
		rgID int
		json string
	}{
		{rgID: 0, json: `{"field":"hot"}`},
		{rgID: 1, json: `{"field":"hot"}`},
		{rgID: 2, json: `{"field":"tail_2"}`},
		{rgID: 3, json: `{"field":"tail_3"}`},
		{rgID: 4, json: `{"field":"tail_4"}`},
		{rgID: 5, json: `{"field":"tail_5"}`},
	}
	for _, doc := range docs {
		if err := builder.AddDocument(gin.DocID(doc.rgID), []byte(doc.json)); err != nil {
			t.Fatalf("AddDocument(rg=%d): %v", doc.rgID, err)
		}
	}

	return builder.Finalize()
}

func TestParsePredicateSupportedOperators(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		input     string
		predicate gin.Predicate
	}{
		{
			name:      "regex",
			input:     `$.brand REGEX "Toyota|Tesla"`,
			predicate: gin.Predicate{Path: "$.brand", Operator: gin.OpRegex, Value: "Toyota|Tesla"},
		},
		{
			name:      "regex with equals",
			input:     `$.brand REGEX "a=b"`,
			predicate: gin.Predicate{Path: "$.brand", Operator: gin.OpRegex, Value: "a=b"},
		},
		{
			name:      "regex lowercase",
			input:     `$.brand regex "Toyota|Tesla"`,
			predicate: gin.Predicate{Path: "$.brand", Operator: gin.OpRegex, Value: "Toyota|Tesla"},
		},
		{
			name:      "contains",
			input:     `$.message CONTAINS "warn"`,
			predicate: gin.Predicate{Path: "$.message", Operator: gin.OpContains, Value: "warn"},
		},
		{
			name:      "contains with equals",
			input:     `$.message CONTAINS "a=b"`,
			predicate: gin.Predicate{Path: "$.message", Operator: gin.OpContains, Value: "a=b"},
		},
		{
			name:      "contains mixed case",
			input:     `$.message CoNtAiNs "warn"`,
			predicate: gin.Predicate{Path: "$.message", Operator: gin.OpContains, Value: "warn"},
		},
		{
			name:      "in list",
			input:     `$.count IN (1, 2, "three")`,
			predicate: gin.Predicate{Path: "$.count", Operator: gin.OpIN, Value: []any{float64(1), float64(2), "three"}},
		},
		{
			name:      "not in list",
			input:     `$.count NOT IN (1, 2, "three")`,
			predicate: gin.Predicate{Path: "$.count", Operator: gin.OpNIN, Value: []any{float64(1), float64(2), "three"}},
		},
		{
			name:      "not in lowercase",
			input:     `$.count not in (1, 2, "three")`,
			predicate: gin.Predicate{Path: "$.count", Operator: gin.OpNIN, Value: []any{float64(1), float64(2), "three"}},
		},
		{
			name:      "is null",
			input:     `$.deleted_at IS NULL`,
			predicate: gin.IsNull("$.deleted_at"),
		},
		{
			name:      "is not null",
			input:     `$.deleted_at IS NOT NULL`,
			predicate: gin.IsNotNull("$.deleted_at"),
		},
		{
			name:      "is null mixed case",
			input:     `$.deleted_at Is Null`,
			predicate: gin.IsNull("$.deleted_at"),
		},
		{
			name:      "is not null mixed case",
			input:     `$.deleted_at Is Not Null`,
			predicate: gin.IsNotNull("$.deleted_at"),
		},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := parsePredicate(tt.input)
			if err != nil {
				t.Fatalf("parsePredicate(%q) returned error: %v", tt.input, err)
			}

			if got.Path != tt.predicate.Path {
				t.Fatalf("parsePredicate(%q) path = %q, want %q", tt.input, got.Path, tt.predicate.Path)
			}
			if got.Operator != tt.predicate.Operator {
				t.Fatalf("parsePredicate(%q) operator = %v, want %v", tt.input, got.Operator, tt.predicate.Operator)
			}
			if !reflect.DeepEqual(got.Value, tt.predicate.Value) {
				t.Fatalf("parsePredicate(%q) value = %#v, want %#v", tt.input, got.Value, tt.predicate.Value)
			}
		})
	}
}

func TestParsePredicateRejectsMalformedInput(t *testing.T) {
	t.Parallel()

	tests := []string{
		``,
		`$.brand REGEX`,
		`$.message CONTAINS`,
		`$.count NOT IN`,
		`$.deleted_at IS`,
	}

	for _, input := range tests {
		input := input
		t.Run(input, func(t *testing.T) {
			t.Parallel()

			_, err := parsePredicate(input)
			if err == nil {
				t.Fatalf("parsePredicate(%q) returned nil error", input)
			}
		})
	}
}

func TestParsePredicateRejectsUnsupportedJSONPath(t *testing.T) {
	t.Parallel()

	tests := []string{
		`$.items[0] = "x"`,
		`$..name = "alice"`,
	}

	for _, input := range tests {
		input := input
		t.Run(input, func(t *testing.T) {
			t.Parallel()

			_, err := parsePredicate(input)
			if err == nil {
				t.Fatalf("parsePredicate(%q) returned nil error", input)
			}
		})
	}
}

func TestParsePredicateRegexRoundTrip(t *testing.T) {
	t.Parallel()

	builder, err := gin.NewBuilder(gin.DefaultConfig(), 2)
	if err != nil {
		t.Fatalf("NewBuilder: %v", err)
	}
	if err := builder.AddDocument(0, []byte(`{"brand":"Toyota Corolla"}`)); err != nil {
		t.Fatalf("AddDocument(0): %v", err)
	}
	if err := builder.AddDocument(1, []byte(`{"brand":"Ford Mustang"}`)); err != nil {
		t.Fatalf("AddDocument(1): %v", err)
	}

	idx := builder.Finalize()

	pred, err := parsePredicate(`$.brand REGEX "Toy.*"`)
	if err != nil {
		t.Fatalf("parsePredicate: %v", err)
	}

	result := idx.Evaluate([]gin.Predicate{pred})
	if got := result.ToSlice(); !reflect.DeepEqual(got, []int{0}) {
		t.Fatalf("regex round trip = %v, want [0]", got)
	}

	pred, err = parsePredicate(`$.brand REGEX "Ford.*"`)
	if err != nil {
		t.Fatalf("parsePredicate: %v", err)
	}

	result = idx.Evaluate([]gin.Predicate{pred})
	if got := result.ToSlice(); !reflect.DeepEqual(got, []int{1}) {
		t.Fatalf("regex round trip = %v, want [1]", got)
	}
}

func TestPathInfoReportsAdaptiveMode(t *testing.T) {
	t.Parallel()

	config := gin.DefaultConfig()
	config.CardinalityThreshold = 10
	config.AdaptivePromotedTermCap = 64
	config.AdaptiveBucketCount = 128

	idx := gin.NewGINIndex()
	idx.Config = &config
	idx.Header.NumRowGroups = 8
	idx.Header.NumDocs = 16
	idx.Header.NumPaths = 3
	idx.Header.CardinalityThresh = config.CardinalityThreshold
	idx.PathDirectory = []gin.PathEntry{
		{PathID: 0, PathName: "$.exact", ObservedTypes: gin.TypeString, Cardinality: 3, Mode: gin.PathModeClassic},
		{PathID: 1, PathName: "$.bloom", ObservedTypes: gin.TypeString, Cardinality: 120, Mode: gin.PathModeBloomOnly},
		{PathID: 2, PathName: "$.adaptive", ObservedTypes: gin.TypeString, Cardinality: 240, Mode: gin.PathModeAdaptiveHybrid, AdaptivePromotedTerms: 5, AdaptiveBucketCount: 128},
	}

	var buf bytes.Buffer
	writeIndexInfo(&buf, idx)
	out := buf.String()

	for _, want := range []string{
		"mode=exact",
		"mode=bloom-only",
		"mode=adaptive-hybrid",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("writeIndexInfo output missing %q:\n%s", want, out)
		}
	}
}

func TestCLIInfoShowsAdaptiveSummary(t *testing.T) {
	t.Parallel()

	idx := buildAdaptiveCLIInfoIndex(t)

	var buf bytes.Buffer
	writeIndexInfo(&buf, idx)
	out := buf.String()

	for _, want := range []string{
		"mode=adaptive-hybrid",
		"promoted=1",
		"buckets=16",
		"threshold=3",
		"cap=8",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("writeIndexInfo output missing %q:\n%s", want, out)
		}
	}
}

func TestPathInfoDerivesAdaptiveSummaryFromSection(t *testing.T) {
	t.Parallel()

	config := gin.DefaultConfig()
	config.CardinalityThreshold = 3
	config.AdaptivePromotedTermCap = 8

	adaptive, err := gin.NewAdaptiveStringIndex(
		[]string{"hot", "warm"},
		[]*gin.RGSet{gin.MustNewRGSet(4), gin.MustNewRGSet(4)},
		[]*gin.RGSet{gin.MustNewRGSet(4), gin.MustNewRGSet(4), gin.MustNewRGSet(4), gin.MustNewRGSet(4)},
	)
	if err != nil {
		t.Fatalf("NewAdaptiveStringIndex() error = %v", err)
	}

	idx := gin.NewGINIndex()
	idx.Config = &config
	idx.Header.CardinalityThresh = 3
	idx.AdaptiveStringIndexes[0] = adaptive

	info := formatPathInfo(idx, gin.PathEntry{
		PathID:        0,
		PathName:      "$.adaptive",
		ObservedTypes: gin.TypeString,
		Cardinality:   42,
		Mode:          gin.PathModeAdaptiveHybrid,
	})

	for _, want := range []string{"promoted=2", "buckets=4", "threshold=3", "cap=8"} {
		if !strings.Contains(info, want) {
			t.Fatalf("formatPathInfo() missing %q in %q", want, info)
		}
	}
}

func TestPathInfoOmitsAdaptiveSummaryOutsideAdaptiveMode(t *testing.T) {
	t.Parallel()

	idx := gin.NewGINIndex()
	idx.Header.NumRowGroups = 4
	idx.Header.NumDocs = 4
	idx.Header.NumPaths = 2
	idx.PathDirectory = []gin.PathEntry{
		{PathID: 0, PathName: "$.exact", ObservedTypes: gin.TypeString, Cardinality: 2, Mode: gin.PathModeClassic},
		{PathID: 1, PathName: "$.bloom", ObservedTypes: gin.TypeString, Cardinality: 20, Mode: gin.PathModeBloomOnly},
	}

	var buf bytes.Buffer
	writeIndexInfo(&buf, idx)
	out := buf.String()
	if strings.Contains(out, "promoted=") || strings.Contains(out, "buckets=") {
		t.Fatalf("writeIndexInfo output unexpectedly included adaptive summary:\n%s", out)
	}
}

func TestCLIInfoSuppressesInternalRepresentationPaths(t *testing.T) {
	t.Parallel()

	config, err := gin.NewConfig(
		gin.WithToLowerTransformer("$.email", "lower"),
	)
	if err != nil {
		t.Fatalf("NewConfig: %v", err)
	}

	builder, err := gin.NewBuilder(config, 1)
	if err != nil {
		t.Fatalf("NewBuilder: %v", err)
	}
	if err := builder.AddDocument(0, []byte(`{"email":"Alice@Example.COM"}`)); err != nil {
		t.Fatalf("AddDocument: %v", err)
	}

	idx := builder.Finalize()

	var buf bytes.Buffer
	writeIndexInfo(&buf, idx)
	out := buf.String()

	if strings.Contains(out, "__derived:") {
		t.Fatalf("writeIndexInfo output leaked internal representation path:\n%s", out)
	}
	if !strings.Contains(out, "representations=lower:to_lower") {
		t.Fatalf("writeIndexInfo output missing rendered representation metadata:\n%s", out)
	}
}

func TestRunInfoReturnsNonZeroOnDecodeFailure(t *testing.T) {
	t.Parallel()

	tmpDir := t.TempDir()
	indexPath := filepath.Join(tmpDir, "broken.gin")
	if err := os.WriteFile(indexPath, []byte("not-a-valid-index"), 0o644); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	var stdout bytes.Buffer
	var stderr bytes.Buffer
	code := runInfo([]string{indexPath}, &stdout, &stderr)
	if code == 0 {
		t.Fatal("runInfo() code = 0, want non-zero for decode failure")
	}
	if !strings.Contains(stderr.String(), "Failed to decode index") {
		t.Fatalf("stderr = %q, want decode failure", stderr.String())
	}
}

func TestRunCommandsReturnParseFailureCode(t *testing.T) {
	t.Parallel()

	for _, helper := range []string{commandBuild, commandQuery, commandInfo, commandExtract, commandExperiment} {
		helper := helper
		t.Run(helper, func(t *testing.T) {
			t.Parallel()

			cmd := exec.Command(os.Args[0], "-test.run=TestRunParseErrorHelper$")
			cmd.Env = append(os.Environ(), "GIN_INDEX_PARSE_HELPER="+helper)

			var stdout bytes.Buffer
			var stderr bytes.Buffer
			cmd.Stdout = &stdout
			cmd.Stderr = &stderr

			err := cmd.Run()
			if err == nil {
				t.Fatal("subprocess succeeded, want parse failure")
			}

			var exitErr *exec.ExitError
			if !errors.As(err, &exitErr) {
				t.Fatalf("Run() error = %v, want *exec.ExitError", err)
			}
			if exitErr.ExitCode() != 1 {
				t.Fatalf("exit code = %d, want 1; stderr=%q", exitErr.ExitCode(), stderr.String())
			}
			if !strings.Contains(stderr.String(), "flag provided but not defined") {
				t.Fatalf("stderr = %q, want parse failure output", stderr.String())
			}
		})
	}
}

func TestRunBuildReturnsNonZeroOnBuildFailure(t *testing.T) {
	t.Parallel()

	tmpDir := t.TempDir()
	parquetPath := filepath.Join(tmpDir, "broken.parquet")
	if err := os.WriteFile(parquetPath, []byte("not-a-parquet-file"), 0o644); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	var stdout bytes.Buffer
	var stderr bytes.Buffer
	code := runBuild([]string{"-c", "attributes", parquetPath}, &stdout, &stderr)
	if code == 0 {
		t.Fatal("runBuild() code = 0, want non-zero for build failure")
	}
	if !strings.Contains(stderr.String(), "Failed to build index") {
		t.Fatalf("stderr = %q, want build failure", stderr.String())
	}
}

func TestRunQueryReturnsNonZeroOnDecodeFailure(t *testing.T) {
	t.Parallel()

	tmpDir := t.TempDir()
	indexPath := filepath.Join(tmpDir, "broken.gin")
	if err := os.WriteFile(indexPath, []byte("not-a-valid-index"), 0o644); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	var stdout bytes.Buffer
	var stderr bytes.Buffer
	code := runQuery([]string{indexPath, `$.brand = "Toyota"`}, &stdout, &stderr)
	if code == 0 {
		t.Fatal("runQuery() code = 0, want non-zero for decode failure")
	}
	if !strings.Contains(stderr.String(), "Failed to decode index") {
		t.Fatalf("stderr = %q, want decode failure", stderr.String())
	}
}

func TestRunExtractReturnsNonZeroOnExtractFailure(t *testing.T) {
	t.Parallel()

	tmpDir := t.TempDir()
	parquetPath := filepath.Join(tmpDir, "broken.parquet")
	outputPath := filepath.Join(tmpDir, "out.gin")
	if err := os.WriteFile(parquetPath, []byte("not-a-parquet-file"), 0o644); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	var stdout bytes.Buffer
	var stderr bytes.Buffer
	code := runExtract([]string{"-o", outputPath, parquetPath}, &stdout, &stderr)
	if code == 0 {
		t.Fatal("runExtract() code = 0, want non-zero for extract failure")
	}
	if !strings.Contains(stderr.String(), "Failed to read embedded index") {
		t.Fatalf("stderr = %q, want extract failure", stderr.String())
	}
}

func TestRunBuildReportsPartialFailures(t *testing.T) {
	t.Parallel()

	tmpDir := t.TempDir()
	createCLIParquetFile(t, filepath.Join(tmpDir, "good.parquet"), []cliTestRecord{
		{ID: 1, Attributes: `{"brand":"Toyota"}`},
	})
	if err := os.WriteFile(filepath.Join(tmpDir, "bad.parquet"), []byte("not-a-parquet-file"), 0o644); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	var stdout bytes.Buffer
	var stderr bytes.Buffer
	code := runBuild([]string{"-c", "attributes", tmpDir}, &stdout, &stderr)
	if code == 0 {
		t.Fatal("runBuild() code = 0, want non-zero for partial failure")
	}
	if !strings.Contains(stdout.String(), "Processed 1/2 file(s) (1 failed)") {
		t.Fatalf("stdout = %q, want partial-failure summary", stdout.String())
	}
}

func TestRunBuildRejectsNegativeMaxStagedPaths(t *testing.T) {
	t.Parallel()

	var stdout bytes.Buffer
	var stderr bytes.Buffer
	code := runBuild([]string{"-c", "attributes", "--max-staged-paths", "-1", "does-not-matter.parquet"}, &stdout, &stderr)
	if code == 0 {
		t.Fatal("runBuild() code = 0, want non-zero for negative --max-staged-paths")
	}
	if !strings.Contains(stderr.String(), "--max-staged-paths must be greater than or equal to 0") {
		t.Fatalf("stderr = %q, want negative max-staged-paths error", stderr.String())
	}
}

func TestRunBuildSurfacesStagedPathBudgetFailure(t *testing.T) {
	t.Parallel()

	tmpDir := t.TempDir()
	parquetPath := filepath.Join(tmpDir, "data.parquet")
	createCLIParquetFile(t, parquetPath, []cliTestRecord{
		{ID: 1, Attributes: `{"brand":"Toyota"}`},
	})

	var stdout bytes.Buffer
	var stderr bytes.Buffer
	code := runBuild([]string{"-c", "attributes", "--max-staged-paths", "1", parquetPath}, &stdout, &stderr)
	if code == 0 {
		t.Fatal("runBuild() code = 0, want non-zero for staged path budget failure")
	}
	if !strings.Contains(stderr.String(), "staged path budget exceeded") {
		t.Fatalf("stderr = %q, want staged path budget error", stderr.String())
	}
}

func TestRunExtractReportsPartialFailures(t *testing.T) {
	t.Parallel()

	tmpDir := t.TempDir()
	goodParquet := filepath.Join(tmpDir, "good.parquet")
	createCLIParquetFile(t, goodParquet, []cliTestRecord{
		{ID: 1, Attributes: `{"status":"ok"}`},
	})
	idx, err := gin.BuildFromParquet(goodParquet, "attributes", gin.DefaultConfig())
	if err != nil {
		t.Fatalf("BuildFromParquet() error = %v", err)
	}
	if err := gin.RebuildWithIndex(goodParquet, idx, gin.DefaultParquetConfig()); err != nil {
		t.Fatalf("RebuildWithIndex() error = %v", err)
	}
	if err := os.WriteFile(filepath.Join(tmpDir, "bad.parquet"), []byte("not-a-parquet-file"), 0o644); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	var stdout bytes.Buffer
	var stderr bytes.Buffer
	code := runExtract([]string{tmpDir}, &stdout, &stderr)
	if code == 0 {
		t.Fatal("runExtract() code = 0, want non-zero for partial failure")
	}
	if !strings.Contains(stdout.String(), "Processed 1/2 file(s) (1 failed)") {
		t.Fatalf("stdout = %q, want partial-failure summary", stdout.String())
	}
}

func TestArtifactFileMode(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		in   os.FileMode
		want os.FileMode
	}{
		{name: "preserve rw bits", in: 0o640, want: 0o640},
		{name: "drop execute bits", in: 0o755, want: 0o644},
		{name: "preserve group write and world read", in: 0o664, want: 0o664},
		{name: "mask world writable and execute bits", in: 0o777, want: 0o666},
		{name: "high bits do not affect rw mask", in: 0o4755, want: 0o644},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := artifactFileMode(tt.in); got != tt.want {
				t.Fatalf("artifactFileMode(%o) = %o, want %o", tt.in, got, tt.want)
			}
		})
	}
}

func TestBuildSingleFileSidecarUsesSourcePermissions(t *testing.T) {
	if runtime.GOOS == windowsOS {
		t.Skip("Windows does not preserve POSIX file permissions")
	}
	t.Parallel()

	tests := []struct {
		name       string
		sourceMode os.FileMode
		wantMode   os.FileMode
	}{
		{name: "preserve rw bits", sourceMode: 0o640, wantMode: 0o640},
		{name: "drop execute bits", sourceMode: 0o755, wantMode: 0o644},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			tmpDir := t.TempDir()
			parquetFile := filepath.Join(tmpDir, "data.parquet")
			createCLIParquetFile(t, parquetFile, []cliTestRecord{
				{ID: 1, Attributes: `{"brand":"Toyota"}`},
				{ID: 2, Attributes: `{"brand":"Tesla"}`},
			})

			if err := os.Chmod(parquetFile, tt.sourceMode); err != nil {
				t.Fatalf("chmod parquet file: %v", err)
			}

			buildSingleFile(parquetFile, "attributes", "", false, gin.DefaultConfig(), gin.DefaultParquetConfig())

			info, err := os.Stat(parquetFile + ".gin")
			if err != nil {
				t.Fatalf("stat sidecar: %v", err)
			}

			if got := info.Mode().Perm(); got != tt.wantMode {
				t.Fatalf("sidecar mode = %o, want %o", got, tt.wantMode)
			}
		})
	}
}

func TestExtractSingleFileUsesSourcePermissionsForNewOutput(t *testing.T) {
	if runtime.GOOS == windowsOS {
		t.Skip("Windows does not preserve POSIX file permissions")
	}
	t.Parallel()

	tests := []struct {
		name       string
		sourceMode os.FileMode
		wantMode   os.FileMode
	}{
		{name: "preserve rw bits", sourceMode: 0o640, wantMode: 0o640},
		{name: "drop execute bits", sourceMode: 0o755, wantMode: 0o644},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			tmpDir := t.TempDir()
			parquetFile := filepath.Join(tmpDir, "embedded.parquet")
			createCLIParquetFile(t, parquetFile, []cliTestRecord{
				{ID: 1, Attributes: `{"status":"ok"}`},
				{ID: 2, Attributes: `{"status":"warn"}`},
			})

			if err := os.Chmod(parquetFile, tt.sourceMode); err != nil {
				t.Fatalf("chmod parquet file: %v", err)
			}

			idx, err := gin.BuildFromParquet(parquetFile, "attributes", gin.DefaultConfig())
			if err != nil {
				t.Fatalf("BuildFromParquet: %v", err)
			}
			if err := gin.RebuildWithIndex(parquetFile, idx, gin.DefaultParquetConfig()); err != nil {
				t.Fatalf("RebuildWithIndex: %v", err)
			}

			output := filepath.Join(tmpDir, "extracted.gin")

			extractSingleFile(parquetFile, output, gin.DefaultParquetConfig())

			info, err := os.Stat(output)
			if err != nil {
				t.Fatalf("stat extracted output: %v", err)
			}

			if got := info.Mode().Perm(); got != tt.wantMode {
				t.Fatalf("extracted output mode = %o, want %o", got, tt.wantMode)
			}
		})
	}
}

func TestLocalOutputMode(t *testing.T) {
	if runtime.GOOS == windowsOS {
		t.Skip("Windows does not preserve POSIX file permissions")
	}
	t.Parallel()

	tmpDir := t.TempDir()
	parquetFile := filepath.Join(tmpDir, "data.parquet")
	createCLIParquetFile(t, parquetFile, []cliTestRecord{
		{ID: 1, Attributes: `{"brand":"Toyota"}`},
	})

	if err := os.Chmod(parquetFile, 0o755); err != nil {
		t.Fatalf("chmod parquet file: %v", err)
	}

	mode, err := localOutputMode(parquetFile)
	if err != nil {
		t.Fatalf("localOutputMode(local): %v", err)
	}
	if mode != 0o644 {
		t.Fatalf("localOutputMode(local) = %o, want %o", mode, os.FileMode(0o644))
	}

	mode, err = localOutputMode("s3://bucket/data.parquet")
	if err != nil {
		t.Fatalf("localOutputMode(s3): %v", err)
	}
	if mode != 0o600 {
		t.Fatalf("localOutputMode(s3) = %o, want %o", mode, os.FileMode(0o600))
	}
}

func TestLocalOutputModeWrapsStatErrors(t *testing.T) {
	t.Parallel()

	_, err := localOutputMode(filepath.Join(t.TempDir(), "missing.parquet"))
	if err == nil {
		t.Fatal("localOutputMode(missing) returned nil error")
	}
	if !strings.Contains(err.Error(), "stat local file") {
		t.Fatalf("localOutputMode(missing) error = %q, want stat local file context", err)
	}
}

func TestBuildGINConfigLowMemorySelectsBoundedProfile(t *testing.T) {
	t.Parallel()

	cfg, err := buildGINConfig(0, true)
	if err != nil {
		t.Fatalf("buildGINConfig(0, true) error = %v", err)
	}
	if cfg.EncoderProfile != gin.EncoderProfileBoundedMemory {
		t.Fatalf("EncoderProfile = %v, want bounded-memory", cfg.EncoderProfile)
	}

	cfg, err = buildGINConfig(7, false)
	if err != nil {
		t.Fatalf("buildGINConfig(7, false) error = %v", err)
	}
	if cfg.EncoderProfile != gin.EncoderProfileDefault {
		t.Fatalf("EncoderProfile = %v, want default", cfg.EncoderProfile)
	}
	if cfg.MaxStagedPaths != 7 {
		t.Fatalf("MaxStagedPaths = %d, want 7", cfg.MaxStagedPaths)
	}
}

func TestRunBuildUsageListsLowMemoryFlag(t *testing.T) {
	t.Parallel()

	var stdout bytes.Buffer
	var stderr bytes.Buffer
	code := runBuild([]string{"-h"}, &stdout, &stderr)
	if code == 0 {
		t.Fatal("runBuild(-h) code = 0, want non-zero")
	}
	if !strings.Contains(stderr.String(), "-low-memory") {
		t.Fatalf("usage = %q, want -low-memory flag", stderr.String())
	}
}

func TestEncoderProfileForLowMemoryFlag(t *testing.T) {
	t.Parallel()

	if got := encoderProfileFor(true); got != gin.EncoderProfileBoundedMemory {
		t.Fatalf("encoderProfileFor(true) = %v, want bounded-memory", got)
	}
	if got := encoderProfileFor(false); got != gin.EncoderProfileDefault {
		t.Fatalf("encoderProfileFor(false) = %v, want default", got)
	}
}

func TestRunExtractUsageListsLowMemoryFlag(t *testing.T) {
	t.Parallel()

	var stdout bytes.Buffer
	var stderr bytes.Buffer
	if code := runExtract([]string{"-h"}, &stdout, &stderr); code == 0 {
		t.Fatal("runExtract(-h) code = 0, want non-zero")
	}
	if !strings.Contains(stderr.String(), "-low-memory") {
		t.Fatalf("usage = %q, want -low-memory flag", stderr.String())
	}
}

// The bounded profile changes only encoder memory, so extract -low-memory must
// write exactly the bytes a default extract writes. This test guards output
// bytes and exit code only; it does not verify that -low-memory actually
// engaged the bounded encoder. extract works on a decoded index, which always
// carries the default profile, so it passes the profile per call via
// WithEncodeProfile in extractSingleFileWithIO; the flag-to-profile mapping is
// covered by TestEncoderProfileForLowMemoryFlag and the per-call override by
// the gin package's TestEncoderProfilePerCallOverridesConfig.
func TestRunExtractLowMemoryWritesSameBytes(t *testing.T) {
	t.Parallel()

	tmpDir := t.TempDir()
	parquetFile := filepath.Join(tmpDir, "embedded.parquet")
	createCLIParquetFile(t, parquetFile, []cliTestRecord{
		{ID: 1, Attributes: `{"status":"ok"}`},
		{ID: 2, Attributes: `{"status":"warn"}`},
	})
	idx, err := gin.BuildFromParquet(parquetFile, "attributes", gin.DefaultConfig())
	if err != nil {
		t.Fatalf("BuildFromParquet: %v", err)
	}
	if err := gin.RebuildWithIndex(parquetFile, idx, gin.DefaultParquetConfig()); err != nil {
		t.Fatalf("RebuildWithIndex: %v", err)
	}

	extract := func(name string, extra ...string) []byte {
		t.Helper()
		output := filepath.Join(tmpDir, name)
		args := append(append([]string{}, extra...), "-o", output, parquetFile)
		var stdout bytes.Buffer
		var stderr bytes.Buffer
		if code := runExtract(args, &stdout, &stderr); code != 0 {
			t.Fatalf("runExtract(%v) code = %d; stderr=%q", args, code, stderr.String())
		}
		data, err := os.ReadFile(output)
		if err != nil {
			t.Fatalf("read %s: %v", output, err)
		}
		return data
	}

	want := extract("default.gin")
	got := extract("bounded.gin", "-low-memory")
	if !bytes.Equal(got, want) {
		t.Fatal("extract -low-memory output differs from default extract output")
	}
}

// TestRunBuildLowMemoryProducesDecodableIndex is an end-to-end check (S1) that
// `gin-index build -low-memory` actually produces a usable index in both
// sidecar and -embed modes, rather than only asserting byte equality against a
// default-profile golden.
func TestRunBuildLowMemoryProducesDecodableIndex(t *testing.T) {
	t.Parallel()

	records := []cliTestRecord{
		{ID: 1, Attributes: `{"status":"ok"}`},
		{ID: 2, Attributes: `{"status":"active"}`},
	}

	t.Run("sidecar", func(t *testing.T) {
		t.Parallel()
		tmpDir := t.TempDir()
		parquetFile := filepath.Join(tmpDir, "sidecar.parquet")
		createCLIParquetFile(t, parquetFile, records)

		sidecarPath := filepath.Join(tmpDir, "sidecar.gin")
		var stdout, stderr bytes.Buffer
		code := runBuild([]string{"-c", "attributes", "-low-memory", "-o", sidecarPath, parquetFile}, &stdout, &stderr)
		if code != 0 {
			t.Fatalf("runBuild(-low-memory -o) code = %d; stderr=%q", code, stderr.String())
		}

		data, err := os.ReadFile(sidecarPath)
		if err != nil {
			t.Fatalf("read sidecar: %v", err)
		}
		if _, err := gin.Decode(data); err != nil {
			t.Fatalf("gin.Decode(sidecar): %v", err)
		}
	})

	t.Run("embed", func(t *testing.T) {
		t.Parallel()
		tmpDir := t.TempDir()
		parquetFile := filepath.Join(tmpDir, "embed.parquet")
		createCLIParquetFile(t, parquetFile, records)

		var stdout, stderr bytes.Buffer
		code := runBuild([]string{"-c", "attributes", "-low-memory", "-embed", parquetFile}, &stdout, &stderr)
		if code != 0 {
			t.Fatalf("runBuild(-low-memory -embed) code = %d; stderr=%q", code, stderr.String())
		}

		if _, err := gin.ReadFromParquetMetadata(parquetFile, gin.DefaultParquetConfig()); err != nil {
			t.Fatalf("gin.ReadFromParquetMetadata: %v", err)
		}
	})
}

func TestWriteIndexInfoTrigramUnicodeVersion(t *testing.T) {
	t.Parallel()

	builder, err := gin.NewBuilder(gin.DefaultConfig(), 1)
	if err != nil {
		t.Fatalf("NewBuilder: %v", err)
	}
	if err := builder.AddDocument(0, []byte(`{"v":"hello world"}`)); err != nil {
		t.Fatalf("AddDocument: %v", err)
	}

	var buf bytes.Buffer
	writeIndexInfo(&buf, builder.Finalize())
	if out := buf.String(); !strings.Contains(out, "  Trigram Unicode: 15.0.0\n") {
		t.Fatalf("writeIndexInfo output missing the trigram Unicode line:\n%s", out)
	}
}

func TestWriteIndexInfoUnknownTrigramUnicodeVersion(t *testing.T) {
	t.Parallel()

	data, err := os.ReadFile(filepath.Join("..", "..", "testdata", "trigram-unicode", "unknown-version.gin"))
	if err != nil {
		t.Fatalf("read golden: %v", err)
	}
	idx, err := gin.Decode(data)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}

	var buf bytes.Buffer
	writeIndexInfo(&buf, idx)
	want := "  Trigram Unicode: 17.0.0 (unsupported; trigram and lowering-companion pruning disabled)\n"
	if out := buf.String(); !strings.Contains(out, want) {
		t.Fatalf("writeIndexInfo output missing %q:\n%s", want, out)
	}
}

func TestFormatTrigramUnicodeVersionQuotesUntrustedTokens(t *testing.T) {
	t.Parallel()

	cases := []struct {
		version   string
		supported bool
		want      string
	}{
		{"15.0.0", true, "15.0.0"},
		{"17.0.0", false, "17.0.0 (unsupported; trigram and lowering-companion pruning disabled)"},
		{"16.0.0-rc+foreign", false, "16.0.0-rc+foreign (unsupported; trigram and lowering-companion pruning disabled)"},
		{"\x1b[31m17.0.0", false, `"\x1b[31m17.0.0" (unsupported; trigram and lowering-companion pruning disabled)`},
		{"17.0.0\n", false, `"17.0.0\n" (unsupported; trigram and lowering-companion pruning disabled)`},
		{"17.0.0é", false, `"17.0.0é" (unsupported; trigram and lowering-companion pruning disabled)`},
	}
	for _, c := range cases {
		got := formatTrigramUnicodeVersion(c.version, c.supported)
		if got != c.want {
			t.Errorf("formatTrigramUnicodeVersion(%q, %t) = %q, want %q", c.version, c.supported, got, c.want)
		}
		if strings.ContainsRune(got, '\x1b') {
			t.Errorf("formatTrigramUnicodeVersion(%q) output contains a raw escape: %q", c.version, got)
		}
	}
}

func TestRunInfoReportsDegradedCompanions(t *testing.T) {
	golden, err := os.ReadFile(filepath.Join("..", "..", "testdata", "regex-unicode", "legacy-regex-go1.26.9.gin"))
	if err != nil {
		t.Fatalf("ReadFile() error = %v", err)
	}
	indexPath := filepath.Join(t.TempDir(), "legacy.gin")
	if err := os.WriteFile(indexPath, golden, 0o644); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	var stdout bytes.Buffer
	var stderr bytes.Buffer
	if code := runInfo([]string{indexPath}, &stdout, &stderr); code != 0 {
		t.Fatalf("runInfo() code = %d, stderr = %s", code, stderr.String())
	}
	out := stdout.String()
	for _, want := range []string{
		"Degraded companions",
		"$.code alias num: legacy_number_parser: stored numbers come from the pre-#113 number parser, which is not correctly rounded and differs between CPUs; rebuild the index to restore pruning\n",
		"$.name alias upper: legacy_unfrozen_regex: stored pattern has no frozen metadata and may depend on the Unicode tables of the reader; rebuild the index to restore pruning\n",
		"$.ref alias n2: legacy_unfrozen_regex: stored pattern has no frozen metadata and may depend on the Unicode tables of the reader; rebuild the index to restore pruning; stored numbers come from the pre-#113 number parser, which is not correctly rounded and differs between CPUs; rebuild the index to restore pruning\n",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("info output missing %q:\n%s", want, out)
		}
	}
}

func TestWriteIndexInfoHealthyIndexHasNoDegradedBlock(t *testing.T) {
	cfg, err := gin.NewConfig(gin.WithRegexExtractIntTransformer("$.code", "num", `order-(\d+)`, 1))
	if err != nil {
		t.Fatalf("NewConfig() error = %v", err)
	}
	builder, err := gin.NewBuilder(cfg, 1)
	if err != nil {
		t.Fatalf("NewBuilder() error = %v", err)
	}
	if err := builder.AddDocument(0, []byte(`{"code":"order-7"}`)); err != nil {
		t.Fatalf("AddDocument() error = %v", err)
	}
	var buf bytes.Buffer
	writeIndexInfo(&buf, builder.Finalize())
	if strings.Contains(buf.String(), "Degraded companions") {
		t.Fatalf("healthy index info has a degraded block:\n%s", buf.String())
	}
}
