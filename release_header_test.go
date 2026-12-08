package gin

import (
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"text/template"

	"github.com/pkg/errors"
)

// releaseHeaderIndent is the indent of the "release.header" literal block in .goreleaser.yml.
const releaseHeaderIndent = 4

const releaseHeaderKeyLine = "  header: |"

const releaseHeaderV170Condition = "eq .Tag \"v1.7.0\""

const releaseHeaderElse = "else"

var (
	releaseHeaderTerminatorPattern = regexp.MustCompile(`^ {0,2}[A-Za-z0-9_.-]+:(\s|$)`)
	releaseHeaderActionPattern     = regexp.MustCompile(`\{\{-?\s*(if|else if|else|end)\b([^}]*?)\s*-?\}\}`)
)

// extractReleaseHeader returns the text of the "  header: |" literal block with the
// YAML rules a parser applies: the 4-column indent comes off every line, a
// whitespace-only line (spaces or tabs) keeps what follows the 4-column indent, and
// trailing empty lines clip to one final newline.
//
// It returns an error when the key line is missing or appears more than once, when
// the first content line is not indented by exactly 4 spaces, when a tab sits inside
// the 4-column indent, when a whitespace-only line before the first content line is deeper
// than the indent, when a content line is indented by less than 4 spaces and is not
// the next top-level or 2-space key or comment, and when the block holds no content.
func extractReleaseHeader(goreleaser string) (string, error) {
	lines := strings.Split(goreleaser, "\n")
	start := -1
	for i, line := range lines {
		if line != releaseHeaderKeyLine {
			continue
		}
		if start >= 0 {
			return "", errors.Errorf("%q appears more than once", releaseHeaderKeyLine)
		}
		start = i
	}
	if start < 0 {
		return "", errors.Errorf("%q is missing", releaseHeaderKeyLine)
	}

	var block []string
	seenContent := false
scan:
	for i := start + 1; i < len(lines); i++ {
		line := lines[i]
		trimmed := strings.TrimLeft(line, " ")
		indent := len(line) - len(trimmed)
		if strings.TrimLeft(line, " \t") == "" {
			// A whitespace-only line (spaces or tabs): empty up to the indent, and
			// what follows the 4-column indent is content.
			if strings.Contains(line[:min(len(line), releaseHeaderIndent)], "\t") {
				return "", errors.Errorf("header line %d: tab in indent", i+1)
			}
			if len(line) <= releaseHeaderIndent {
				block = append(block, "")
				continue
			}
			if !seenContent {
				return "", errors.Errorf("header line %d: blank line before the first content line is deeper than the indent", i+1)
			}
			block = append(block, line[releaseHeaderIndent:])
			continue
		}
		if !seenContent && indent != releaseHeaderIndent {
			return "", errors.Errorf("header block indent must be %d spaces on its first line (line %d)", releaseHeaderIndent, i+1)
		}
		if indent >= releaseHeaderIndent {
			seenContent = true
			block = append(block, line[releaseHeaderIndent:])
			continue
		}
		if trimmed[0] == '\t' {
			return "", errors.Errorf("header line %d: tab in indent", i+1)
		}
		if indent == 0 || indent == 2 {
			if trimmed[0] == '#' || releaseHeaderTerminatorPattern.MatchString(line) {
				break scan
			}
		}
		return "", errors.Errorf("header line %d: header line under-indented", i+1)
	}

	for len(block) > 0 && block[len(block)-1] == "" {
		block = block[:len(block)-1]
	}
	if len(block) == 0 {
		return "", errors.New("header block is empty")
	}
	return strings.Join(block, "\n") + "\n", nil
}

type releaseHeaderBranch struct {
	condition string
	body      string
}

