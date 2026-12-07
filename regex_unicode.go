package gin

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp/syntax"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/pkg/errors"
)

// Regex companions and Unicode tables (#115).
//
// Go's regexp resolves \p{..}, \P{..} and case folding with the Unicode tables
// of the toolchain that compiles the pattern. A builder and a reader on
// different toolchains can then extract different companion values from the
// same raw input. The builder therefore stores a "frozen" pattern: the parsed
// tree with every Unicode class expanded to explicit ranges and every
// case-folded literal expanded to an explicit class of its fold orbit, using
// the builder's tables. A reader that compiles the frozen text matches exactly
// like the builder.

// Reserved regex params keys. The builder owns them: registration rejects
// params that already hold any of them.
const (
	regexParamSourcePattern = "source_pattern"
	regexParamFrozenUnicode = "frozen_unicode"
	// regexParamNumberParser names the number parser of a RegexExtractInt
	// spec (#113). The builder writes it with the value
	// regexNumberParserStrict. A stored RegexExtractInt spec without it, or
	// with a value this reader does not know, holds numbers from another
	// parser, and its companion returns every row group.
	regexParamNumberParser = "number_parser"
)

// regexNumberParserStrict is the value of number_parser for numbers parsed by
// parseRegexNumber: plain decimal grammar, then strconv.ParseFloat.
const regexNumberParserStrict = "strict_decimal_v1"

// regexWireParams is the stored params layout of RegexExtract and
// RegexExtractInt. Pattern is the executable pattern (frozen text for a
// frozen spec). SourcePattern and FrozenUnicode are set only for a frozen
// spec; they are omitted for patterns the builder did not freeze. NumberParser
// is set only for RegexExtractInt specs that the builder wrote (#113); it is
// omitted for RegexExtract specs and for legacy specs, so those params keep
// their exact bytes. The exported RegexParams type is unchanged.
type regexWireParams struct {
	Pattern       string `json:"pattern"`
	Group         int    `json:"group"`
	SourcePattern string `json:"source_pattern,omitempty"`
	FrozenUnicode string `json:"frozen_unicode,omitempty"`
	NumberParser  string `json:"number_parser,omitempty"`
}

// isRegexTransformerSpec reports whether spec describes RegexExtract or
// RegexExtractInt, by ID or name (see specIsTransformer).
func isRegexTransformerSpec(spec TransformerSpec) bool {
	return specIsTransformer(spec, TransformerRegexExtract, TransformerRegexExtractInt)
}

// regexReservedMembers holds the reserved members that regexReservedParamMembers
// found: the raw value of each and whether the key was present.
type regexReservedMembers struct {
	source, frozen, numberParser          json.RawMessage
	hasSource, hasFrozen, hasNumberParser bool
}

// regexReservedParamMembers scans the top-level members of raw in their
// order and returns the reserved keys it holds. Keys match
// case-insensitively, like encoding/json matches struct fields. A reserved
// key present more than once (also with another case, or with the same
// spelling) is an error: a map decode would keep only one of them, and which
// one would depend on map order. The number_parser key must also be spelled
// exactly: a case-fold match with another spelling is an error even when it
// is the only one (#113). The flags are still set on these errors, so
// registration rejects such a key as reserved. JSON null holds no members.
func regexReservedParamMembers(raw json.RawMessage) (regexReservedMembers, error) {
	var found regexReservedMembers
	dec := json.NewDecoder(bytes.NewReader(raw))
	tok, err := dec.Token()
	if err != nil {
		return regexReservedMembers{}, errors.Wrap(err, "scan regex params")
	}
	if tok == nil {
		return found, nil
	}
	if delim, ok := tok.(json.Delim); !ok || delim != '{' {
		return regexReservedMembers{}, errors.New("regex params must be a JSON object")
	}
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return regexReservedMembers{hasSource: found.hasSource, hasFrozen: found.hasFrozen, hasNumberParser: found.hasNumberParser}, errors.Wrap(err, "scan regex params")
		}
		key, _ := keyTok.(string)
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			return regexReservedMembers{hasSource: found.hasSource, hasFrozen: found.hasFrozen, hasNumberParser: found.hasNumberParser}, errors.Wrap(err, "scan regex params")
		}
		switch {
		case strings.EqualFold(key, regexParamSourcePattern):
			if found.hasSource {
				return regexReservedMembers{hasSource: true, hasFrozen: found.hasFrozen, hasNumberParser: found.hasNumberParser}, errors.Errorf("regex params hold %s more than once", regexParamSourcePattern)
			}
			found.source, found.hasSource = value, true
		case strings.EqualFold(key, regexParamFrozenUnicode):
			if found.hasFrozen {
				return regexReservedMembers{hasSource: found.hasSource, hasFrozen: true, hasNumberParser: found.hasNumberParser}, errors.Errorf("regex params hold %s more than once", regexParamFrozenUnicode)
			}
			found.frozen, found.hasFrozen = value, true
		case strings.EqualFold(key, regexParamNumberParser):
			if found.hasNumberParser {
				return regexReservedMembers{hasSource: found.hasSource, hasFrozen: found.hasFrozen, hasNumberParser: true}, errors.Errorf("regex params hold %s more than once", regexParamNumberParser)
			}
			if key != regexParamNumberParser {
				return regexReservedMembers{hasSource: found.hasSource, hasFrozen: found.hasFrozen, hasNumberParser: true}, errors.Errorf("regex params spell %s with a different spelling: %q", regexParamNumberParser, key)
			}
			found.numberParser, found.hasNumberParser = value, true
		}
	}
	return found, nil
}

