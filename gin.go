package gin

import (
	"bytes"
	"encoding/json"
	"math"
	"sort"
	"strings"

	"github.com/pkg/errors"

	"github.com/amikos-tech/ami-gin/logging"
	"github.com/amikos-tech/ami-gin/telemetry"
)

const (
	MagicBytes = "GIN\x01"
	// Version is the binary format version. Decode rejects mismatches with
	// ErrVersionMismatch; the only migration path is to rebuild the index
	// with the target binary. Version history:
	//   v11: per-row-group distinct value counts in the AggregateIndex
	//        section so NIN drops a multi-value row group whose values all
	//        fall inside the query list (#63)
	//   v10: per-path AggregateIndex section so NE, NIN and IsNull stay
	//        sound when several documents share one DocID (#60)
	//   v9: compaction for ordered-string sections, including path
	//       directory names and string/adaptive term payloads
	//   v8: explicit companion transformer failure modes in serialized config
	//       and representation metadata (strict by default, soft-fail opt-in)
	//   v7: explicit representation metadata for derived alias routing
	//   v6: PathEntry.Mode byte + FlagTrigramIndex bit reassignment for
	//       adaptive high-cardinality indexing
	//   v5: never released; payloads are always rejected. Was an in-tree
	//       iteration of the adaptive string index section before the wire
	//       format was finalised in v6.
	//   v4: earlier pre-OSS format
	Version = 11
)

const (
	FlagHasDocIDMap uint16 = 1 << iota
)

const (
	defaultPrefixBlockSize = 16
)

const (
	internalRepresentationPathPrefix    = "__derived:"
	internalRepresentationPathSeparator = "#"
)

const (
	TypeString uint8 = 1 << iota
	TypeInt
	TypeFloat
	TypeBool
	TypeNull
)

const (
	FlagTrigramIndex uint8 = 1 << iota // path has trigram index for CONTAINS queries
)

// PathMode is the exclusive storage mode for a path entry.
// The zero value is the classic exact mode.
type PathMode uint8

const (
	// PathModeClassic keeps the full exact string index for a path.
	// Its user-facing string label remains "exact" because that describes the
	// query semantics more clearly than the internal mode name.
	PathModeClassic PathMode = iota
	// PathModeBloomOnly stores no exact term index and answers via bloom-filter fallback.
	PathModeBloomOnly
	// PathModeAdaptiveHybrid stores promoted exact terms plus lossy tail buckets.
	PathModeAdaptiveHybrid
)

type GINIndex struct {
	// GINIndex is immutable after `Finalize()` or `Decode()`; pathLookup is
	// derived, non-serialized state rebuilt once and then treated as read-only.
	Header                Header
	PathDirectory         []PathEntry
	GlobalBloom           *BloomFilter
	StringIndexes         map[uint16]*StringIndex
	AdaptiveStringIndexes map[uint16]*AdaptiveStringIndex
	NumericIndexes        map[uint16]*NumericIndex
	NullIndexes           map[uint16]*NullIndex
	AggregateIndexes      map[uint16]*AggregateIndex
	TrigramIndexes        map[uint16]*TrigramIndex
	StringLengthIndexes   map[uint16]*StringLengthIndex
	PathCardinality       map[uint16]*HyperLogLog
	DocIDMapping          []DocID
	Config                *GINConfig
	pathLookup            map[string]uint16
	representationLookup  map[string]map[string]uint16
	representationInfos   map[string][]RepresentationInfo
	representations       []RepresentationSpec
	// companionTransformers maps a companion path ID to the transformer spec
	// and function the index holds for it. Finalize and Decode build it, so
	// Normalized and the unknown-Unicode-token guard never read Config at query
	// time. See buildCompanionTransformers.
	companionTransformers map[uint16]companionTransformer
	// degradedCompanions lists every degraded regex companion (#115), sorted
	// by source path, then alias. Finalize and Decode build it from the
	// config and representation specs, also for companions that hold no
	// values. DegradedCompanions returns a copy.
	degradedCompanions []DegradedCompanion
	// trigramUnicodeToken is the raw serialized trigram_unicode_version; ""
	// means absent (= trigramUnicodeVersion). The index owns the serialized
	// token: Decode sets it, and Encode writes it back from here. Each
	// TrigramIndex keeps a copy for Search, and Encode refuses a TrigramIndex
	// whose foreign copy differs, so it never relabels foreign grams (#99).
	// companionReturnsAllRGs also reads it (#102).
	trigramUnicodeToken string
}

type Header struct {
	Magic             [4]byte
	Version           uint16
	Flags             uint16
	NumRowGroups      uint32
	NumDocs           uint64
	NumPaths          uint32
	CardinalityThresh uint32
}

type PathEntry struct {
	PathID        uint16
	PathName      string
	ObservedTypes uint8
	Cardinality   uint32
	// Mode is the exclusive string-evaluation mode for this path.
	Mode  PathMode
	Flags uint8
	// AdaptivePromotedTerms and AdaptiveBucketCount are derived metadata
	// populated from the adaptive section at decode time. They are not
	// persisted in the path directory; encoders must not rely on them.
	AdaptivePromotedTerms uint16
	AdaptiveBucketCount   uint16
}

type StringIndex struct {
	Terms     []string
	RGBitmaps []*RGSet
}

// AdaptiveStringIndex stores promoted exact terms plus lossy tail buckets.
// Terms must be sorted lexically; RGBitmaps is parallel to Terms. Values that
// are not promoted fall into one of len(BucketRGBitmaps) hash buckets, which
// may return false-positive row groups.
type AdaptiveStringIndex struct {
	// Terms holds the promoted exact-match values in sorted order.
	Terms []string
	// RGBitmaps[i] lists the row groups that contain Terms[i].
	RGBitmaps []*RGSet
	// BucketRGBitmaps partitions the long-tail terms by xxhash; len must be a
	// non-zero power of two. A bucket hit is a superset match (may include
	// row groups that do not actually contain the queried term).
	BucketRGBitmaps []*RGSet
}

// String returns the user-facing label used in CLI output and diagnostics.
func (m PathMode) String() string {
	switch m {
	case PathModeClassic:
		return "exact"
	case PathModeBloomOnly:
		return "bloom-only"
	case PathModeAdaptiveHybrid:
		return "adaptive-hybrid"
	default:
		return "unknown"
	}
}

// IsValid reports whether m is one of the declared PathMode constants.
// Decoders should call this on every byte read from disk before trusting
// the value; values outside the declared range indicate a corrupt payload.
func (m PathMode) IsValid() bool {
	switch m {
	case PathModeClassic, PathModeBloomOnly, PathModeAdaptiveHybrid:
		return true
	default:
		return false
	}
}