// splitReleaseHeaderBranches splits a header template of the form
// {{ if A }}..{{ else if B }}..{{ else }}..{{ end }} into its branches.
func splitReleaseHeaderBranches(header string) ([]releaseHeaderBranch, error) {
	matches := releaseHeaderActionPattern.FindAllStringSubmatchIndex(header, -1)
	if len(matches) == 0 {
		return nil, errors.New("header has no if action")
	}

	var (
		branches []releaseHeaderBranch
		current  releaseHeaderBranch
		open     bool
		sawElse  bool
		closed   bool
		bodyFrom int
	)
	for n, m := range matches {
		keyword := header[m[2]:m[3]]
		condition := strings.TrimSpace(header[m[4]:m[5]])
		if closed {
			return nil, errors.Errorf("action %q after end", keyword)
		}
		if n == 0 {
			if keyword != "if" {
				return nil, errors.Errorf("first action must be if, got %q", keyword)
			}
			if strings.TrimSpace(header[:m[0]]) != "" {
				return nil, errors.New("text before the first if")
			}
		}
		switch keyword {
		case "if":
			if open {
				return nil, errors.New("nested or repeated if is not supported")
			}
			if condition == "" {
				return nil, errors.New("if without a condition")
			}
			current = releaseHeaderBranch{condition: condition}
			open = true
		case "else if", releaseHeaderElse:
			if !open || sawElse {
				return nil, errors.Errorf("unexpected %q", keyword)
			}
			if keyword == releaseHeaderElse && condition != "" {
				return nil, errors.Errorf("else with a condition %q is not supported", condition)
			}
			current.body = header[bodyFrom:m[0]]
			branches = append(branches, current)
			if keyword == releaseHeaderElse {
				sawElse = true
				current = releaseHeaderBranch{}
			} else {
				if condition == "" {
					return nil, errors.New("else if without a condition")
				}
				current = releaseHeaderBranch{condition: condition}
			}
		case "end":
			if !open {
				return nil, errors.New("end without if")
			}
			current.body = header[bodyFrom:m[0]]
			branches = append(branches, current)
			closed = true
			if strings.TrimSpace(header[m[1]:]) != "" {
				return nil, errors.New("text after end")
			}
		}
		bodyFrom = m[1]
	}
	if !closed {
		return nil, errors.New("if without end")
	}
	return branches, nil
}

// findReleaseHeaderBranch returns the branch with the given condition ("" is the else branch).
func findReleaseHeaderBranch(branches []releaseHeaderBranch, condition string) (releaseHeaderBranch, bool) {
	for _, branch := range branches {
		if branch.condition == condition {
			return branch, true
		}
	}
	return releaseHeaderBranch{}, false
}

func releaseHeaderYAML(block string) string {
	return "release:\n" + releaseHeaderKeyLine + "\n" + block
}