// decodeRegexWireParams decodes stored regex params. marked reports a frozen
// spec (source_pattern or frozen_unicode present). A marked spec must hold
// both keys, each once and as a non-empty JSON string. Any frozen_unicode
// value is accepted: an unfamiliar Unicode version never disables a frozen
// pattern. A number_parser member must be a non-empty JSON string; any value
// is accepted here, because an unknown value is the business of
// classifyRegexCompanion (fail open, not a format error).
func decodeRegexWireParams(raw json.RawMessage) (regexWireParams, bool, error) {
	var params regexWireParams
	if err := json.Unmarshal(raw, &params); err != nil {
		return regexWireParams{}, false, errors.Wrap(err, "unmarshal regex params")
	}
	if params.Group < 0 {
		return regexWireParams{}, false, errors.New("regex group must be non-negative")
	}
	members, err := regexReservedParamMembers(raw)
	if err != nil {
		return regexWireParams{}, false, err
	}
	if members.hasNumberParser && !regexNonEmptyJSONString(members.numberParser) {
		return regexWireParams{}, false, errors.Errorf("%s must be a non-empty string", regexParamNumberParser)
	}
	if !members.hasSource && !members.hasFrozen {
		return params, false, nil
	}
	if !members.hasSource || !members.hasFrozen {
		return regexWireParams{}, false, errors.Errorf("incomplete frozen metadata: %s and %s must both be present", regexParamSourcePattern, regexParamFrozenUnicode)
	}
	for _, field := range []struct {
		name  string
		value json.RawMessage
	}{{regexParamSourcePattern, members.source}, {regexParamFrozenUnicode, members.frozen}} {
		if !regexNonEmptyJSONString(field.value) {
			return regexWireParams{}, false, errors.Errorf("incomplete frozen metadata: %s must be a non-empty string", field.name)
		}
	}
	return params, true, nil
}

// regexNonEmptyJSONString reports whether value is a JSON string that is not
// empty.
func regexNonEmptyJSONString(value json.RawMessage) bool {
	var s string
	return len(value) > 0 && value[0] == '"' && json.Unmarshal(value, &s) == nil && s != ""
}

// regexTableSensitive reports whether pattern may depend on the Unicode
// tables of the toolchain that compiles it. It is conservative: false
// positives only cost space (a pattern is frozen without need) or pruning (a
// legacy companion degrades). It is the source rule OR the tree rule.
func regexTableSensitive(pattern string) bool {
	if regexSourceSensitive(pattern) {
		return true
	}
	re, err := syntax.Parse(pattern, syntax.Perl)
	if err != nil {
		return true
	}
	return regexTreeSensitive(re)
}

