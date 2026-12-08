package gin

import (
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/pkg/errors"
)

// releaseHeaderIndent is the indent of the "release.header" literal block in .goreleaser.yml.
const releaseHeaderIndent = 4

const releaseHeaderKeyLine = "  header: |"

const releaseHeaderV170Condition = "eq .Tag \"v1.7.0\""

var (
	releaseHeaderTerminatorPattern = regexp.MustCompile(`^ {0,2}[A-Za-z0-9_.-]+:(\s|$)`)
	releaseHeaderActionPattern     = regexp.MustCompile(`\{\{-?\s*(if|else if|else|end)\b([^}]*?)\s*-?\}\}`)
)

// extractReleaseHeader returns the text of the "  header: |" literal block with the
// YAML rules a parser applies: the indent comes off, blank lines stay empty, and
// trailing blank lines clip to one final newline.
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
		if trimmed == "" {
			block = append(block, "")
			continue
		}
		indent := len(line) - len(trimmed)
		if strings.TrimLeft(line, " \t") == "" {
			return "", errors.Errorf("header line %d: blank line holds a tab", i+1)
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
		case "else if", "else":
			if !open || sawElse {
				return nil, errors.Errorf("unexpected %q", keyword)
			}
			current.body = header[bodyFrom:m[0]]
			branches = append(branches, current)
			if keyword == "else" {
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
			want:  "a\n\nb\n",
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
			name:  "spaces on a blank line are dropped",
			input: releaseHeaderYAML("    a\n        \n    b\n"),
			want:  "a\n\nb\n",
		},
		{
			name:  "short space-only line is a blank line",
			input: releaseHeaderYAML("    a\n  \n    b\n"),
			want:  "a\n\nb\n",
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
			wantErr: "indent must be 4 spaces",
		},
		{
			name:    "first line with 3 spaces",
			input:   releaseHeaderYAML("   a\n    b\n"),
			wantErr: "indent must be 4 spaces",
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
			wantErr: "blank line holds a tab",
		},
		{
			name:    "under-indented prose at indent 3",
			input:   releaseHeaderYAML("    a\n   b\n"),
			wantErr: "under-indented",
		},
		{
			name:    "under-indented prose at indent 2 that is not a key",
			input:   releaseHeaderYAML("    a\n  b c\n"),
			wantErr: "under-indented",
		},
		{
			name:    "list item at indent 2",
			input:   releaseHeaderYAML("    a\n  - x\n"),
			wantErr: "under-indented",
		},
		{
			name:    "key-like line at indent 1",
			input:   releaseHeaderYAML("    a\n b: 1\n"),
			wantErr: "under-indented",
		},
		{
			name:    "empty block",
			input:   releaseHeaderYAML("changelog:\n  sort: asc\n"),
			wantErr: "indent must be 4 spaces",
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
			wantErr: "more than once",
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

func TestReleaseHeaderBranchOrder(t *testing.T) {
	header, err := extractReleaseHeader(string(readTestFile(t, filepath.Join(repositoryRoot(t), ".goreleaser.yml"))))
	if err != nil {
		t.Fatalf("extractReleaseHeader: %v", err)
	}
	branches, err := splitReleaseHeaderBranches(header)
	if err != nil {
		t.Fatalf("splitReleaseHeaderBranches: %v", err)
	}
	got := make([]string, 0, len(branches))
	for _, branch := range branches {
		got = append(got, branch.condition)
	}
	want := []string{`eq .Tag "v0.1.0"`, `eq .Tag "v0.2.0"`, releaseHeaderV170Condition, ""}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("branch conditions = %q, want %q", got, want)
	}
}