// NewAdaptiveStringIndex validates and constructs an adaptive string index.
func NewAdaptiveStringIndex(terms []string, rgBitmaps []*RGSet, bucketBitmaps []*RGSet) (*AdaptiveStringIndex, error) {
	if len(terms) != len(rgBitmaps) {
		return nil, errors.Errorf("adaptive rgbitmap count %d does not match term count %d", len(rgBitmaps), len(terms))
	}
	if !sort.StringsAreSorted(terms) {
		return nil, errors.New("adaptive terms must be sorted")
	}
	if len(bucketBitmaps) == 0 {
		return nil, errors.New("adaptive bucket count must be greater than 0")
	}
	if !isPowerOfTwo(len(bucketBitmaps)) {
		return nil, errors.Errorf("adaptive bucket count %d must be a power of two", len(bucketBitmaps))
	}

	for i, rgSet := range rgBitmaps {
		if rgSet == nil {
			return nil, errors.Errorf("adaptive promoted bitmap %d is nil", i)
		}
	}
	for i, rgSet := range bucketBitmaps {
		if rgSet == nil {
			return nil, errors.Errorf("adaptive bucket bitmap %d is nil", i)
		}
	}

	return &AdaptiveStringIndex{
		Terms:           terms,
		RGBitmaps:       rgBitmaps,
		BucketRGBitmaps: bucketBitmaps,
	}, nil
}

type NumericValueType uint8

const (
	NumericValueTypeIntOnly NumericValueType = iota
	NumericValueTypeFloatMixed
)

type NumericIndex struct {
	// ValueType is the numeric storage mode: int-only or float/mixed.
	ValueType    NumericValueType
	IntGlobalMin int64
	IntGlobalMax int64
	GlobalMin    float64
	GlobalMax    float64
	RGStats      []RGNumericStat
}

type RGNumericStat struct {
	IntMin   int64
	IntMax   int64
	Min      float64
	Max      float64
	HasValue bool
}

type NullIndex struct {
	NullRGBitmap    *RGSet
	PresentRGBitmap *RGSet
}

// AggregateIndex records, per path, evidence that only exists when several
// documents share one DocID (for example through RowGroupCodec). The negation
// operators NE, NIN and IsNull consult it; every other operator ignores it.
// A path without an entry has no row group in MultiValueRGs or AbsentRGs.
type AggregateIndex struct {
	// MultiValueRGs marks row groups where at least two documents carry the
	// path and the path holds at least two distinct values. Such a row group
	// always satisfies NE and NIN for any single value, because some
	// document holds a different one.
	MultiValueRGs *RGSet
	// AbsentRGs marks row groups holding at least two documents where at
	// least one document does not carry the path. Such a row group always
	// satisfies IsNull. One-document row groups are not recorded here:
	// IsNull derives them at query time from the root path's
	// NullIndex.PresentRGBitmap minus this path's NullIndex.PresentRGBitmap,
	// so no extra data is stored.
	AbsentRGs *RGSet
	// DistinctCounts holds one entry per set bit of MultiValueRGs, in bit
	// order: the number of distinct values the row group holds. Strings,
	// booleans, an explicit null and a container value (object or array)
	// each count once; a single numeric value adds one. A known count is
	// always at least 2. An entry of 0 means the count is unknown because
	// the row group's numeric values span a range. NIN drops a multi-value
	// row group when the count does not exceed the number of query terms it
	// matches, because then no value falls outside the list.
	DistinctCounts []uint32
}

type StringLengthIndex struct {
	GlobalMin uint32
	GlobalMax uint32
	RGStats   []RGStringLengthStat
}

type RGStringLengthStat struct {
	Min      uint32
	Max      uint32
	HasValue bool
}

type Operator uint8

const (
	OpEQ Operator = iota
	OpNE
	OpGT
	OpLT
	OpGTE
	OpLTE
	OpIN
	OpNIN
	OpIsNull
	OpIsNotNull
	OpContains
	OpRegex
)

type Predicate struct {
	Path     string
	Operator Operator
	Value    any
}

// RepresentationValue routes a predicate value to a derived companion index.
// Create it with As.
type RepresentationValue struct {
	Alias string
	Value any
}

// As routes a predicate to the companion with the given alias. The value is
// passed to the index verbatim: As does not apply the companion's transformer.
// The caller must prepare the value exactly as the builder did.
//
// For a ToLower, EmailDomain or URLHost companion, prepare the value with
// gin.ToLower, gin.EmailDomain or gin.URLHost, not strings.ToLower. Those
// lowercase with frozen Unicode 15.0.0 tables. strings.ToLower uses the Unicode
// tables of the Go toolchain; on Go 1.27 (Unicode 17.0.0) it differs for 55
// runes, and the query can then prune a row group that holds a match.
//
// To pass the raw source value instead, use Normalized: it applies the
// companion's stored transformer at query time.
func As(alias string, value any) RepresentationValue {
	if err := validateRepresentationAlias(alias); err != nil {
		panic(err.Error())
	}
	return RepresentationValue{Alias: alias, Value: value}
}

// NormalizedValue marks a query value as a raw source value that Evaluate must
// pass through the companion's own transformer. Create it with Normalized. A
// literal with an invalid alias matches no companion, and the predicate
// returns every row group.
type NormalizedValue struct {
	Alias string
	Value any
}

// Normalized is the sibling of As for companion queries. As sends a value that
// the caller already transformed, verbatim. Normalized sends the raw source
// value, and Evaluate applies the companion's stored transformer to it:
//
//	EQ("$.email", Normalized("domain", "Alice@Example.COM"))
//
// The reference is the transformer the index holds for the companion: the
// builder's function on an index returned by Finalize (including in-memory
// WithCustomTransformer functions), and the registry-reconstructed function
// on a Decoded index. Normalized(alias, raw) equals As(alias, T(raw)) only
// when T succeeds. It never prunes on a failure: if T reports ok=false, the
// alias is unknown, or the index holds no function for the companion, the
// predicate returns every row group.
//
// Evaluate calls the companion's transformer at query time. This includes a
// WithCustomTransformer function. That function must be safe for concurrent
// use. A panic in it is recovered, and the predicate returns every row group.
//
// The raw value must have the type that ingest sees. JSON numbers are float64,
// and Evaluate converts a json.Number to float64 before the transformer. A Go
// int is not converted: NumericBucket then reports ok=false and the predicate
// returns every row group.
//
// Normalized supports EQ, NE, GT, GTE, LT, LTE, IN and NIN. For IN and NIN,
// wrap every element, all with the same alias. Other operators, including
// Contains, Regex, IsNull and IsNotNull, return every row group. A list that
// mixes As and Normalized markers, mixes aliases, or mixes markers with plain
// values also returns every row group. A single Normalized value under IN or
// NIN also returns every row group. So does a list of Normalized values under
// EQ, NE, GT, GTE, LT or LTE.
//
// Do not wrap a value that is already transformed. EmailDomain and URLHost are
// not idempotent, so Normalized("domain", "example.com") fails open.
//
// For RegexExtract and RegexExtractInt companions, Normalized runs the
// pattern that the index stores (the frozen pattern for a Unicode-sensitive
// regex), so every reader extracts like the builder. An As value that you
// prepare by running the original regex yourself (gin.RegexExtract(p, g)(raw))
// can still differ across Go versions.
func Normalized(alias string, raw any) NormalizedValue {
	if err := validateRepresentationAlias(alias); err != nil {
		panic(err.Error())
	}
	return NormalizedValue{Alias: alias, Value: raw}
}