// regexSourceSensitive is the lexical source rule. It flags any \p or \P
// escape, and any pattern that has an i flag in some flag group (scope is not
// tracked, so (?-i) counts too) plus a code point >= 0x80, written literally
// or as an escape (\xHH, \x{..}, octal). The tree rule cannot see these cases
// alone, because syntax.Parse resolves classes with the toolchain tables
// before the tree exists.
func regexSourceSensitive(pattern string) bool {
	hasIFlag := false
	hasNonASCII := false
	for i := 0; i < len(pattern); {
		r, size := utf8.DecodeRuneInString(pattern[i:])
		if r >= utf8.RuneSelf {
			hasNonASCII = true
			i += size
			continue
		}
		switch r {
		case '\\':
			i++
			if i >= len(pattern) {
				continue
			}
			next, nextSize := utf8.DecodeRuneInString(pattern[i:])
			i += nextSize
			switch {
			case next == 'p' || next == 'P':
				return true
			case next >= utf8.RuneSelf:
				hasNonASCII = true
			case next == 'x':
				value, consumed := scanHexEscape(pattern[i:])
				i += consumed
				if value >= 0x80 {
					hasNonASCII = true
				}
			case next >= '0' && next <= '7':
				value := int(next - '0')
				for n := 0; n < 2 && i < len(pattern) && pattern[i] >= '0' && pattern[i] <= '7'; n++ {
					value = value*8 + int(pattern[i]-'0')
					i++
				}
				if value >= 0x80 {
					hasNonASCII = true
				}
			}
		case '(':
			i++
			if strings.HasPrefix(pattern[i:], "?") {
				if flags, ok := scanFlagGroup(pattern[i+1:]); ok && strings.ContainsRune(flags, 'i') {
					hasIFlag = true
				}
			}
		default:
			i++
		}
	}
	return hasIFlag && hasNonASCII
}

// scanHexEscape reads the digits after \x: either {hex...} or two hex digits.
// It returns the value (saturated) and the bytes consumed.
func scanHexEscape(s string) (int, int) {
	value := 0
	add := func(c byte) bool {
		var d int
		switch {
		case c >= '0' && c <= '9':
			d = int(c - '0')
		case c >= 'a' && c <= 'f':
			d = int(c-'a') + 10
		case c >= 'A' && c <= 'F':
			d = int(c-'A') + 10
		default:
			return false
		}
		if value <= unicode.MaxRune {
			value = value*16 + d
		}
		return true
	}
	if strings.HasPrefix(s, "{") {
		i := 1
		for i < len(s) && add(s[i]) {
			i++
		}
		if i < len(s) && s[i] == '}' {
			i++
		}
		return value, i
	}
	i := 0
	for i < len(s) && i < 2 && add(s[i]) {
		i++
	}
	return value, i
}

// scanFlagGroup reads the text after "(?". It reports the flag characters and
// true when the text is a flag group: only characters from "imsU-", ended by
// ')' or ':'. "(?P<", "(?<" and a bare "(?:" are not flag groups.
func scanFlagGroup(s string) (string, bool) {
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case 'i', 'm', 's', 'U', '-':
			continue
		case ')', ':':
			return s[:i], i > 0
		default:
			return "", false
		}
	}
	return "", false
}

// regexTreeSensitive is the tree rule (#115): a FoldCase literal with a
// non-ASCII rune (its fold orbit can grow), or a char class with a non-ASCII
// range other than a negated-ASCII tail [lo..MaxRune] with lo <= 0x80, and
// other than the two stable ASCII fold partners U+017F and U+212A.
func regexTreeSensitive(re *syntax.Regexp) bool {
	switch re.Op {
	case syntax.OpLiteral:
		if re.Flags&syntax.FoldCase != 0 {
			for _, r := range re.Rune {
				if r >= utf8.RuneSelf {
					return true
				}
			}
		}
	case syntax.OpCharClass:
		for i := 0; i+1 < len(re.Rune); i += 2 {
			lo, hi := re.Rune[i], re.Rune[i+1]
			if hi < utf8.RuneSelf {
				continue
			}
			if hi == unicode.MaxRune && lo <= utf8.RuneSelf {
				continue
			}
			if lo == hi && (lo == 0x17F || lo == 0x212A) {
				continue
			}
			return true
		}
	}
	for _, sub := range re.Sub {
		if regexTreeSensitive(sub) {
			return true
		}
	}
	return false
}