func TestExtractReleaseHeader(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		want    string
		wantErr string
	}{
		{
			name:  "strips indent and clips trailing blanks at the next key",
			input: releaseHeaderYAML("    a\n\n    b\n\n\nchangelog:\n  sort: asc\n"),
			want:  testBlockABlank,
		},
		{
			name:  "block runs to end of file",
			input: releaseHeaderYAML("    a\n    b"),
			want:  "a\nb\n",
		},
		{
			name:  "block runs to end of file with trailing blank lines",
			input: releaseHeaderYAML("    a\n\n\n"),
			want:  "a\n",
		},
		{
			name:  "comment at indent 0 ends the block",
			input: releaseHeaderYAML("    a\n# note\n    b\n"),
			want:  "a\n",
		},
		{
			name:  "key at indent 2 ends the block",
			input: releaseHeaderYAML("    a\n  other: 1\n"),
			want:  "a\n",
		},
		{
			name:  "extra spaces beyond the indent stay on content lines",
			input: releaseHeaderYAML("    a\n      b\n"),
			want:  "a\n  b\n",
		},
		{
			name:  "spaces beyond the indent on a blank line stay",
			input: releaseHeaderYAML("    a\n        \n    b\n"),
			want:  "a\n    \nb\n",
		},
		{
			name:  "trailing space-only line deeper than the indent is content",
			input: releaseHeaderYAML("    a\n        \n\n"),
			want:  "a\n    \n",
		},
		{
			name:  "tab after the indent on a blank line is content",
			input: releaseHeaderYAML("    a\n    \t\n    b\n"),
			want:  "a\n\t\nb\n",
		},
		{
			name:  "trailing tab-only line after the indent is content",
			input: releaseHeaderYAML("    a\n    \t\n"),
			want:  "a\n\t\n",
		},
		{
			name:  "short space-only line is a blank line",
			input: releaseHeaderYAML("    a\n  \n    b\n"),
			want:  testBlockABlank,
		},
		{
			name:  "tab after the indent is content",
			input: releaseHeaderYAML("    a\n    \tb\n"),
			want:  "a\n\tb\n",
		},
		{
			name:  "template markers stay in the text",
			input: releaseHeaderYAML("    {{- if eq .Tag \"v1\" -}}\n    x\n    {{- end }}\n"),
			want:  "{{- if eq .Tag \"v1\" -}}\nx\n{{- end }}\n",
		},
		{
			name:    "first line with 5 spaces",
			input:   releaseHeaderYAML("     a\n    b\n"),
			wantErr: testErrIndent,
		},
		{
			name:    "first line with 3 spaces",
			input:   releaseHeaderYAML("   a\n    b\n"),
			wantErr: testErrIndent,
		},
		{
			name:    "tab in the indent prefix",
			input:   releaseHeaderYAML("    a\n\tb\n"),
			wantErr: "tab in indent",
		},
		{
			name:    "tab after two spaces of indent",
			input:   releaseHeaderYAML("    a\n  \tb\n"),
			wantErr: "tab in indent",
		},
		{
			name:    "tab-only blank line",
			input:   releaseHeaderYAML("    a\n\t\n    b\n"),
			wantErr: "tab in indent",
		},
		{
			name:    "tab inside the indent of a blank line",
			input:   releaseHeaderYAML("    a\n  \t \n    b\n"),
			wantErr: "tab in indent",
		},
		{
			name:    "deep blank line before the first content line",
			input:   releaseHeaderYAML("        \n    a\n"),
			wantErr: "before the first content line",
		},
		{
			name:    "under-indented prose at indent 3",
			input:   releaseHeaderYAML("    a\n   b\n"),
			wantErr: testErrUnderIndented,
		},
		{
			name:    "under-indented prose at indent 2 that is not a key",
			input:   releaseHeaderYAML("    a\n  b c\n"),
			wantErr: testErrUnderIndented,
		},
		{
			name:    "list item at indent 2",
			input:   releaseHeaderYAML("    a\n  - x\n"),
			wantErr: testErrUnderIndented,
		},
		{
			name:    "key-like line at indent 1",
			input:   releaseHeaderYAML("    a\n b: 1\n"),
			wantErr: testErrUnderIndented,
		},
		{
			name:    "empty block",
			input:   releaseHeaderYAML("changelog:\n  sort: asc\n"),
			wantErr: testErrIndent,
		},
		{
			name:    "block of blank lines only",
			input:   releaseHeaderYAML("\n\n"),
			wantErr: "block is empty",
		},
		{
			name:    "header key missing",
			input:   "release:\n  draft: false\n",
			wantErr: "is missing",
		},
		{
			name:    "header key twice",
			input:   releaseHeaderYAML("    a\n") + releaseHeaderKeyLine + "\n    b\n",
			wantErr: testErrTwice,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := extractReleaseHeader(tt.input)
			if tt.wantErr != "" {
				if err == nil {
					t.Fatalf("want error containing %q, got header %q", tt.wantErr, got)
				}
				if !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("want error containing %q, got %v", tt.wantErr, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("extractReleaseHeader: %v", err)
			}
			if got != tt.want {
				t.Fatalf("header = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestSplitReleaseHeaderBranches(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		want    []releaseHeaderBranch
		wantErr string
	}{
		{
			name:  "three branches with trim markers",
			input: "{{- if eq .Tag \"a\" -}}\nA\n{{- else if eq .Tag \"b\" -}}\nB {{ .Tag }}\n{{- else -}}\nC\n{{- end }}\n",
			want: []releaseHeaderBranch{
				{condition: "eq .Tag \"a\"", body: "\nA\n"},
				{condition: "eq .Tag \"b\"", body: "\nB {{ .Tag }}\n"},
				{condition: "", body: "\nC\n"},
			},
		},
		{
			name:  "if and end only",
			input: "{{ if .X }}x{{ end }}",
			want:  []releaseHeaderBranch{{condition: ".X", body: "x"}},
		},
		{
			name:    "text before the first if",
			input:   "intro\n{{ if .X }}x{{ end }}",
			wantErr: "text before the first if",
		},
		{
			name:    "nested if",
			input:   "{{ if .X }}{{ if .Y }}y{{ end }}{{ end }}",
			wantErr: "nested or repeated if",
		},
		{
			name:    "missing end",
			input:   "{{ if .X }}x{{ else }}y",
			wantErr: "if without end",
		},
		{
			name:    "text after end",
			input:   "{{ if .X }}x{{ end }}\ntrailer",
			wantErr: "text after end",
		},
		{
			name:    "second if block",
			input:   "{{ if .X }}x{{ end }}{{ if .Y }}y{{ end }}",
			wantErr: "after end",
		},
		{
			name:    "else if after else",
			input:   "{{ if .X }}x{{ else }}y{{ else if .Z }}z{{ end }}",
			wantErr: "unexpected",
		},
		{
			name:    "else with a double space before if",
			input:   "{{ if .X }}x{{ else  if .Z }}z{{ end }}",
			wantErr: "else with a condition",
		},
		{
			name:    "else with an unknown keyword",
			input:   "{{ if .X }}x{{ else with .Z }}z{{ end }}",
			wantErr: "else with a condition",
		},
		{
			name:    "else without if",
			input:   "{{ else }}y{{ end }}",
			wantErr: "first action must be if",
		},
		{
			name:    "no action at all",
			input:   "plain text",
			wantErr: "no if action",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := splitReleaseHeaderBranches(tt.input)
			if tt.wantErr != "" {
				if err == nil {
					t.Fatalf("want error containing %q, got branches %v", tt.wantErr, got)
				}
				if !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("want error containing %q, got %v", tt.wantErr, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("splitReleaseHeaderBranches: %v", err)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("branches = %#v, want %#v", got, tt.want)
			}
		})
	}
}

// loadReleaseHeader reads .goreleaser.yml and returns its release.header block.
func loadReleaseHeader(t *testing.T) string {
	t.Helper()
	header, err := extractReleaseHeader(string(readTestFile(t, filepath.Join(repositoryRoot(t), ".goreleaser.yml"))))
	if err != nil {
		t.Fatalf("extractReleaseHeader: %v", err)
	}
	return header
}

// loadReleaseHeaderBranches returns the branches of the release.header block of .goreleaser.yml.
func loadReleaseHeaderBranches(t *testing.T) []releaseHeaderBranch {
	t.Helper()
	branches, err := splitReleaseHeaderBranches(loadReleaseHeader(t))
	if err != nil {
		t.Fatalf("splitReleaseHeaderBranches: %v", err)
	}
	return branches
}

func TestReleaseHeaderBranchOrder(t *testing.T) {
	branches := loadReleaseHeaderBranches(t)
	got := make([]string, 0, len(branches))
	for _, branch := range branches {
		got = append(got, branch.condition)
	}
	want := []string{`eq .Tag "v0.1.0"`, `eq .Tag "v0.2.0"`, releaseHeaderV170Condition, ""}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("branch conditions = %q, want %q", got, want)
	}
}

// validateV170RawTagLinks checks that the raw v1.7.0 branch builds its links from the
// tag template, like the generic branch and the SIMD link, so the text stays correct if
// the branch is copied or its tag match changes.
func validateV170RawTagLinks(body string) error {
	for _, path := range releaseV170LinkPaths {
		if !strings.Contains(body, "blob/{{ .Tag }}/"+path) {
			return errors.Errorf("the v1.7.0 branch must link blob/{{ .Tag }}/%s", path)
		}
	}
	if strings.Contains(body, "blob/"+releaseTagV170+"/") {
		return errors.New("the v1.7.0 branch hard-codes its tag in a link")
	}
	return nil
}

func TestReleaseHeaderV170RawBranchUsesTagTemplate(t *testing.T) {
	branches := loadReleaseHeaderBranches(t)
	branch, ok := findReleaseHeaderBranch(branches, releaseHeaderV170Condition)
	if !ok {
		t.Fatal("v1.7.0 branch is missing")
	}
	if err := validateV170RawTagLinks(branch.body); err != nil {
		t.Fatal(err)
	}
	for _, path := range releaseV170LinkPaths {
		hardCoded := strings.Replace(branch.body, "blob/{{ .Tag }}/"+path, "blob/"+releaseTagV170+"/"+path, 1)
		if err := validateV170RawTagLinks(hardCoded); err == nil {
			t.Errorf("validateV170RawTagLinks accepted a hard-coded tag for %s", path)
		}
	}

	// Keep the templated links and add one hard-coded link, so only the hard-code check can fail.
	extra := branch.body + "See " + releaseBlobBase + releaseTagV170 + "/README.md.\n"
	err := validateV170RawTagLinks(extra)
	if err == nil || !strings.Contains(err.Error(), "hard-codes its tag") {
		t.Errorf("validateV170RawTagLinks(extra hard-coded link) = %v, want a hard-codes its tag error", err)
	}
}

const (
	releaseTagV010 = "v0.1.0"
	releaseTagV020 = "v0.2.0"
	releaseTagV160 = "v1.6.0"
	releaseTagV170 = "v1.7.0"
	releaseTagV180 = "v1.8.0"

	releaseBlobBase = "https://github.com/amikos-tech/ami-gin/blob/"

	testBlockABlank      = "a\n\nb\n"
	testErrIndent        = "indent must be 4 spaces"
	testErrUnderIndented = "under-indented"
	testErrTwice         = "more than once"
	textUnicode1617      = "Unicode 16 or 17 characters"
	textNoDetectTool     = "no tool that detects affected indexes"
)

var (
	releaseHeaderTags        = []string{releaseTagV010, releaseTagV020, releaseTagV160, releaseTagV170, releaseTagV180}
	releaseHeaderGenericTags = []string{releaseTagV160, releaseTagV180}
	releaseV170LinkPaths     = []string{"CHANGELOG.md", simdDeploymentGuidePath}
	releaseSIMDPhrases       = []string{"optional SIMD parser", "opt-in build tag", "native dependency"}

	// releaseV170OnlyMarkers must not appear in the notes of any other tag.
	releaseV170OnlyMarkers = []string{
		"Reader-version boundary",
		"Rebuild advisory",
		"legacy_number_parser",
		"TrigramMinLength",
		"Rollout order",
		"`strings.ToLower`",
	}
)

const (
	// Verbatim text of the #115 and #111 comments of issue #117, with a bullet marker.
	releaseIssue115RegexCompanions = "- On upgraded readers, legacy regex companions without frozen metadata stop pruning when their patterns are classified as potentially Unicode-sensitive. This includes Unicode classes, some non-ASCII case-insensitive patterns, and conservatively classified explicit ranges. Other companions retain pruning. Rebuild affected indexes from source data to restore pruning."
	releaseIssue111TrigramMinLen   = "- `GINConfig.TrigramMinLength` above 3 no longer loses matches: new builds clamp it to 3. Indexes built earlier with a value above 3 can hide matches, so upgraded readers return every row group for `Contains` and `Regex` on those indexes until they are rebuilt. `Encode` returns an error for such an index if its config is nil or stores a `TrigramMinLength` at or below that trigram index's N. Upgrade readers or rebuild the affected indexes: older readers still lose matches on them."
)

func renderReleaseHeader(t *testing.T, tag string) string {
	t.Helper()
	tmpl, err := template.New("header").Option("missingkey=error").Parse(loadReleaseHeader(t))
	if err != nil {
		t.Fatalf("parse release header: %v", err)
	}
	var out strings.Builder
	if err := tmpl.Execute(&out, map[string]string{"Tag": tag}); err != nil {
		t.Fatalf("render release header for %s: %v", tag, err)
	}
	return out.String()
}

// genericReleaseHeader is the text of the generic branch for a tag: the two old lines, unchanged,
// and the CHANGELOG pointer.
func genericReleaseHeader(tag string) string {
	return "GIN Index " + tag + " release.\n\n" +
		"This release continues the library-first module surface and the current adopter guidance. " +
		"The optional SIMD parser requires an opt-in build tag and a native dependency; see " +
		releaseBlobBase + tag + "/" + simdDeploymentGuidePath + " for loading and ownership guidance. " +
		"See README for installation, examples, and known limitations.\n\n" +
		"For upgrade notes, see " + releaseBlobBase + tag + "/CHANGELOG.md.\n"
}

func requireContainsAll(t *testing.T, rendered string, wants []string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(rendered, want) {
			t.Errorf("rendered header is missing %q", want)
		}
	}
}

func requireContainsNone(t *testing.T, rendered string, unwanted []string) {
	t.Helper()
	for _, bad := range unwanted {
		if strings.Contains(rendered, bad) {
			t.Errorf("rendered header must not contain %q", bad)
		}
	}
}

func TestReleaseHeaderRendersPerTag(t *testing.T) {
	t.Run(releaseTagV010, func(t *testing.T) {
		rendered := renderReleaseHeader(t, releaseTagV010)
		if !strings.HasPrefix(rendered, "First public open-source release of GIN Index.\n") {
			t.Errorf("unexpected start: %q", rendered)
		}
		requireContainsNone(t, rendered, releaseV170OnlyMarkers)
	})

	t.Run(releaseTagV020, func(t *testing.T) {
		rendered := renderReleaseHeader(t, releaseTagV020)
		if !strings.HasPrefix(rendered, "First feature release since the public OSS launch.\n") {
			t.Errorf("unexpected start: %q", rendered)
		}
		requireContainsNone(t, rendered, releaseV170OnlyMarkers)
	})

	for _, tag := range releaseHeaderGenericTags {
		t.Run(tag, func(t *testing.T) {
			rendered := renderReleaseHeader(t, tag)
			prefix := "GIN Index " + tag + " release.\n\nThis release continues the library-first module surface and the current adopter guidance."
			if !strings.HasPrefix(rendered, prefix) {
				t.Errorf("unexpected start: %q", rendered)
			}
			requireContainsAll(t, rendered, append([]string{releaseBlobBase + tag + "/" + simdDeploymentGuidePath}, releaseSIMDPhrases...))
			if !strings.HasSuffix(rendered, "For upgrade notes, see "+releaseBlobBase+tag+"/CHANGELOG.md.\n") {
				t.Errorf("generic notes must end with the CHANGELOG pointer: %q", rendered)
			}
			requireContainsNone(t, rendered, releaseV170OnlyMarkers)
			if want := genericReleaseHeader(tag); rendered != want {
				t.Errorf("generic notes = %q, want %q", rendered, want)
			}
		})
	}

	t.Run(releaseTagV170, func(t *testing.T) {
		rendered := renderReleaseHeader(t, releaseTagV170)
		if !strings.HasPrefix(rendered, "GIN Index v1.7.0 release.\n") {
			t.Errorf("unexpected start: %q", rendered)
		}

		// The #102 boundary and the rebuild advisory.
		requireContainsAll(t, rendered, []string{
			"Reader-version boundary:",
			"`trigram_unicode_version`",
			"`ToLower`, `EmailDomain` and `URLHost`",
			"Upgrade all readers to this release before any writer records a new token.",
			"Rebuild advisory:",
			"Go 1.27 or newer",
			textUnicode1617,
			textNoDetectTool,
			"tracked in #112",
			"built with Go 1.21-1.26 are not affected",
		})

		// The #115 and #111 paragraphs, word for word.
		requireContainsAll(t, rendered, []string{releaseIssue115RegexCompanions, releaseIssue111TrigramMinLen})

		// The #113 rules and the two query-value warnings.
		requireContainsAll(t, rendered, []string{
			"Rollout order: upgrade every reader before a writer builds new indexes",
			"`+5`, `1e3`, `0x1p4`, `1_000`, `Inf` and `NaN` now return `ok=false`",
			"overflows float64 now returns `ok=false`",
			"`FailureMode`",
			"correctly rounded value",
			"`number_parser`",
			"`legacy_number_parser`",
			"`strings.ToLower`",
			"`gin.ToLower`, `gin.EmailDomain` and `gin.URLHost`",
			"`gin.RegexExtract(p, g)(raw)`",
			"Use `Normalized`",
			"does not fix a value that the caller prepared",
		})
		requireContainsNone(t, rendered, []string{"exported `gin.RegexExtractInt` now rejects"})
		if sentence := exportedOverflowSentence(rendered); sentence != "" {
			t.Errorf("a sentence pairs exported with overflow: %q", sentence)
		}
		mutated := strings.Replace(rendered, "The exported `gin.RegexExtractInt` accepts", "The exported `gin.RegexExtractInt` now rejects Overflow and accepts", 1)
		if mutated == rendered {
			t.Fatal("exported-function mutation target is not in the render")
		}
		if exportedOverflowSentence(mutated) == "" {
			t.Error("exportedOverflowSentence accepted a sentence that pairs exported with Overflow")
		}

		// SIMD sentence and CHANGELOG pointer under the rendered tag.
		requireContainsAll(t, rendered, append([]string{
			releaseBlobBase + releaseTagV170 + "/" + simdDeploymentGuidePath,
			releaseBlobBase + releaseTagV170 + "/CHANGELOG.md",
		}, releaseSIMDPhrases...))

		requireContainsNone(t, rendered, []string{"[D3", "In the file", "BEGIN FILE TEXT", "END FILE TEXT"})
	})
}

// exportedOverflowSentence returns the first sentence that pairs "exported" with
// "overflow", in any letter case, or "" if there is none.
func exportedOverflowSentence(rendered string) string {
	for _, line := range strings.Split(rendered, "\n") {
		for _, sentence := range strings.Split(line, ". ") {
			lower := strings.ToLower(sentence)
			if strings.Contains(lower, "exported") && strings.Contains(lower, "overflow") {
				return sentence
			}
		}
	}
	return ""
}

func TestReleaseHeaderExactLegacyRenders(t *testing.T) {
	// Copied from .goreleaser.yml at main, before the v1.7.0 branch existed.
	wants := map[string]string{
		releaseTagV010: "First public open-source release of GIN Index.\n\nThis `v0.1.0` cut publishes the library-first module surface and the current adopter guidance. See README for installation, examples, and the current known limitations.\n",
		releaseTagV020: "First feature release since the public OSS launch.\n\nHighlights:\n- Adaptive high-cardinality indexing keeps exact pruning for hot values while compacting the long tail.\n- Derived representations add companion transformer-backed query aliases via `gin.As(alias, value)`.\n- Indexes built by `v0.1.0` must be rebuilt; `Decode()` now expects wire format `v8`.\n",
	}
	for tag, want := range wants {
		if got := renderReleaseHeader(t, tag); got != want {
			t.Errorf("render for %s = %q, want %q", tag, got, want)
		}
	}

	wantGeneric := "GIN Index v1.6.0 release.\n\nThis release continues the library-first module surface and the current adopter guidance. The optional SIMD parser requires an opt-in build tag and a native dependency; see https://github.com/amikos-tech/ami-gin/blob/v1.6.0/docs/simd-deployment.md for loading and ownership guidance. See README for installation, examples, and known limitations.\n\nFor upgrade notes, see https://github.com/amikos-tech/ami-gin/blob/v1.6.0/CHANGELOG.md.\n"
	if got := renderReleaseHeader(t, releaseTagV160); got != wantGeneric {
		t.Errorf("render for %s = %q, want %q", releaseTagV160, got, wantGeneric)
	}
}

// validateV170Rules checks that each upgrade rule keeps all of its conditions on one line,
// so a wrong rule cannot pass because its words appear elsewhere. The conditions come from
// the CHANGELOG "Unreleased" bullets of #102 (reader-version boundary, rebuild advisory,
// lowering query-value warning), #113 (rollout order, RegexExtractInt, legacy number
// parser) and #115 (regex query-value warning). The rebuild advisory cites #112 only as
// the tracking issue for migration tooling.
func validateV170Rules(rendered string) error {
	rules := []struct {
		name       string
		match      func(line string) bool
		conditions []string
	}{
		{
			name:  "rebuild advisory",
			match: func(line string) bool { return strings.HasPrefix(line, "- Rebuild advisory:") },
			conditions: []string{
				"Rebuild advisory: rebuild indexes that ami-gin v1.6.0 or older built with a binary compiled by Go 1.27 or newer, if the data can hold " + textUnicode1617,
				"(`gin-index build` or `BuildFromParquet`, from the source JSON or Parquet)",
				"There is no in-place migration",
				textNoDetectTool,
				"Migration tooling is tracked in #112",
				"built with Go 1.21-1.26 are not affected",
			},
		},
		{
			name:  "legacy number parser",
			match: func(line string) bool { return strings.Contains(line, "`legacy_number_parser`") },
			conditions: []string{
				"`RegexExtractInt`",
				"without the new `number_parser` marker",
				"returns all row groups",
				"until you rebuild the index from source data",
				"Predicates on the raw source path and on other companions still prune",
			},
		},
		{
			name:  "stored function bullet",
			match: func(line string) bool { return strings.Contains(line, "now uses the same parser") },
			conditions: []string{
				"The stored function of a `RegexExtractInt` companion",
				"correctly rounded",
				"overflows float64 now returns `ok=false`",
				"used to be rejected under `NumericFailureMode`",
				"now falls under the companion's transformer `FailureMode`",
				"in hard mode (the default) `AddDocument` fails, and in soft mode only that companion value is skipped",
			},
		},
		{
			name:  "exported function bullet",
			match: func(line string) bool { return strings.Contains(line, "accepts only a plain decimal capture") },
			conditions: []string{
				"The exported `gin.RegexExtractInt`",
				"an optional leading minus sign, ASCII digits, at most one dot, and at least one digit",
				"`+5`, `1e3`, `0x1p4`, `1_000`, `Inf` and `NaN` now return `ok=false`",
			},
		},
		{
			name:  "lowering query-value warning",
			match: func(line string) bool { return strings.HasPrefix(line, "- Lowering companions:") },
			conditions: []string{
				"Lowering companions: on Go 1.27, a query value",
				"`strings.ToLower` can miss a match",
				"`Normalized`",
				"`gin.ToLower`, `gin.EmailDomain` and `gin.URLHost`",
			},
		},
		{
			name:  "regex query-value warning",
			match: func(line string) bool { return strings.HasPrefix(line, "- Regex companions:") },
			conditions: []string{
				"`gin.RegexExtract(p, g)(raw)`",
				"on another Go version can differ from the index",
				"`As`",
				"`Normalized`",
			},
		},
		{
			name:  "rollout order",
			match: func(line string) bool { return strings.HasPrefix(line, "- Rollout order:") },
			conditions: []string{
				"upgrade every reader before a writer builds new indexes",
				"ignores the `number_parser` marker",
				"`Normalized` there can prune a matching row group",
			},
		},
		{
			name:  "reader-version boundary",
			match: func(line string) bool { return strings.HasPrefix(line, "- Reader-version boundary:") },
			conditions: []string{
				"v1.6.0 readers",
				"`trigram_unicode_version`",
				"`ToLower`, `EmailDomain` and `URLHost`",
				"still prune",
				"Upgrade all readers to this release before any writer records a new token",
			},
		},
	}

	lines := strings.Split(rendered, "\n")
	for _, rule := range rules {
		var found []string
		for _, line := range lines {
			if rule.match(line) {
				found = append(found, line)
			}
		}
		if len(found) != 1 {
			return errors.Errorf("%s: want exactly one line, found %d", rule.name, len(found))
		}
		for _, condition := range rule.conditions {
			if !strings.Contains(found[0], condition) {
				return errors.Errorf("%s: line is missing %q", rule.name, condition)
			}
		}
	}
	return nil
}

func TestReleaseHeaderV170RulesRejectWrongAdvice(t *testing.T) {
	rendered := renderReleaseHeader(t, releaseTagV170)
	if err := validateV170Rules(rendered); err != nil {
		t.Fatalf("validateV170Rules on the real render: %v", err)
	}

	mutations := []struct{ old, replacement string }{
		{"ami-gin v1.6.0 or older", "this release"},
		{"Go 1.27 or newer", "Go 1.26"},
		{"rebuild indexes that ami-gin", "do not rebuild indexes that ami-gin"},
		{"if the data can hold", "unless the data can hold"},
		{textUnicode1617, "ASCII characters"},
		{"There is no in-place migration", "There is an in-place migration"},
		{textNoDetectTool, "a tool that detects affected indexes"},
		{"Migration tooling is tracked in #112", "Migration tooling is done"},
		{"returns all row groups (degrade", "keeps pruning (degrade"},
		{"until you rebuild the index from source data", "until you upgrade"},
		{"still prune the", "no longer prune the"},
		{"used to be rejected under `NumericFailureMode`", "is rejected as before"},
		{"it now falls under the companion's transformer `FailureMode`", "it is still rejected"},
		{"`gin-index build` or `BuildFromParquet`", "the build tool"},
		{"without the new `number_parser` marker ", ""},
		{"Predicates on the raw source path and on other companions still prune.", "Predicates on the raw source path and on other companions do not prune."},
		{"on the raw source path and on other companions still prune", "on other paths still prune"},
		{"another Go version can differ from the index. Use `Normalized`.", "another Go version can differ from the index."},
		{"`trigram_unicode_version`", "`trigram_version`"},
		{"`ToLower`, `EmailDomain` and `URLHost`", "`ToLower` and `URLHost`"},
		{"The stored function of a `RegexExtractInt` companion", "The exported `gin.RegexExtractInt`"},
		{"can miss a match", "cannot miss a match"},
		{"on Go 1.27, a query value", "on Go 1.26, a query value"},
		{"on Go 1.27, a query value", "a query value"},
		{"can differ from the index", "cannot differ from the index"},
		{"can differ from the index", "matches the index"},
		{"ignores the `number_parser` marker", "honours the `number_parser` marker"},
		{"can prune a matching row group", "is safe"},
		{"can prune a matching row group", "cannot prune a matching row group"},
		{"upgrade every reader before a writer", "upgrade a writer before every reader"},
		{"at most one dot", "any number of dots"},
		{"in hard mode (the default) `AddDocument` fails, and in soft mode only that companion value is skipped", "in soft mode (the default) `AddDocument` fails, and in hard mode only that companion value is skipped"},
	}
	for _, mutation := range mutations {
		t.Run(mutation.old, func(t *testing.T) {
			if !strings.Contains(rendered, mutation.old) {
				t.Fatalf("mutation target %q is not in the render", mutation.old)
			}
			mutated := strings.Replace(rendered, mutation.old, mutation.replacement, 1)
			if err := validateV170Rules(mutated); err == nil {
				t.Fatalf("validateV170Rules accepted %q -> %q", mutation.old, mutation.replacement)
			}
		})
	}
}

func TestReleaseHeaderMarkdownShape(t *testing.T) {
	for _, tag := range releaseHeaderTags {
		t.Run(tag, func(t *testing.T) {
			rendered := renderReleaseHeader(t, tag)
			if strings.Contains(rendered, "{{") || strings.Contains(rendered, "}}") {
				t.Error("rendered header holds a template marker")
			}
			if strings.HasPrefix(rendered, "\n") {
				t.Error("rendered header starts with a newline")
			}
			if strings.Contains(rendered, "\n\n\n") {
				t.Error("rendered header holds three newlines in a row")
			}
			if !strings.HasSuffix(rendered, "\n") || strings.HasSuffix(rendered, "\n\n") {
				t.Error("rendered header must end with exactly one newline")
			}
			lines := strings.Split(strings.TrimSuffix(rendered, "\n"), "\n")
			for i, line := range lines {
				if strings.TrimRight(line, " \t") != line {
					t.Errorf("line %d has trailing whitespace: %q", i+1, line)
				}
			}

			// Old tags keep their text, so the bullet rule applies to the newer ones only.
			if tag == releaseTagV010 || tag == releaseTagV020 {
				return
			}
			isBullet := func(line string) bool { return strings.HasPrefix(line, "- ") }
			for i, line := range lines {
				if !isBullet(line) {
					continue
				}
				if i == 0 || (!isBullet(lines[i-1]) && lines[i-1] != "") {
					t.Errorf("line %d: the line before a bullet list must be empty", i+1)
				}
				if i+1 >= len(lines) {
					t.Errorf("line %d: a bullet list must not end the notes", i+1)
				} else if !isBullet(lines[i+1]) && lines[i+1] != "" {
					t.Errorf("line %d: the line after a bullet list must be empty", i+1)
				}
			}
		})
	}
}