// FieldTransformer transforms a value before indexing.
// Returns (transformedValue, ok). If ok=false, the companion representation
// follows the registration's configured failure mode. Hard rejects the
// document; soft skips only the derived representation and keeps the source
// document indexed.
type FieldTransformer func(value any) (any, bool)

type IngestFailureMode string

const (
	IngestFailureHard IngestFailureMode = "hard"
	IngestFailureSoft IngestFailureMode = "soft"
)

// TransformerFailureMode is kept as a deprecated source-compatible alias for
// pre-phase-17 callers.
//
// Deprecated: use IngestFailureMode.
type TransformerFailureMode = IngestFailureMode

const (
	// Deprecated: use IngestFailureHard.
	TransformerFailureStrict = IngestFailureHard
	// Deprecated: use IngestFailureSoft.
	TransformerFailureSoft = IngestFailureSoft

	transformerFailureWireStrict = IngestFailureMode("strict")
	transformerFailureWireSoft   = IngestFailureMode("soft_fail")
)

type transformerRegistrationOptions struct {
	failureMode IngestFailureMode
}

type TransformerOption func(*transformerRegistrationOptions) error

func normalizeIngestFailureMode(mode IngestFailureMode) IngestFailureMode {
	if mode == "" {
		return IngestFailureHard
	}
	return mode
}

// validateIngestFailureMode is the public API validator. It rejects legacy
// transformer wire tokens "strict" and "soft_fail"; those are metadata-only.
func validateIngestFailureMode(mode IngestFailureMode) error {
	switch normalizeIngestFailureMode(mode) {
	case IngestFailureHard, IngestFailureSoft:
		return nil
	default:
		return errors.Errorf("invalid ingest failure mode %q", mode)
	}
}

func normalizeTransformerFailureMode(mode IngestFailureMode) IngestFailureMode {
	switch mode {
	case "", transformerFailureWireStrict:
		return IngestFailureHard
	case transformerFailureWireSoft:
		return IngestFailureSoft
	default:
		return mode
	}
}

// validateTransformerFailureMode is the transformer metadata validator. It
// accepts legacy wire tokens "strict" and "soft_fail" for v9 decode compatibility.
func validateTransformerFailureMode(mode IngestFailureMode) error {
	switch normalizeTransformerFailureMode(mode) {
	case IngestFailureHard, IngestFailureSoft:
		return nil
	default:
		return errors.Errorf("invalid transformer failure mode %q", mode)
	}
}

func resolveTransformerOptions(opts ...TransformerOption) (transformerRegistrationOptions, error) {
	options := transformerRegistrationOptions{
		failureMode: IngestFailureHard,
	}
	for _, opt := range opts {
		if err := opt(&options); err != nil {
			return transformerRegistrationOptions{}, err
		}
	}
	options.failureMode = normalizeIngestFailureMode(options.failureMode)
	return options, nil
}

func WithTransformerFailureMode(mode IngestFailureMode) TransformerOption {
	return func(options *transformerRegistrationOptions) error {
		if err := validateIngestFailureMode(mode); err != nil {
			return errors.Wrapf(err, "invalid transformer failure mode %q", mode)
		}
		options.failureMode = normalizeIngestFailureMode(mode)
		return nil
	}
}

// DegradeReason is a stable code for why a companion returns every row group.
type DegradeReason string

const (
	// DegradeReasonLegacyUnfrozenRegex: a regex companion without frozen
	// metadata whose pattern may depend on the reader's Unicode tables.
	DegradeReasonLegacyUnfrozenRegex DegradeReason = "legacy_unfrozen_regex"
	// DegradeReasonRegexCompileFailed: the stored regex does not compile on this reader.
	DegradeReasonRegexCompileFailed DegradeReason = "regex_compile_failed"
	// DegradeReasonRegexCompileTimeout: compiling the stored regex timed out.
	// It can be transient: the reason is not stored, and a later Decode can
	// restore pruning.
	DegradeReasonRegexCompileTimeout DegradeReason = "regex_compile_timeout"
	// DegradeReasonUnverifiedFrozenRegex: a regex marked as frozen still requests a Unicode-table operation.
	DegradeReasonUnverifiedFrozenRegex DegradeReason = "unverified_frozen_regex"
	// DegradeReasonLegacyNumberParser: a RegexExtractInt companion whose
	// stored numbers come from the number parser that #113 replaced, or from a
	// parser version this reader does not know. Rebuild the index to restore
	// pruning. When the companion is degraded for another reason too, that
	// reason is reported and its Detail names this cause.
	DegradeReasonLegacyNumberParser DegradeReason = "legacy_number_parser"
)

// DegradedCompanion describes one companion that returns every row group for
// every predicate on it. Other predicates in the same Evaluate call still
// prune.
type DegradedCompanion struct {
	SourcePath string
	Alias      string
	Reason     DegradeReason
	Detail     string
}

type RepresentationInfo struct {
	SourcePath  string
	Alias       string
	Transformer string
}

type RepresentationSpec struct {
	SourcePath   string          `json:"source_path"`
	Alias        string          `json:"alias"`
	TargetPath   string          `json:"target_path"`
	Transformer  TransformerSpec `json:"transformer"`
	Serializable bool            `json:"serializable"`
}

type registeredRepresentation struct {
	RepresentationSpec
	FieldTransformer FieldTransformer
	// degraded is set by Decode for a regex companion that must return every
	// row group (#115). Finalize copies it into the index.
	degraded *companionDegradation
}