// verifyFrozenRegexText checks that an executable (frozen) pattern requests
// no Unicode-table operation. It is lexical and runs before any parse. It
// fails on a \p or \P escape anywhere, on an i in any flag group outside a
// class, and on a \Q escape: String never writes one, and the quoted text
// would hide a later flag group from this scan. An escaped backslash
// followed by Q (\\Q) is a literal and passes. Explicit non-ASCII literals and
// ranges pass. It never parses, never regenerates from source_pattern and
// never re-freezes.
//
// The scan follows the item structure of the regexp/syntax class parser, so
// it ends a class at the same ']' as Go: a ']' at the first class position
// (after an optional '^') is a literal, "[:name:]" is read only at the start
// of a class item, and a range high endpoint is exactly one rune or one
// escape. When the scan and the parser disagree on a pattern, the pattern
// does not compile, and the companion degrades for that reason.
func verifyFrozenRegexText(pattern string) error {
	for i := 0; i < len(pattern); {
		switch {
		case pattern[i] == '\\':
			next, err := scanFrozenRegexEscape(pattern, i)
			if err != nil {
				return err
			}
			i = next
		case pattern[i] == '[':
			next, err := scanFrozenRegexClass(pattern, i)
			if err != nil {
				return err
			}
			i = next
		case strings.HasPrefix(pattern[i:], "(?"):
			if flags, ok := scanFlagGroup(pattern[i+2:]); ok && strings.ContainsRune(flags, 'i') {
				return errors.Errorf("frozen regex sets the case-insensitive flag at offset %d", i)
			}
			i++
		default:
			_, size := utf8.DecodeRuneInString(pattern[i:])
			i += size
		}
	}
	return nil
}

// scanFrozenRegexClass reads the bracket class that starts at pattern[start]
// and returns the offset after its closing ']' (or the pattern length when
// the class is not closed). It follows parseClass in regexp/syntax: each
// item is a "[:name:]" class, a Perl class escape, or one rune or escape,
// optionally followed by '-' and one more rune or escape as a range high
// endpoint. A '-' right before the closing ']' is a literal.
func scanFrozenRegexClass(pattern string, start int) (int, error) {
	i := start + 1
	if i < len(pattern) && pattern[i] == '^' {
		i++
	}
	first := true
	for i < len(pattern) {
		if pattern[i] == ']' && !first {
			return i + 1, nil
		}
		first = false
		if len(pattern)-i > 2 && pattern[i] == '[' && pattern[i+1] == ':' {
			if end := strings.Index(pattern[i+2:], ":]"); end >= 0 {
				i += 2 + end + 2
				continue
			}
		}
		if pattern[i] == '\\' && i+1 < len(pattern) && strings.IndexByte("dDsSwW", pattern[i+1]) >= 0 {
			i += 2
			continue
		}
		next, err := scanFrozenRegexClassChar(pattern, i)
		if err != nil {
			return 0, err
		}
		i = next
		if len(pattern)-i >= 2 && pattern[i] == '-' && pattern[i+1] != ']' {
			if i, err = scanFrozenRegexClassChar(pattern, i+1); err != nil {
				return 0, err
			}
		}
	}
	return len(pattern), nil
}

// scanFrozenRegexClassChar reads one class rune or escape at pattern[i] and
// returns the offset after it.
func scanFrozenRegexClassChar(pattern string, i int) (int, error) {
	if pattern[i] == '\\' {
		return scanFrozenRegexEscape(pattern, i)
	}
	_, size := utf8.DecodeRuneInString(pattern[i:])
	return i + size, nil
}

// scanFrozenRegexEscape reads the escape that starts at the backslash at
// pattern[i] and returns the offset after it. It fails on \p, \P and \Q. Like
// parseEscape in regexp/syntax, an octal escape takes up to three digits, \x
// takes two hex digits or a braced hex run, and any other escape takes one
// rune. A malformed escape takes one rune; such a pattern does not compile.
func scanFrozenRegexEscape(pattern string, i int) (int, error) {
	if i+1 >= len(pattern) {
		return len(pattern), nil
	}
	c, size := utf8.DecodeRuneInString(pattern[i+1:])
	switch c {
	case 'p', 'P':
		return 0, errors.Errorf("frozen regex requests a Unicode class at offset %d", i)
	case 'Q':
		return 0, errors.Errorf("frozen regex holds a \\Q quoted literal at offset %d", i)
	}
	end := i + 1 + size
	isOctal := func(j int) bool { return j < len(pattern) && pattern[j] >= '0' && pattern[j] <= '7' }
	isHex := func(j int) bool {
		if j >= len(pattern) {
			return false
		}
		b := pattern[j]
		return b >= '0' && b <= '9' || b >= 'a' && b <= 'f' || b >= 'A' && b <= 'F'
	}
	switch {
	case c == '0' || c >= '1' && c <= '7' && isOctal(end):
		for n := 0; n < 2 && isOctal(end); n++ {
			end++
		}
	case c == 'x' && end < len(pattern) && pattern[end] == '{':
		j := end + 1
		for isHex(j) {
			j++
		}
		if j > end+1 && j < len(pattern) && pattern[j] == '}' {
			end = j + 1
		}
	case c == 'x' && isHex(end) && isHex(end+1):
		end += 2
	}
	return end, nil
}

