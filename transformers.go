package gin

import (
	"math"
	"net"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/pkg/errors"
)

// ISODateToEpochMs parses RFC3339/ISO8601 strings to Unix milliseconds.
func ISODateToEpochMs(v any) (any, bool) {
	s, ok := v.(string)
	if !ok {
		return nil, false
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		t, err = time.Parse(time.RFC3339Nano, s)
		if err != nil {
			return nil, false
		}
	}
	return float64(t.UnixMilli()), true
}

// DateToEpochMs parses "2006-01-02" format to Unix milliseconds (midnight UTC).
func DateToEpochMs(v any) (any, bool) {
	s, ok := v.(string)
	if !ok {
		return nil, false
	}
	t, err := time.Parse("2006-01-02", s)
	if err != nil {
		return nil, false
	}
	return float64(t.UnixMilli()), true
}

// CustomDateToEpochMs returns a transformer for custom date formats.
func CustomDateToEpochMs(layout string) FieldTransformer {
	return func(v any) (any, bool) {
		s, ok := v.(string)
		if !ok {
			return nil, false
		}
		t, err := time.Parse(layout, s)
		if err != nil {
			return nil, false
		}
		return float64(t.UnixMilli()), true
	}
}

// ToLower normalizes strings to lowercase for case-insensitive queries.
//
// It lowercases with frozen Unicode 15.0.0 tables, independent of the Go
// toolchain, so an index built with one toolchain matches query values
// prepared with another (#102). The result equals strings.ToLower under Go
// 1.21-1.26. Callers that prepare query values for a ToLower, EmailDomain or
// URLHost companion must use gin.ToLower, gin.EmailDomain, gin.URLHost or the
// Normalized marker, not strings.ToLower: on Go 1.27 (Unicode 17.0.0)
// strings.ToLower differs for 55 runes and a query could miss a match.
func ToLower(v any) (any, bool) {
	s, ok := v.(string)
	if !ok {
		return nil, false
	}
	return frozenToLower(s), true
}

// IPv4ToInt converts IPv4 address strings to uint32 (as float64) for range queries.
func IPv4ToInt(v any) (any, bool) {
	s, ok := v.(string)
	if !ok {
		return nil, false
	}
	ip := net.ParseIP(s)
	if ip == nil {
		return nil, false
	}
	ip4 := ip.To4()
	if ip4 == nil {
		return nil, false
	}
	return float64(uint32(ip4[0])<<24 | uint32(ip4[1])<<16 | uint32(ip4[2])<<8 | uint32(ip4[3])), true
}

// SemVerToInt encodes semantic versions as integers: major*1000000 + minor*1000 + patch.
// Supports formats: "1.2.3", "v1.2.3", "1.2", "v1.2", "1.2.3-beta" (pre-release suffix ignored).
func SemVerToInt(v any) (any, bool) {
	s, ok := v.(string)
	if !ok {
		return nil, false
	}
	s = strings.TrimPrefix(s, "v")
	parts := strings.Split(s, ".")
	if len(parts) < 2 || len(parts) > 3 {
		return nil, false
	}
	major, err := strconv.Atoi(parts[0])
	if err != nil || major < 0 || major > 999 {
		return nil, false
	}
	minor, err := strconv.Atoi(parts[1])
	if err != nil || minor < 0 || minor > 999 {
		return nil, false
	}
	patch := 0
	if len(parts) == 3 {
		patchStr := strings.Split(parts[2], "-")[0]
		patch, err = strconv.Atoi(patchStr)
		if err != nil || patch < 0 || patch > 999 {
			return nil, false
		}
	}
	return float64(major*1000000 + minor*1000 + patch), true
}

// RegexExtract returns a transformer that extracts a substring via regex capture group.
// Pattern is compiled once at config time. Group 0 = full match, group 1+ = capture groups.
//
// This function compiles the pattern with the Unicode tables of the caller's
// Go toolchain. A value prepared with it and sent with As can differ from the
// index values on another Go version. Normalized uses the index's stored
// (frozen) pattern; see WithRegisteredTransformer.
func RegexExtract(pattern string, group int) FieldTransformer {
	re := regexp.MustCompile(pattern)
	return func(v any) (any, bool) {
		s, ok := v.(string)
		if !ok {
			return nil, false
		}
		matches := re.FindStringSubmatch(s)
		if len(matches) <= group {
			return nil, false
		}
		return matches[group], true
	}
}

// RegexExtractInt extracts a substring via regex and converts it to float64.
//
// The capture must be a plain decimal number: an optional leading minus sign,
// ASCII digits, at most one dot, and at least one digit. "+5", "1e3", "0x10",
// "1_000", "Inf", "NaN", spaces and an empty capture are rejected (ok=false),
// and so is a number that overflows float64. This narrows what the function
// accepted before (a behaviour change; the signature is the same). The result
// is correctly rounded and equals strconv.ParseFloat on every architecture. The
// function reconstructed from a stored index uses the same parser, so the two
// give the same value for the same capture.
//
// This function compiles the pattern with the Unicode tables of the caller's
// Go toolchain. A value prepared with it and sent with As can differ from the
// index values on another Go version. Normalized uses the index's stored
// (frozen) pattern; see WithRegisteredTransformer.
func RegexExtractInt(pattern string, group int) FieldTransformer {
	re := regexp.MustCompile(pattern)
	return func(v any) (any, bool) {
		s, ok := v.(string)
		if !ok {
			return nil, false
		}
		matches := re.FindStringSubmatch(s)
		if len(matches) <= group {
			return nil, false
		}
		n, ok := parseRegexNumber(matches[group])
		if !ok {
			return nil, false
		}
		return n, true
	}
}