type GINConfig struct {
	CardinalityThreshold uint32
	BloomFilterSize      uint32
	BloomFilterHashes    uint8
	EnableTrigrams       bool
	// TrigramMinLength is the shortest term, in characters, that makes
	// trigram grams. The builder only builds 3-character grams, so
	// NewBuilder clamps values above 3 to 3 (the stored config holds the
	// effective value), and values below 3 have no effect. A decoded index whose stored
	// value exceeds its trigram N makes Contains and Regex return all row
	// groups, because the writer skipped terms that still make grams (#111).
	TrigramMinLength        int
	HLLPrecision            uint8
	PrefixBlockSize         int
	AdaptiveMinRGCoverage   int
	AdaptivePromotedTermCap int
	AdaptiveCoverageCeiling float64
	AdaptiveBucketCount     int
	// ParserFailureMode and NumericFailureMode are builder-time ingest routing
	// knobs. They are never serialized into finalized indexes; see
	// SerializedConfig and writeConfig/readConfig for persisted config state.
	ParserFailureMode  IngestFailureMode
	NumericFailureMode IngestFailureMode
	// MaxStagedPaths caps staged JSON paths per document; see WithMaxStagedPaths for the full contract.
	MaxStagedPaths             int
	ftsPaths                   []string                              // paths to enable FTS on; empty means all paths
	representationSpecs        map[string][]RepresentationSpec       // canonical source path -> companion registrations
	representationTransformers map[string][]registeredRepresentation // canonical source path -> runtime companion transformers

	// Runtime-only observability fields. These are never serialized into the
	// on-wire config payload (see SerializedConfig and writeConfig/readConfig).
	Logger  logging.Logger    // noop by default; set via WithLogger
	Signals telemetry.Signals // disabled by default; set via WithSignals

	// EncoderProfile selects the zstd encoder memory profile used by every
	// encode path that reads this config (Encode, WriteSidecar,
	// EncodeToMetadata, S3 sidecars). Runtime-only, never serialized; a decoded
	// index always reads EncoderProfileDefault. Set via WithEncoderProfile;
	// WithEncodeProfile overrides it per call.
	EncoderProfile EncoderProfile
}

type ConfigOption func(*GINConfig) error

func WithFTSPaths(paths ...string) ConfigOption {
	return func(c *GINConfig) error {
		seen := make(map[string]string, len(paths))
		canonicalPaths := make([]string, 0, len(paths))
		for _, path := range paths {
			canonicalPath, err := canonicalizeSupportedPath(path)
			if err != nil {
				return err
			}
			if firstPath, exists := seen[canonicalPath]; exists {
				return errors.Errorf("duplicate canonical FTS path %q from %q and %q", canonicalPath, firstPath, path)
			}
			seen[canonicalPath] = path
			canonicalPaths = append(canonicalPaths, canonicalPath)
		}
		c.ftsPaths = canonicalPaths
		return nil
	}
}

func WithParserFailureMode(mode IngestFailureMode) ConfigOption {
	return func(c *GINConfig) error {
		if err := validateIngestFailureMode(mode); err != nil {
			return err
		}
		c.ParserFailureMode = normalizeIngestFailureMode(mode)
		return nil
	}
}

func WithNumericFailureMode(mode IngestFailureMode) ConfigOption {
	return func(c *GINConfig) error {
		if err := validateIngestFailureMode(mode); err != nil {
			return err
		}
		c.NumericFailureMode = normalizeIngestFailureMode(mode)
		return nil
	}
}

// WithMaxStagedPaths limits all distinct canonical JSON paths staged for one
// document, including internal companion representation paths. The root and
// object or array container paths count. Zero leaves staging unlimited.
//
// If the limit is exceeded, AddDocument returns a hard *IngestError with
// Layer() == IngestLayerResource. Path() is the path whose staging was
// rejected; when the rejection occurs inside a transformer's companion
// representation, Path() reports the source path that owns the companion,
// never the internal derived path. Object keys are visited in lexical order,
// so the rejected path is deterministic but need not be the first key in the
// input document. Value() is empty; Cause() reports the configured limit and a
// lower-bound count of the total paths the document requires. This builder
// resource failure is never softened by ParserFailureMode and is reported by
// AddDocument, not Finalize.
func WithMaxStagedPaths(limit int) ConfigOption {
	return func(c *GINConfig) error {
		if limit < 0 {
			return errors.New("max staged paths must be non-negative")
		}
		c.MaxStagedPaths = limit
		return nil
	}
}

func representationTargetPath(sourcePath, alias string) string {
	return internalRepresentationPathPrefix + sourcePath + internalRepresentationPathSeparator + alias
}

func isInternalRepresentationPath(path string) bool {
	return strings.HasPrefix(path, internalRepresentationPathPrefix)
}

func (c *GINConfig) representations(canonicalPath string) []registeredRepresentation {
	if c == nil || c.representationTransformers == nil {
		return nil
	}
	return c.representationTransformers[canonicalPath]
}

func validateRepresentationAlias(alias string) error {
	if alias == "" {
		return errors.New("representation alias required")
	}
	if strings.Contains(alias, internalRepresentationPathSeparator) {
		return errors.Errorf("representation alias %q must not contain %q", alias, internalRepresentationPathSeparator)
	}
	return nil
}

// addRepresentation registers one companion. degraded is set only by Decode,
// for a degraded regex companion (#115); other callers pass nil.
func (c *GINConfig) addRepresentation(canonicalPath, alias string, transformerSpec TransformerSpec, serializable bool, failureMode IngestFailureMode, fn FieldTransformer, degraded *companionDegradation) error {
	if err := validateRepresentationAlias(alias); err != nil {
		return errors.Wrapf(err, "transformer alias invalid for %s", canonicalPath)
	}
	if fn == nil {
		return errors.Errorf("transformer alias %q for %s requires a function", alias, canonicalPath)
	}
	if err := validateTransformerFailureMode(failureMode); err != nil {
		return errors.Wrapf(err, "transformer alias %q for %s", alias, canonicalPath)
	}
	if c.representationSpecs == nil {
		c.representationSpecs = make(map[string][]RepresentationSpec)
	}
	if c.representationTransformers == nil {
		c.representationTransformers = make(map[string][]registeredRepresentation)
	}

	for _, existing := range c.representationSpecs[canonicalPath] {
		if existing.Alias == alias {
			return errors.Errorf("duplicate transformer alias %q for %s", alias, canonicalPath)
		}
	}

	targetPath := representationTargetPath(canonicalPath, alias)
	failureMode = normalizeTransformerFailureMode(failureMode)
	transformerSpec.Path = canonicalPath
	transformerSpec.Alias = alias
	transformerSpec.TargetPath = targetPath
	transformerSpec.FailureMode = failureMode

	spec := RepresentationSpec{
		SourcePath:   canonicalPath,
		Alias:        alias,
		TargetPath:   targetPath,
		Transformer:  transformerSpec,
		Serializable: serializable,
	}
	c.representationSpecs[canonicalPath] = append(c.representationSpecs[canonicalPath], spec)
	c.representationTransformers[canonicalPath] = append(c.representationTransformers[canonicalPath], registeredRepresentation{
		RepresentationSpec: spec,
		FieldTransformer:   fn,
		degraded:           degraded,
	})
	return nil
}

func WithFieldTransformer(path string, fn FieldTransformer) ConfigOption {
	return func(c *GINConfig) error {
		return errors.Errorf("WithFieldTransformer(%q, fn) is no longer supported; use WithCustomTransformer(path, alias, fn)", path)
	}
}

func WithCustomTransformer(path, alias string, fn FieldTransformer, opts ...TransformerOption) ConfigOption {
	return func(c *GINConfig) error {
		options, err := resolveTransformerOptions(opts...)
		if err != nil {
			return err
		}
		canonicalPath, err := canonicalizeSupportedPath(path)
		if err != nil {
			return err
		}
		spec := NewTransformerSpec(canonicalPath, TransformerUnknown, nil)
		return c.addRepresentation(canonicalPath, alias, spec, false, options.failureMode, fn, nil)
	}
}