// freezeRegexPattern rewrites pattern so its meaning no longer depends on the
// reader's Unicode tables. syntax.Parse already expands \p classes to explicit
// ranges with this toolchain's tables; case-folded literals are expanded here
// into explicit classes of this toolchain's fold orbit. The result is
// rendered with (*syntax.Regexp).String.
//
// budget bounds the JSON-escaped length of the result. A lower bound of the
// rendered length is checked before rendering, so the rendered text stays
// within a constant factor of budget. The check bounds only the rendered
// text, not the parse or the expanded tree.
//
// The text is not idempotent after one pass (the stdlib re-factors String
// output), but repeated freezing reaches a fixed point. Freeze once at
// registration and store the text; never re-freeze to compare.
func freezeRegexPattern(pattern string, budget int) (string, error) {
	re, err := syntax.Parse(pattern, syntax.Perl)
	if err != nil {
		return "", errors.Wrap(err, "parse regex pattern")
	}
	re = freezeRegexNode(re)
	// The JSON form adds two quotes to the rendered text.
	if lower := frozenRegexLowerBound(re, budget) + 2; lower > budget {
		return "", errors.Errorf("frozen regex needs at least %d bytes, more than the limit of %d bytes", lower, budget)
	}
	frozen := re.String()
	encoded, err := json.Marshal(frozen)
	if err != nil {
		return "", errors.Wrap(err, "marshal frozen regex")
	}
	if len(encoded) > budget {
		return "", errors.Errorf("frozen regex is %d bytes, more than the limit of %d bytes", len(encoded), budget)
	}
	return frozen, nil
}

// frozenRegexLowerBound returns a lower bound of the rendered byte length of
// re, as (*syntax.Regexp).String writes it. It follows the char class layout
// of String (gaps for a class that holds 0 and MaxRune, no '-' between two
// adjacent runes) and counts each rune as at least its UTF-8 length, because
// String writes a rune either as itself (perhaps after a backslash) or as a
// longer escape. JSON encoding only adds bytes. The bound therefore never
// exceeds the real size, and a pattern whose frozen text fits is never
// rejected. It stops counting once the bound passes limit.
func frozenRegexLowerBound(re *syntax.Regexp, limit int) int {
	total := 0
	switch re.Op {
	case syntax.OpCharClass:
		total += 2
		addRange := func(lo, hi rune) {
			total += regexRuneLowerBound(lo)
			if lo != hi {
				if hi != lo+1 {
					total++
				}
				total += regexRuneLowerBound(hi)
			}
		}
		switch {
		case len(re.Rune) == 0:
			total += len(`^\x00-\x{10FFFF}`)
		case re.Rune[0] == 0 && re.Rune[len(re.Rune)-1] == unicode.MaxRune && len(re.Rune) > 2:
			total++
			for i := 1; i+1 < len(re.Rune)-1 && total <= limit; i += 2 {
				addRange(re.Rune[i]+1, re.Rune[i+1]-1)
			}
		default:
			for i := 0; i+1 < len(re.Rune) && total <= limit; i += 2 {
				addRange(re.Rune[i], re.Rune[i+1])
			}
		}
	case syntax.OpLiteral:
		for _, r := range re.Rune {
			total += regexRuneLowerBound(r)
		}
	}
	for _, sub := range re.Sub {
		if total > limit {
			return total
		}
		total += frozenRegexLowerBound(sub, limit-total)
	}
	return total
}

// regexRuneLowerBound is the fewest bytes String uses to write r: its UTF-8
// length, or 1 for a rune that has no UTF-8 form (String escapes it).
func regexRuneLowerBound(r rune) int {
	if n := utf8.RuneLen(r); n > 0 {
		return n
	}
	return 1
}

// regexFoldOrbit returns the sorted SimpleFold orbit of r with this
// toolchain's tables.
func regexFoldOrbit(r rune) []rune {
	orbit := []rune{r}
	for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
		orbit = append(orbit, f)
	}
	sort.Slice(orbit, func(i, j int) bool { return orbit[i] < orbit[j] })
	return orbit
}