// parseRegexNumber converts the capture of a RegexExtractInt companion to a
// float64. It is the only number parser of that transformer: the exported
// RegexExtractInt and the function that the builder, Decode and Normalized use
// both call it, so the same capture gives the same value everywhere.
//
// The accepted grammar is an optional leading '-', ASCII digits '0'-'9', at
// most one '.', and at least one digit. Everything else returns ok=false: "+5",
// "1e3", "1E3", "0x10", "1_000", "Inf", "NaN", spaces, non-ASCII digits and the
// empty string. A grammar match goes to strconv.ParseFloat, so the result is
// correctly rounded and bit-identical to it on every architecture; this code
// does no arithmetic on the digits. Any strconv error (a range error from
// overflow included) and any non-finite result return ok=false.
func parseRegexNumber(s string) (float64, bool) {
	i := 0
	if i < len(s) && s[i] == '-' {
		i++
	}
	digits := 0
	seenDot := false
	for ; i < len(s); i++ {
		switch c := s[i]; {
		case c >= '0' && c <= '9':
			digits++
		case c == '.' && !seenDot:
			seenDot = true
		default:
			return 0, false
		}
	}
	if digits == 0 {
		return 0, false
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsInf(f, 0) || math.IsNaN(f) {
		return 0, false
	}
	return f, true
}

// DurationToMs parses Go duration strings (e.g., "1h30m", "500ms") to milliseconds.
func DurationToMs(v any) (any, bool) {
	s, ok := v.(string)
	if !ok {
		return nil, false
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return nil, false
	}
	return float64(d.Milliseconds()), true
}

// EmailDomain extracts and lowercases the domain from an email address.
//
// The domain is lowercased with frozen Unicode 15.0.0 tables, independent of
// the Go toolchain. Prepare query values with this function or Normalized, not
// strings.ToLower; see ToLower.
func EmailDomain(v any) (any, bool) {
	s, ok := v.(string)
	if !ok {
		return nil, false
	}
	parts := strings.Split(s, "@")
	if len(parts) != 2 || parts[1] == "" {
		return nil, false
	}
	return frozenToLower(parts[1]), true
}

// URLHost extracts and lowercases the host from a URL.
//
// The host is lowercased with frozen Unicode 15.0.0 tables, independent of
// the Go toolchain. Prepare query values with this function or Normalized, not
// strings.ToLower; see ToLower.
func URLHost(v any) (any, bool) {
	s, ok := v.(string)
	if !ok {
		return nil, false
	}
	u, err := url.Parse(s)
	if err != nil || u.Host == "" {
		return nil, false
	}
	return frozenToLower(u.Host), true
}

// NumericBucket returns a transformer that buckets numeric values by size.
// Example: NumericBucket(100) transforms 150 -> 100, 250 -> 200.
func NumericBucket(size float64) FieldTransformer {
	return func(v any) (any, bool) {
		f, ok := v.(float64)
		if !ok {
			return nil, false
		}
		return math.Floor(f/size) * size, true
	}
}

// BoolNormalize normalizes various boolean-like values to actual booleans.
// Handles: bool, "true"/"false"/"yes"/"no"/"1"/"0"/"on"/"off", float64 (0 = false).
func BoolNormalize(v any) (any, bool) {
	switch val := v.(type) {
	case bool:
		return val, true
	case string:
		switch strings.ToLower(val) {
		case "true", "yes", "1", "on":
			return true, true
		case "false", "no", "0", "off":
			return false, true
		}
	case float64:
		return val != 0, true
	}
	return nil, false
}

// CIDRToRange parses a CIDR notation string and returns the start and end IP addresses
// as float64 values suitable for use with GTE/LTE predicates on IPv4ToInt-transformed fields.
// Example: CIDRToRange("192.168.1.0/24") returns (3232235776, 3232236031, nil)
func CIDRToRange(cidr string) (start, end float64, err error) {
	_, network, err := net.ParseCIDR(cidr)
	if err != nil {
		return 0, 0, err
	}

	ip4 := network.IP.To4()
	if ip4 == nil {
		return 0, 0, errors.New("IPv6 not supported")
	}

	// Start IP is the network address
	startIP := uint32(ip4[0])<<24 | uint32(ip4[1])<<16 | uint32(ip4[2])<<8 | uint32(ip4[3])

	// Calculate end IP from mask
	ones, bits := network.Mask.Size()
	if bits != 32 {
		return 0, 0, errors.New("IPv6 not supported")
	}

	// Host bits are the inverse of the mask
	hostBits := uint32(32 - ones)
	endIP := startIP | (1<<hostBits - 1)

	return float64(startIP), float64(endIP), nil
}

// InSubnetAs creates predicates to check if an IP field (transformed with
// IPv4ToInt under the provided alias) falls within a CIDR subnet range.
// Example: InSubnetAs("$.client_ip", "ipv4_int", "192.168.1.0/24") returns
// predicates for 192.168.1.0-255.
// Panics if CIDR is invalid - use CIDRToRange for error handling.
func InSubnetAs(path, alias, cidr string) []Predicate {
	start, end, err := CIDRToRange(cidr)
	if err != nil {
		panic("invalid CIDR: " + err.Error())
	}
	return []Predicate{
		{Path: path, Operator: OpGTE, Value: As(alias, start)},
		{Path: path, Operator: OpLTE, Value: As(alias, end)},
	}
}

// InSubnet creates predicates using the conventional IPv4 companion alias
// "ipv4_int". Use InSubnetAs when a path is configured with a different alias.
func InSubnet(path, cidr string) []Predicate {
	return InSubnetAs(path, "ipv4_int", cidr)
}