func withRegisteredTransformerJSON(path, alias string, id TransformerID, params any, opts ...TransformerOption) ConfigOption {
	return func(c *GINConfig) error {
		payload, err := jsonMarshal(params)
		if err != nil {
			return errors.Wrapf(err, "marshal transformer params for %s alias %q", path, alias)
		}
		return WithRegisteredTransformer(path, alias, id, payload, opts...)(c)
	}
}

// WithRegisteredTransformer registers a built-in transformer by ID with JSON
// params, so the companion can be reconstructed after Decode.
//
// Regex patterns (TransformerRegexExtract and TransformerRegexExtractInt) that
// may depend on the Unicode tables are frozen at registration with this
// toolchain's tables: \p{..}, \P{..}, (?i) with non-ASCII runes, and char
// classes with non-ASCII ranges that the detector classifies conservatively
// (for example [é-ü]). The stored params hold the frozen pattern, the original
// pattern and the Unicode version, so every reader extracts like the builder.
// A RegexExtract pattern the detector does not flag (for example order-(\d+))
// keeps its params bytes. A RegexExtractInt spec always stores the reserved
// key number_parser (value strict_decimal_v1), which names the number parser
// of its values (#113); its stored params are a new compact buffer, so unknown
// caller keys and caller spacing are not kept. The params keys source_pattern,
// frozen_unicode and number_parser are reserved; registration rejects them.
// In the stored params, pattern is the executable (frozen) pattern,
// source_pattern is the original pattern, and frozen_unicode is provenance
// only (readers do not use it to decide anything).
func WithRegisteredTransformer(path, alias string, id TransformerID, params []byte, opts ...TransformerOption) ConfigOption {
	return func(c *GINConfig) error {
		options, err := resolveTransformerOptions(opts...)
		if err != nil {
			return err
		}
		canonicalPath, err := canonicalizeSupportedPath(path)
		if err != nil {
			return err
		}
		// stored is local to this application: the option value can be
		// applied again (or concurrently) and must see the caller's params.
		var stored []byte
		if id == TransformerRegexExtract || id == TransformerRegexExtractInt {
			stored, err = freezeRegexTransformerParams(id, params)
			if err != nil {
				return errors.Wrapf(err, "regex transformer for %s alias %q", canonicalPath, alias)
			}
		}
		// A frozen pattern is a fresh buffer. Otherwise copy the caller's
		// params, so the stored spec never shares that buffer. The bytes do
		// not change.
		if stored == nil {
			stored = bytes.Clone(params)
		}
		fn, err := ReconstructTransformer(id, stored)
		if err != nil {
			return err
		}
		return c.addRepresentation(canonicalPath, alias, NewTransformerSpec(canonicalPath, id, stored), true, options.failureMode, fn, nil)
	}
}

func WithISODateTransformer(path, alias string, opts ...TransformerOption) ConfigOption {
	return WithRegisteredTransformer(path, alias, TransformerISODateToEpochMs, nil, opts...)
}

func WithDateTransformer(path, alias string, opts ...TransformerOption) ConfigOption {
	return WithRegisteredTransformer(path, alias, TransformerDateToEpochMs, nil, opts...)
}

func WithCustomDateTransformer(path, alias, layout string, opts ...TransformerOption) ConfigOption {
	return withRegisteredTransformerJSON(path, alias, TransformerCustomDateToEpochMs, CustomDateParams{Layout: layout}, opts...)
}

func WithToLowerTransformer(path, alias string, opts ...TransformerOption) ConfigOption {
	return WithRegisteredTransformer(path, alias, TransformerToLower, nil, opts...)
}

func WithIPv4Transformer(path, alias string, opts ...TransformerOption) ConfigOption {
	return WithRegisteredTransformer(path, alias, TransformerIPv4ToInt, nil, opts...)
}

func WithSemVerTransformer(path, alias string, opts ...TransformerOption) ConfigOption {
	return WithRegisteredTransformer(path, alias, TransformerSemVerToInt, nil, opts...)
}

// WithRegexExtractTransformer adds a regex-extract companion for path under alias.
//
// It registers TransformerRegexExtract with WithRegisteredTransformer, which
// freezes a Unicode-sensitive pattern at registration. In the stored params,
// pattern is the executable (frozen) pattern and source_pattern is the
// original pattern; see WithRegisteredTransformer. Prepare query values with
// Normalized, which runs the index's stored pattern.
func WithRegexExtractTransformer(path, alias, pattern string, group int, opts ...TransformerOption) ConfigOption {
	return withRegisteredTransformerJSON(path, alias, TransformerRegexExtract, RegexParams{Pattern: pattern, Group: group}, opts...)
}

// WithRegexExtractIntTransformer adds a companion for path under alias that
// extracts a number with a regex.
//
// It registers TransformerRegexExtractInt with WithRegisteredTransformer, which
// freezes a Unicode-sensitive pattern at registration. In the stored params,
// pattern is the executable (frozen) pattern and source_pattern is the
// original pattern; see WithRegisteredTransformer. The stored params also hold
// number_parser, the reserved key that marks the number parser (#113): a
// decoded index without it returns every row group for this companion, with
// the reason legacy_number_parser, until it is rebuilt. The capture must be a
// plain decimal number; see RegexExtractInt. Prepare query values with
// Normalized, which runs the index's stored pattern.
func WithRegexExtractIntTransformer(path, alias, pattern string, group int, opts ...TransformerOption) ConfigOption {
	return withRegisteredTransformerJSON(path, alias, TransformerRegexExtractInt, RegexParams{Pattern: pattern, Group: group}, opts...)
}

func WithDurationTransformer(path, alias string, opts ...TransformerOption) ConfigOption {
	return WithRegisteredTransformer(path, alias, TransformerDurationToMs, nil, opts...)
}

func WithEmailDomainTransformer(path, alias string, opts ...TransformerOption) ConfigOption {
	return WithRegisteredTransformer(path, alias, TransformerEmailDomain, nil, opts...)
}

func WithURLHostTransformer(path, alias string, opts ...TransformerOption) ConfigOption {
	return WithRegisteredTransformer(path, alias, TransformerURLHost, nil, opts...)
}

func WithNumericBucketTransformer(path, alias string, size float64, opts ...TransformerOption) ConfigOption {
	return withRegisteredTransformerJSON(path, alias, TransformerNumericBucket, NumericBucketParams{Size: size}, opts...)
}

func WithBoolNormalizeTransformer(path, alias string, opts ...TransformerOption) ConfigOption {
	return WithRegisteredTransformer(path, alias, TransformerBoolNormalize, nil, opts...)
}