// freezeRegexNode replaces every FoldCase literal with plain literals and
// explicit fold-orbit classes. Adjacent orbit runes merge into ranges, the
// canonical form, so the text reaches a fixed point.
func freezeRegexNode(re *syntax.Regexp) *syntax.Regexp {
	for i, sub := range re.Sub {
		re.Sub[i] = freezeRegexNode(sub)
	}
	if re.Op != syntax.OpLiteral || re.Flags&syntax.FoldCase == 0 {
		return re
	}
	base := re.Flags &^ syntax.FoldCase
	var parts []*syntax.Regexp
	var run []rune
	flush := func() {
		if len(run) > 0 {
			parts = append(parts, &syntax.Regexp{Op: syntax.OpLiteral, Flags: base, Rune: run})
			run = nil
		}
	}
	for _, r := range re.Rune {
		orbit := regexFoldOrbit(r)
		if len(orbit) == 1 {
			run = append(run, r)
			continue
		}
		flush()
		class := make([]rune, 0, 2*len(orbit))
		for _, o := range orbit {
			if n := len(class); n > 0 && class[n-1]+1 == o {
				class[n-1] = o
				continue
			}
			class = append(class, o, o)
		}
		parts = append(parts, &syntax.Regexp{Op: syntax.OpCharClass, Flags: base, Rune: class})
	}
	flush()
	if len(parts) == 1 {
		return parts[0]
	}
	return &syntax.Regexp{Op: syntax.OpConcat, Flags: base, Sub: parts}
}

// freezeRegexTransformerParams runs at registration of RegexExtract and
// RegexExtractInt (never on Decode). It rejects the builder-owned keys
// source_pattern, frozen_unicode and number_parser, for both IDs and in every
// spelling. For a RegexExtract pattern the detector does not flag it returns
// nil: the caller keeps its params bytes exactly. A flagged pattern is frozen
// with this toolchain's tables, and the returned params are a new buffer with
// the frozen pattern plus the original pattern and unicode.Version. A
// RegexExtractInt spec never returns nil: its params always get number_parser
// (#113), so the result is a new compact buffer with pattern, group, the frozen
// fields when the pattern was flagged, and number_parser. Unknown caller keys
// and caller spacing are not kept for it.
func freezeRegexTransformerParams(id TransformerID, params []byte) ([]byte, error) {
	// Any value of a reserved key (also "" or null) is rejected, also when
	// the key repeats or has another case. Other scan errors are reported by
	// decodeRegexWireParams below.
	if members, _ := regexReservedParamMembers(params); members.hasSource || members.hasFrozen || members.hasNumberParser {
		return nil, errors.Errorf("regex params must not set %s, %s or %s: the builder owns these fields", regexParamSourcePattern, regexParamFrozenUnicode, regexParamNumberParser)
	}
	wire, _, err := decodeRegexWireParams(params)
	if err != nil {
		return nil, err
	}
	numeric := id == TransformerRegexExtractInt
	stored := regexWireParams{Pattern: wire.Pattern, Group: wire.Group}
	if numeric {
		stored.NumberParser = regexNumberParserStrict
	}
	if regexTableSensitive(wire.Pattern) {
		frozen, err := freezeRegexPattern(wire.Pattern, maxConfigSize)
		if err != nil {
			return nil, errors.Wrap(err, "freeze regex pattern")
		}
		if err := verifyFrozenRegexText(frozen); err != nil {
			return nil, errors.Wrapf(err, "frozen regex %q fails verification", frozen)
		}
		stored.Pattern = frozen
		stored.SourcePattern = wire.Pattern
		stored.FrozenUnicode = unicode.Version
	} else if !numeric {
		return nil, nil
	}
	storedParams, err := json.Marshal(stored)
	if err != nil {
		return nil, errors.Wrap(err, "marshal regex params")
	}
	return storedParams, nil
}

// companionDegradation records why a companion returns every row group. It is
// index-owned and never stored: every Decode classifies again.
type companionDegradation struct {
	reason DegradeReason
	detail string
	// placeholder is true when the stored pattern did not compile, so the
	// companion function is regexDegradedPlaceholder and never produces a
	// value. It is tracked apart from reason: a marked spec that fails the
	// verifier and also fails to compile reports unverified_frozen_regex.
	// NewBuilder rejects a config with such a companion.
	placeholder bool
}

// regexDegradedPlaceholder stands in for a regex companion whose stored
// pattern did not compile. It never produces a value. Query safety does not
// depend on it: the degraded marker drives the query guard.
func regexDegradedPlaceholder(any) (any, bool) { return nil, false }

// classifyRegexCompanion is the one read-side classification of a stored
// RegexExtract or RegexExtractInt spec, for config-backed and
// representation-only specs alike. It never freezes and never uses
// source_pattern: it runs the stored executable pattern.
//
// An error means invalid params (bad JSON, wrong types, negative group,
// incomplete frozen metadata, an ID that is not a regex ID); Decode fails.
// Otherwise it returns the function and, for an unsafe companion, a
// degradation:
//   - marked spec whose pattern fails verifyFrozenRegexText: unverified_frozen_regex
//   - pattern does not compile: regex_compile_failed
//   - compile timed out: regex_compile_timeout
//   - unmarked spec the detector flags: legacy_unfrozen_regex
//   - RegexExtractInt spec without number_parser=strict_decimal_v1 (or with a
//     value this reader does not know): legacy_number_parser (#113)
//
// A RegexExtractInt spec that is also degraded for one of the first four
// reasons reports that reason, and its Detail also names the number-parser
// cause: one entry, no cause lost. The number_parser key is not valid on a
// RegexExtract spec; that is an error.
//
// A degraded companion keeps its compiled function when the pattern
// compiled, so a decoded config reused by NewBuilder extracts as before #115.
// Otherwise the function is a placeholder that never produces a value, and
// the degradation is marked so NewBuilder rejects the config.
func classifyRegexCompanion(spec TransformerSpec) (FieldTransformer, *companionDegradation, error) {
	if spec.ID != TransformerRegexExtract && spec.ID != TransformerRegexExtractInt {
		return nil, nil, errors.Errorf("transformer name %q does not match transformer id %d", spec.Name, spec.ID)
	}
	params, marked, err := decodeRegexWireParams(spec.Params)
	if err != nil {
		return nil, nil, err
	}
	numberParserDetail := ""
	switch {
	case spec.ID == TransformerRegexExtract && params.NumberParser != "":
		return nil, nil, errors.Errorf("%s is valid on a regex_extract_int spec only", regexParamNumberParser)
	case spec.ID == TransformerRegexExtractInt && params.NumberParser == "":
		numberParserDetail = "stored numbers come from the pre-#113 number parser, which is not correctly rounded and differs between CPUs; rebuild the index to restore pruning"
	case spec.ID == TransformerRegexExtractInt && params.NumberParser != regexNumberParserStrict:
		numberParserDetail = fmt.Sprintf("%s value %q is unknown to this reader; upgrade the library or rebuild the index", regexParamNumberParser, params.NumberParser)
	}
	// finish adds the number-parser cause to the degradation of any return
	// path. A #115 reason keeps its code and its placeholder flag.
	finish := func(degraded *companionDegradation) *companionDegradation {
		switch {
		case numberParserDetail == "":
			return degraded
		case degraded == nil:
			return &companionDegradation{reason: DegradeReasonLegacyNumberParser, detail: numberParserDetail}
		}
		degraded.detail += "; " + numberParserDetail
		return degraded
	}
	var degraded *companionDegradation
	if marked {
		if err := verifyFrozenRegexText(params.Pattern); err != nil {
			degraded = &companionDegradation{reason: DegradeReasonUnverifiedFrozenRegex, detail: err.Error()}
		}
	}
	re, err := compileRegexWithTimeout(params.Pattern, regexCompileDeadline)
	if err != nil {
		if degraded == nil {
			degraded = &companionDegradation{reason: DegradeReasonRegexCompileFailed, detail: err.Error()}
			var compileErr *regexCompileError
			if errors.As(err, &compileErr) && compileErr.timeout {
				degraded = &companionDegradation{reason: DegradeReasonRegexCompileTimeout, detail: err.Error()}
			}
		}
		degraded.placeholder = true
		return regexDegradedPlaceholder, finish(degraded), nil
	}
	if degraded == nil && !marked && regexTableSensitive(params.Pattern) {
		degraded = &companionDegradation{
			reason: DegradeReasonLegacyUnfrozenRegex,
			detail: "stored pattern has no frozen metadata and may depend on the Unicode tables of the reader; rebuild the index to restore pruning",
		}
	}
	return regexExtractFunc(re, params.Group, spec.ID == TransformerRegexExtractInt), finish(degraded), nil
}

// reconstructStoredTransformer rebuilds the function of a stored spec. A
// regex spec (by ID or name) goes through classifyRegexCompanion, which can
// also return a degradation; any other spec goes through
// ReconstructTransformer. Each caller keeps its own error policy.
func reconstructStoredTransformer(spec TransformerSpec) (FieldTransformer, *companionDegradation, error) {
	if isRegexTransformerSpec(spec) {
		return classifyRegexCompanion(spec)
	}
	fn, err := ReconstructTransformer(spec.ID, spec.Params)
	return fn, nil, err
}