// WithPrefixBlockSize configures the block size for front-coded prefix
// compression used in ordered string sections. Zero keeps the use-default
// sentinel (the library falls back to defaultPrefixBlockSize). Values above
// math.MaxUint16 are rejected because the on-wire entry count is encoded as
// uint16 (see prefix.go:writeCompressedTerms).
func WithPrefixBlockSize(blockSize int) ConfigOption {
	return func(c *GINConfig) error {
		if blockSize < 0 {
			return errors.New("prefix block size must be non-negative")
		}
		if blockSize > math.MaxUint16 {
			return errors.Errorf("prefix block size must be <= %d", math.MaxUint16)
		}
		c.PrefixBlockSize = blockSize
		return nil
	}
}

// WithAdaptiveMinRGCoverage sets the minimum number of row groups a term must
// cover to be eligible for promotion to the exact adaptive index.
// Terms below this threshold fall into the bucket layer.
func WithAdaptiveMinRGCoverage(minCoverage int) ConfigOption {
	return func(c *GINConfig) error {
		if minCoverage < 0 {
			return errors.New("adaptive min RG coverage must be non-negative")
		}
		c.AdaptiveMinRGCoverage = minCoverage
		return nil
	}
}

// WithAdaptivePromotedTermCap caps the number of terms promoted to the exact
// adaptive index per high-cardinality path. Zero disables adaptive mode.
func WithAdaptivePromotedTermCap(cap int) ConfigOption {
	return func(c *GINConfig) error {
		if cap < 0 {
			return errors.New("adaptive promoted term cap must be non-negative")
		}
		c.AdaptivePromotedTermCap = cap
		return nil
	}
}

// WithAdaptiveCoverageCeiling sets the maximum fraction of row groups a term
// may cover and still be eligible for promotion. Terms above the ceiling are
// treated as too-ubiquitous and fall through to the bucket layer.
// Must be in the open interval (0, 1).
func WithAdaptiveCoverageCeiling(ceiling float64) ConfigOption {
	return func(c *GINConfig) error {
		if ceiling <= 0 || ceiling >= 1 {
			return errors.New("adaptive coverage ceiling must be greater than 0 and less than 1")
		}
		c.AdaptiveCoverageCeiling = ceiling
		return nil
	}
}

// WithAdaptiveBucketCount sets the fan-out of the long-tail bucket layer.
// Must be a positive power of two. To disable adaptive mode, omit this
// option (and WithAdaptivePromotedTermCap) or build a GINConfig literal
// with AdaptiveBucketCount/AdaptivePromotedTermCap set to 0; this option
// rejects 0 to keep the builder path explicit.
func WithAdaptiveBucketCount(bucketCount int) ConfigOption {
	return func(c *GINConfig) error {
		if bucketCount <= 0 {
			return errors.New("adaptive bucket count must be greater than 0")
		}
		if !isPowerOfTwo(bucketCount) {
			return errors.New("adaptive bucket count must be a power of two")
		}
		c.AdaptiveBucketCount = bucketCount
		return nil
	}
}

func NewConfig(opts ...ConfigOption) (GINConfig, error) {
	cfg := DefaultConfig()
	for _, opt := range opts {
		if err := opt(&cfg); err != nil {
			return GINConfig{}, err
		}
	}
	if err := cfg.validate(); err != nil {
		return GINConfig{}, err
	}
	if err := cfg.checkSerializedSizeLimits(); err != nil {
		return GINConfig{}, err
	}
	return cfg, nil
}

func DefaultConfig() GINConfig {
	cfg := GINConfig{
		CardinalityThreshold:    10000,
		BloomFilterSize:         65536,
		BloomFilterHashes:       5,
		EnableTrigrams:          true,
		TrigramMinLength:        defaultTrigramN,
		HLLPrecision:            12,
		PrefixBlockSize:         defaultPrefixBlockSize,
		AdaptiveMinRGCoverage:   2,
		AdaptivePromotedTermCap: 64,
		AdaptiveCoverageCeiling: 0.80,
		AdaptiveBucketCount:     128,
		ParserFailureMode:       IngestFailureHard,
		NumericFailureMode:      IngestFailureHard,
	}
	normalizeObservability(&cfg)
	return cfg
}

// normalizeObservability installs noop/disabled observability defaults into cfg.
// It is called by DefaultConfig and by readConfig so decoded indexes are always
// safe before any boundary code consumes them.
func normalizeObservability(cfg *GINConfig) {
	if cfg.Logger == nil {
		cfg.Logger = logging.NewNoop()
	}
	if !cfg.Signals.Enabled() {
		cfg.Signals = telemetry.Disabled()
	}
}

// WithLogger sets a custom logger on the config. Nil is rejected; omitting
// the option leaves the noop default in place.
func WithLogger(logger logging.Logger) ConfigOption {
	return func(c *GINConfig) error {
		if logger == nil {
			return errors.New("logger cannot be nil")
		}
		c.Logger = logger
		return nil
	}
}

// WithSignals sets a Signals container on the config. Passing telemetry.Disabled()
// is valid and keeps the silent default behavior.
func WithSignals(signals telemetry.Signals) ConfigOption {
	return func(c *GINConfig) error {
		c.Signals = signals
		return nil
	}
}

// WithEncoderProfile sets the zstd encoder memory profile on the config so
// that every encode path reading the index config uses it. See EncoderProfile
// for the memory trade-off. Unknown values are rejected.
func WithEncoderProfile(profile EncoderProfile) ConfigOption {
	return func(c *GINConfig) error {
		if err := profile.validate(); err != nil {
			return errors.Wrap(err, "encoder profile")
		}
		c.EncoderProfile = profile
		return nil
	}
}

// configLogger returns a safe logger from cfg, collapsing nil configs to noop.
func configLogger(cfg *GINConfig) logging.Logger {
	if cfg == nil {
		return logging.NewNoop()
	}
	return logging.Default(cfg.Logger)
}

// configSignals returns a safe Signals from cfg, collapsing nil configs to disabled.
func configSignals(cfg *GINConfig) telemetry.Signals {
	if cfg == nil {
		return telemetry.Disabled()
	}
	if !cfg.Signals.Enabled() {
		return telemetry.Disabled()
	}
	return cfg.Signals
}

// AdaptiveEnabled reports whether adaptive high-cardinality indexing is enabled.
func (c GINConfig) AdaptiveEnabled() bool {
	return c.AdaptivePromotedTermCap > 0 && c.AdaptiveBucketCount > 0
}

func NewGINIndex() *GINIndex {
	return &GINIndex{
		Header: Header{
			Magic:   [4]byte{'G', 'I', 'N', 0x01},
			Version: Version,
		},
		PathDirectory:         make([]PathEntry, 0),
		StringIndexes:         make(map[uint16]*StringIndex),
		AdaptiveStringIndexes: make(map[uint16]*AdaptiveStringIndex),
		NumericIndexes:        make(map[uint16]*NumericIndex),
		NullIndexes:           make(map[uint16]*NullIndex),
		AggregateIndexes:      make(map[uint16]*AggregateIndex),
		TrigramIndexes:        make(map[uint16]*TrigramIndex),
		StringLengthIndexes:   make(map[uint16]*StringLengthIndex),
		PathCardinality:       make(map[uint16]*HyperLogLog),
		pathLookup:            make(map[string]uint16),
		representationLookup:  make(map[string]map[string]uint16),
		representationInfos:   make(map[string][]RepresentationInfo),
	}
}

func (c GINConfig) validate() error {
	if c.MaxStagedPaths < 0 {
		return errors.New("max staged paths must be non-negative")
	}
	if err := c.EncoderProfile.validate(); err != nil {
		return errors.Wrap(err, "encoder profile")
	}

	// Zero is the disable sentinel for AdaptivePromotedTermCap and
	// AdaptiveBucketCount; AdaptiveEnabled() reports false when either is 0.
	// The functional options reject 0 to keep the builder path explicit, but
	// validate() must accept 0 so struct-literal callers can disable adaptive
	// mode without invoking the options.
	if c.AdaptiveMinRGCoverage < 0 {
		return errors.New("adaptive min RG coverage must be non-negative")
	}
	if c.AdaptivePromotedTermCap < 0 {
		return errors.New("adaptive promoted term cap must be non-negative")
	}
	if c.AdaptiveBucketCount < 0 {
		return errors.New("adaptive bucket count must be non-negative")
	}

	// PrefixBlockSize=0 is the use-default sentinel (orderedStringBlockSize
	// falls back to defaultPrefixBlockSize). Negative values are rejected.
	// Values above math.MaxUint16 would silently overflow the uint16 entry
	// count on the wire (see prefix.go:writeCompressedTerms).
	if c.PrefixBlockSize < 0 {
		return errors.New("prefix block size must be non-negative")
	}
	if c.PrefixBlockSize > math.MaxUint16 {
		return errors.Errorf("prefix block size must be <= %d", math.MaxUint16)
	}

	if err := validateIngestFailureMode(c.ParserFailureMode); err != nil {
		return errors.Wrap(err, "parser failure mode invalid")
	}
	if err := validateIngestFailureMode(c.NumericFailureMode); err != nil {
		return errors.Wrap(err, "numeric failure mode invalid")
	}

	if c.AdaptiveEnabled() {
		if c.AdaptiveCoverageCeiling <= 0 || c.AdaptiveCoverageCeiling >= 1 {
			return errors.New("adaptive coverage ceiling must be greater than 0 and less than 1")
		}
		if !isPowerOfTwo(c.AdaptiveBucketCount) {
			return errors.New("adaptive bucket count must be a power of two")
		}
		if c.AdaptivePromotedTermCap > maxAdaptiveTermsPerPath {
			return errors.Errorf("adaptive promoted term cap must be <= %d", maxAdaptiveTermsPerPath)
		}
		if c.AdaptiveBucketCount > maxAdaptiveBucketsPerPath {
			return errors.Errorf("adaptive bucket count must be <= %d", maxAdaptiveBucketsPerPath)
		}
	}

	for canonicalPath, specs := range c.representationSpecs {
		seenAliases := make(map[string]struct{}, len(specs))
		for _, spec := range specs {
			if spec.SourcePath != canonicalPath {
				return errors.Errorf("transformer source path %q stored under %q", spec.SourcePath, canonicalPath)
			}
			if err := validateRepresentationAlias(spec.Alias); err != nil {
				return errors.Wrapf(err, "transformer alias invalid for %s", canonicalPath)
			}
			if _, exists := seenAliases[spec.Alias]; exists {
				return errors.Errorf("duplicate transformer alias %q for %s", spec.Alias, canonicalPath)
			}
			seenAliases[spec.Alias] = struct{}{}
			if want := representationTargetPath(canonicalPath, spec.Alias); spec.TargetPath != want {
				return errors.Errorf("transformer target path %q for %s alias %q must equal %q", spec.TargetPath, canonicalPath, spec.Alias, want)
			}
			if err := validateTransformerFailureMode(spec.Transformer.FailureMode); err != nil {
				return errors.Wrapf(err, "transformer failure mode invalid for %s alias %q", canonicalPath, spec.Alias)
			}
		}
		if len(c.representationTransformers[canonicalPath]) != len(specs) {
			return errors.Errorf("transformer function count mismatch for %s", canonicalPath)
		}
	}

	return nil
}

func (idx *GINIndex) rebuildPathLookup() error {
	canonicalDirectory := append([]PathEntry(nil), idx.PathDirectory...)
	lookup := make(map[string]uint16, len(idx.PathDirectory))
	originals := make(map[string]string, len(idx.PathDirectory))

	for i := range canonicalDirectory {
		entry := &canonicalDirectory[i]
		// Keep the explicit range guard ahead of the ordering check so corrupt
		// decodes report a precise out-of-range failure instead of a generic
		// out-of-order error.
		if int(entry.PathID) >= len(idx.PathDirectory) {
			return errors.Wrapf(ErrInvalidFormat, "path id %d out of range for %q", entry.PathID, entry.PathName)
		}
		if entry.PathID != uint16(i) {
			return errors.Wrapf(ErrInvalidFormat, "path id %d out of order at directory position %d for %q", entry.PathID, i, entry.PathName)
		}

		rawPath := entry.PathName
		canonical := rawPath
		if !isInternalRepresentationPath(rawPath) {
			canonical = NormalizePath(rawPath)
		}
		if firstPath, exists := originals[canonical]; exists {
			return errors.Wrapf(ErrInvalidFormat, "duplicate canonical path %q from %q and %q", canonical, firstPath, rawPath)
		}
		entry.PathName = canonical
		lookup[canonical] = entry.PathID
		originals[canonical] = rawPath
	}

	if err := idx.validatePathReferences(); err != nil {
		return err
	}

	idx.PathDirectory = canonicalDirectory
	idx.pathLookup = lookup
	return nil
}

func (idx *GINIndex) rebuildRepresentationLookup() error {
	lookup := make(map[string]map[string]uint16)
	infos := make(map[string][]RepresentationInfo)
	representations := idx.representations
	if representations == nil {
		// Fallback for hand-constructed GINIndex not produced by Finalize() or Decode().
		representations = collectRepresentationsFromConfig(idx.Config)
		idx.representations = representations
	}
	if len(representations) == 0 {
		idx.representationLookup = lookup
		idx.representationInfos = infos
		return nil
	}

	for _, representation := range representations {
		sourcePath := representation.SourcePath
		targetPath := representation.TargetPath
		pathID, ok := idx.pathLookup[targetPath]
		if !ok {
			return errors.Wrapf(ErrInvalidFormat, "representation target path %q for %s alias %q not found", targetPath, sourcePath, representation.Alias)
		}

		if lookup[sourcePath] == nil {
			lookup[sourcePath] = make(map[string]uint16)
		}
		if _, exists := lookup[sourcePath][representation.Alias]; exists {
			return errors.Wrapf(ErrInvalidFormat, "duplicate representation alias %q for %s", representation.Alias, sourcePath)
		}
		lookup[sourcePath][representation.Alias] = pathID
		infos[sourcePath] = append(infos[sourcePath], RepresentationInfo{
			SourcePath:  sourcePath,
			Alias:       representation.Alias,
			Transformer: representation.Transformer.Name,
		})
	}

	idx.representationLookup = lookup
	idx.representationInfos = infos
	return nil
}