// upgradeLegacyNumberParsers registers a RegexExtractInt spec again with the
// number_parser marker when a decoded config holds it without the marker or
// with a value this reader does not know (#113). NewBuilder runs it, so the
// builder writes values with parseRegexNumber and says so. The new spec is a
// compact buffer re-marshalled from the decoded fields (pattern, group,
// source_pattern, frozen_unicode, number_parser=strict_decimal_v1); unknown
// params keys and the original spacing are not kept.
// The function and the degradation of each upgraded companion are computed
// again from the new spec: the number-parser cause goes away, and any other
// cause (legacy_unfrozen_regex, an unverified frozen pattern) stays.
//
// A companion whose degradation is a placeholder (its pattern did not
// compile, or the compile timed out at Decode) is left as it is: a new compile
// could succeed and hide the placeholder from checkExecutableTransformers.
//
// The config of NewBuilder is a copy by value, and its two maps are shared
// with the decoded index. The upgrade therefore never writes into them: it
// replaces the maps of c with deep copies first. When nothing needs an
// upgrade, c is not touched.
func (c *GINConfig) upgradeLegacyNumberParsers() error {
	type target struct {
		path  string
		index int
	}
	var targets []target
	for path, registrations := range c.representationTransformers {
		for i, registered := range registrations {
			if !registered.Serializable || registered.Transformer.ID != TransformerRegexExtractInt {
				continue
			}
			if registered.degraded != nil && registered.degraded.placeholder {
				continue
			}
			wire, _, err := decodeRegexWireParams(registered.Transformer.Params)
			if err != nil {
				return errors.Wrapf(err, "upgrade number parser of %s alias %q", registered.SourcePath, registered.Alias)
			}
			if wire.NumberParser == regexNumberParserStrict {
				continue
			}
			targets = append(targets, target{path, i})
		}
	}
	if len(targets) == 0 {
		return nil
	}

	specs := make(map[string][]RepresentationSpec, len(c.representationSpecs))
	for path, list := range c.representationSpecs {
		specs[path] = append([]RepresentationSpec(nil), list...)
	}
	registrations := make(map[string][]registeredRepresentation, len(c.representationTransformers))
	for path, list := range c.representationTransformers {
		registrations[path] = append([]registeredRepresentation(nil), list...)
	}

	for _, t := range targets {
		registered := registrations[t.path][t.index]
		wire, _, err := decodeRegexWireParams(registered.Transformer.Params)
		if err != nil {
			return errors.Wrapf(err, "upgrade number parser of %s alias %q", registered.SourcePath, registered.Alias)
		}
		wire.NumberParser = regexNumberParserStrict
		params, err := json.Marshal(wire)
		if err != nil {
			return errors.Wrapf(err, "marshal upgraded params of %s alias %q", registered.SourcePath, registered.Alias)
		}
		spec := registered.Transformer
		spec.Params = params
		fn, degraded, err := classifyRegexCompanion(spec)
		if err != nil {
			return errors.Wrapf(err, "classify upgraded companion %s alias %q", registered.SourcePath, registered.Alias)
		}
		registered.Transformer = spec
		registered.FieldTransformer = fn
		registered.degraded = degraded
		registrations[t.path][t.index] = registered

		upgraded := false
		for i := range specs[t.path] {
			if specs[t.path][i].Alias == registered.Alias {
				specs[t.path][i].Transformer = spec
				upgraded = true
			}
		}
		if !upgraded {
			return errors.Errorf("upgrade number parser of %s alias %q: no matching spec", registered.SourcePath, registered.Alias)
		}
	}
	c.representationSpecs = specs
	c.representationTransformers = registrations
	return nil
}

// checkExecutableTransformers fails when a registration has no executable
// transformer: a decoded regex companion whose stored pattern did not compile
// (#115). The error names the source path, alias and reason. NewBuilder runs
// it; Decode does not, because a reader can still query such an index (the
// companion returns every row group).
func (c *GINConfig) checkExecutableTransformers() error {
	for _, representation := range collectRepresentationsFromConfig(c) {
		registered, ok := configRepresentationFor(c, representation)
		if !ok || registered.degraded == nil || !registered.degraded.placeholder {
			continue
		}
		return errors.Errorf("companion %s alias %q has no executable transformer (%s: %s); register the transformer again to build",
			registered.SourcePath, registered.Alias, registered.degraded.reason, registered.degraded.detail)
	}
	return nil
}