func collectRepresentationsFromConfig(cfg *GINConfig) []RepresentationSpec {
	if cfg == nil || len(cfg.representationSpecs) == 0 {
		return nil
	}

	sourcePaths := make([]string, 0, len(cfg.representationSpecs))
	for sourcePath := range cfg.representationSpecs {
		sourcePaths = append(sourcePaths, sourcePath)
	}
	sort.Strings(sourcePaths)

	representations := make([]RepresentationSpec, 0)
	for _, sourcePath := range sourcePaths {
		sortedRepresentations := append([]RepresentationSpec(nil), cfg.representationSpecs[sourcePath]...)
		sort.Slice(sortedRepresentations, func(i, j int) bool {
			return sortedRepresentations[i].Alias < sortedRepresentations[j].Alias
		})
		representations = append(representations, sortedRepresentations...)
	}

	return representations
}

func collectMaterializedRepresentationsFromConfig(cfg *GINConfig, pathLookup map[string]uint16) []RepresentationSpec {
	representations := collectRepresentationsFromConfig(cfg)
	if len(representations) == 0 {
		return nil
	}

	materialized := make([]RepresentationSpec, 0, len(representations))
	for _, representation := range representations {
		if _, ok := pathLookup[representation.TargetPath]; ok {
			materialized = append(materialized, representation)
		}
	}
	return materialized
}

// TrigramUnicodeVersion returns the Unicode version of the trigram tables the
// index was built with and whether this reader supports it. An unsupported
// version is returned verbatim; trigram pruning is then disabled (#99), and
// predicates on ToLower, EmailDomain and URLHost companions return every row
// group (#102).
func (idx *GINIndex) TrigramUnicodeVersion() (version string, supported bool) {
	if idx.trigramUnicodeToken == "" {
		return trigramUnicodeVersion, true
	}
	return idx.trigramUnicodeToken, trigramUnicodeTokenSupported(idx.trigramUnicodeToken)
}

// DegradedCompanions returns the companions of this index that return every
// row group, sorted by source path, then alias. It lists every degraded
// companion of the config and representation specs, also a companion that
// holds no values in this index. The result is a fresh copy built from
// index-owned state: changing it or idx.Config changes nothing. It returns
// nil for a healthy index.
func (idx *GINIndex) DegradedCompanions() []DegradedCompanion {
	if len(idx.degradedCompanions) == 0 {
		return nil
	}
	return append([]DegradedCompanion(nil), idx.degradedCompanions...)
}

func (idx *GINIndex) Representations(path string) []RepresentationInfo {
	canonicalPath, err := canonicalizeSupportedPath(path)
	if err != nil {
		return nil
	}

	representations := idx.representationInfos[canonicalPath]
	if len(representations) == 0 {
		return nil
	}

	out := make([]RepresentationInfo, len(representations))
	copy(out, representations)
	return out
}

func (idx *GINIndex) validatePathReferences() error {
	for _, pathID := range sortedPathIDs(idx.StringIndexes) {
		if err := idx.validatePathReference("string index", pathID); err != nil {
			return err
		}
	}
	for _, pathID := range sortedPathIDs(idx.AdaptiveStringIndexes) {
		if err := idx.validatePathReference("adaptive string index", pathID); err != nil {
			return err
		}
	}
	for _, pathID := range sortedPathIDs(idx.StringLengthIndexes) {
		if err := idx.validatePathReference("string length index", pathID); err != nil {
			return err
		}
	}
	for _, pathID := range sortedPathIDs(idx.NumericIndexes) {
		if err := idx.validatePathReference("numeric index", pathID); err != nil {
			return err
		}
	}
	for _, pathID := range sortedPathIDs(idx.NullIndexes) {
		if err := idx.validatePathReference("null index", pathID); err != nil {
			return err
		}
	}
	for _, pathID := range sortedPathIDs(idx.AggregateIndexes) {
		if err := idx.validatePathReference("aggregate index", pathID); err != nil {
			return err
		}
	}
	for _, pathID := range sortedPathIDs(idx.TrigramIndexes) {
		if err := idx.validatePathReference("trigram index", pathID); err != nil {
			return err
		}
	}
	for _, pathID := range sortedPathIDs(idx.PathCardinality) {
		if err := idx.validatePathReference("path cardinality", pathID); err != nil {
			return err
		}
	}

	for i := range idx.PathDirectory {
		entry := idx.PathDirectory[i]
		_, hasStringIdx := idx.StringIndexes[entry.PathID]
		_, hasAdaptiveIdx := idx.AdaptiveStringIndexes[entry.PathID]

		switch entry.Mode {
		case PathModeClassic:
			if hasAdaptiveIdx {
				return errors.Wrapf(ErrInvalidFormat, "exact path %d must not have adaptive section", entry.PathID)
			}
		case PathModeBloomOnly:
			if hasStringIdx {
				return errors.Wrapf(ErrInvalidFormat, "bloom-only path %d must not have string index", entry.PathID)
			}
			if hasAdaptiveIdx {
				return errors.Wrapf(ErrInvalidFormat, "bloom-only path %d must not have adaptive section", entry.PathID)
			}
		case PathModeAdaptiveHybrid:
			if !hasAdaptiveIdx {
				return errors.Wrapf(ErrInvalidFormat, "adaptive path %d missing adaptive section", entry.PathID)
			}
			if hasStringIdx {
				return errors.Wrapf(ErrInvalidFormat, "adaptive path %d must not have exact string index", entry.PathID)
			}
		default:
			return errors.Wrapf(ErrInvalidFormat, "path %d has unknown mode %d", entry.PathID, entry.Mode)
		}
	}

	return nil
}

func sortedPathIDs[T any](m map[uint16]T) []uint16 {
	pathIDs := make([]uint16, 0, len(m))
	for pathID := range m {
		pathIDs = append(pathIDs, pathID)
	}
	sort.Slice(pathIDs, func(i, j int) bool {
		return pathIDs[i] < pathIDs[j]
	})
	return pathIDs
}

func (idx *GINIndex) validatePathReference(kind string, pathID uint16) error {
	if int(pathID) >= len(idx.PathDirectory) {
		return errors.Wrapf(ErrInvalidFormat, "%s path id %d out of range", kind, pathID)
	}
	return nil
}

func jsonMarshal(v any) ([]byte, error) {
	return json.Marshal(v)
}

func isPowerOfTwo(v int) bool {
	return v > 0 && (v&(v-1)) == 0
}
