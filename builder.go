package gin

import (
	"encoding/json"
	"fmt"
	"io"
	"math"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/cespare/xxhash/v2"
	"github.com/pkg/errors"

	"github.com/amikos-tech/ami-gin/logging"
	"github.com/amikos-tech/ami-gin/telemetry"
)

const maxExactFloatInt = int64(1 << 53)
const maxInt64AsFloat64 = float64(1 << 63) // upper bound for float64→int64; math.MaxInt64 rounds up to this
const validatorMissedPanicPrefix = "validator missed "
const validatorMissedMixedNumericPromotion = validatorMissedPanicPrefix + "unsupported mixed numeric promotion"

var errSkipDocument = errors.New("skip document")

type softSkipKind string

const (
	errorTypeDeserialization = "deserialization"

	softSkipKindOther   softSkipKind = "other"
	softSkipKindParser  softSkipKind = "parser"
	softSkipKindNumeric softSkipKind = "numeric"
)

type softSkipDocumentError struct {
	kind softSkipKind
	err  error
}

func (e *softSkipDocumentError) Error() string { return e.err.Error() }
func (e *softSkipDocumentError) Unwrap() error { return e.err }
func (e *softSkipDocumentError) Cause() error  { return e.err }

type stageCallbackError struct {
	err error
}

func (e *stageCallbackError) Error() string { return e.err.Error() }
func (e *stageCallbackError) Unwrap() error { return e.err }
func (e *stageCallbackError) Cause() error  { return e.err }

func isSkipDocument(err error) bool {
	return errors.Is(err, errSkipDocument)
}

func newSoftSkipNumericDocumentError(path string) error {
	return &softSkipDocumentError{
		kind: softSkipKindNumeric,
		err:  errors.Wrapf(errSkipDocument, "soft numeric failure at %s", path),
	}
}

func softSkipDocumentKind(err error) softSkipKind {
	var skipped *softSkipDocumentError
	if errors.As(err, &skipped) && skipped.kind != "" {
		return skipped.kind
	}
	// Defensive fallback: every builder-created errSkipDocument should carry
	// a typed softSkipDocumentError so metrics/logs can classify it precisely.
	// Treat bare sentinels as "other" rather than guessing from message text.
	return softSkipKindOther
}

func tagStageError(err error) error {
	if err == nil || isSkipDocument(err) || isStageCallbackError(err) {
		return err
	}
	return &stageCallbackError{err: err}
}

func isStageCallbackError(err error) bool {
	var tagged *stageCallbackError
	return errors.As(err, &tagged)
}

func unwrapStageCallbackError(err error) error {
	var tagged *stageCallbackError
	if errors.As(err, &tagged) {
		return tagged.err
	}
	return err
}

type GINBuilder struct {
	config                     GINConfig
	numRGs                     int
	numDocs                    uint64
	numSoftSkips               uint64
	numSoftRepresentationSkips uint64
	maxRGID                    int
	// docCounts[rg] is the number of documents merged into row group rg. It
	// feeds the AggregateIndex, which only exists when a value exceeds 1.
	docCounts  []uint32
	pathData   map[string]*pathBuildData
	bloom      *BloomFilter
	codec      DocIDCodec
	docIDToPos map[DocID]int
	posToDocID []DocID
	nextPos    int
	// tragicErr closes the builder after an internal invariant violation or a
	// recovered parser/merge panic.
	// Finalize then returns nil because prior partial merges may have left an undefined subset of paths.
	tragicErr error

	// parser defaults to stdlibParser{} at NewBuilder; parserName is the
	// cached Parser.Name() result. During AddDocument, parserSink.BeginDocument
	// hands the staged state back through currentDocState and increments
	// beginDocumentCalls so AddDocument can enforce the sink contract after
	// Parse returns.
	parser             Parser
	parserName         string
	currentDocState    *documentBuildState
	beginDocumentCalls int
	testHooks          builderTestHooks
}

type builderTestHooks struct {
	mergeStagedPathsPanicHook func()
}

type pathBuildData struct {
	pathID            uint16
	observedTypes     uint8
	uniqueValues      map[string]struct{}
	stringTerms       map[string]*RGSet
	numericStats      map[int]*RGNumericStat
	stringLengthStats map[int]*RGStringLengthStat
	nullRGs           *RGSet
	presentRGs        *RGSet
	// containerRGs marks row groups where a document holds an object or an
	// array at the path: present, but matched by no scalar term.
	containerRGs *RGSet
	// presentDocs[rg] is the number of documents in rg that carry the path.
	presentDocs []uint32
	hll         *HyperLogLog
	trigrams    *TrigramIndex

	hasNumericValues bool
	numericValueType NumericValueType
	intGlobalMin     int64
	intGlobalMax     int64
	floatGlobalMin   float64
	floatGlobalMax   float64
}

type stagedNumericValue struct {
	isInt    bool
	intVal   int64
	floatVal float64
	raw      string
}

type stagedPathData struct {
	observedTypes uint8
	present       bool
	isNull        bool
	stringTerms   map[string]struct{}
	numericValues []stagedNumericValue

	numericSeeded       bool
	numericSimHasValue  bool
	numericSimValueType NumericValueType
	numericSimIntMin    int64
	numericSimIntMax    int64
	numericSimFloatMin  float64
	numericSimFloatMax  float64
}

type documentBuildState struct {
	rgID                    int
	paths                   map[string]*stagedPathData
	softRepresentationSkips uint64
}

func newDocumentBuildState(rgID int) *documentBuildState {
	return &documentBuildState{
		rgID:  rgID,
		paths: make(map[string]*stagedPathData),
	}
}

// +hard-ingest
//
// getOrCreateStagedPath returns the staged state for canonicalPath, creating it only within the staged-path budget.
func (b *GINBuilder) getOrCreateStagedPath(state *documentBuildState, canonicalPath string) (*stagedPathData, error) {
	if pathState, ok := state.paths[canonicalPath]; ok {
		return pathState, nil
	}
	if b.config.MaxStagedPaths > 0 && len(state.paths) >= b.config.MaxStagedPaths {
		return nil, newIngestErrorString(
			IngestLayerResource,
			canonicalPath,
			"",
			errors.Errorf(
				"staged path budget exceeded: limit %d total paths; document requires at least %d (count includes the root, containers, and derived companion paths)",
				b.config.MaxStagedPaths,
				len(state.paths)+1,
			),
		)
	}
	pathState := &stagedPathData{stringTerms: make(map[string]struct{})}
	state.paths[canonicalPath] = pathState
	return pathState, nil
}

type BuilderOption func(*GINBuilder) error

func WithCodec(codec DocIDCodec) BuilderOption {
	return func(b *GINBuilder) error {
		if codec == nil {
			return errors.New("codec cannot be nil")
		}
		b.codec = codec
		return nil
	}
}

// NewBuilder creates a builder. A RegexExtractInt companion in a decoded config
// that lacks the number_parser marker (#113), or holds a value this reader
// does not know, is registered again with the marker, so the builder writes
// numbers with the parser it uses; see upgradeLegacyNumberParsers. A
// placeholder companion (its regex did not compile, or the compile timed out,
// at Decode) is not upgraded, and NewBuilder still rejects it. The decoded
// config is not changed.
func NewBuilder(config GINConfig, numRGs int, opts ...BuilderOption) (*GINBuilder, error) {
	return newBuilder(config, numRGs, true, opts...)
}

// newBuilder is NewBuilder. upgradeNumberParser is false only in tests that
// build legacy fixtures: the builder then keeps unmarked RegexExtractInt specs
// unmarked, as an index written before #113 holds them.
func newBuilder(config GINConfig, numRGs int, upgradeNumberParser bool, opts ...BuilderOption) (*GINBuilder, error) {
	if numRGs <= 0 {
		return nil, errors.New("numRGs must be greater than 0")
	}
	if err := config.validate(); err != nil {
		return nil, err
	}
	// The upgrade runs before the size checks, so they see the marker bytes.
	// A placeholder companion is left as it is, so checkExecutableTransformers
	// still rejects it.
	if upgradeNumberParser {
		if err := config.upgradeLegacyNumberParsers(); err != nil {
			return nil, err
		}
	}
	if err := config.checkSerializedSizeLimits(); err != nil {
		return nil, err
	}
	if err := config.checkExecutableTransformers(); err != nil {
		return nil, err
	}
	config.ParserFailureMode = normalizeIngestFailureMode(config.ParserFailureMode)
	config.NumericFailureMode = normalizeIngestFailureMode(config.NumericFailureMode)
	// Clamp to the only gram size the builder makes, so that no term that
	// makes grams is skipped (#111); see GINConfig.TrigramMinLength.
	config.TrigramMinLength = min(config.TrigramMinLength, defaultTrigramN)
	bloom, err := NewBloomFilter(config.BloomFilterSize, config.BloomFilterHashes)
	if err != nil {
		return nil, errors.Wrap(err, "create bloom filter")
	}
	b := &GINBuilder{
		config:     config,
		numRGs:     numRGs,
		docCounts:  make([]uint32, numRGs),
		pathData:   make(map[string]*pathBuildData),
		bloom:      bloom,
		codec:      NewIdentityCodec(),
		docIDToPos: make(map[DocID]int),
		posToDocID: make([]DocID, 0),
	}
	for _, opt := range opts {
		if err := opt(b); err != nil {
			return nil, err
		}
	}
	if b.parser == nil {
		b.parser = stdlibParser{}
	}
	name := b.parser.Name()
	if name == "" {
		return nil, errors.New("parser name cannot be empty")
	}
	b.parserName = name
	return b, nil
}

func adaptiveBucketIndex(term string, bucketCount int) int {
	if bucketCount <= 0 {
		panic("adaptive bucket count must be greater than 0")
	}
	return int(xxhash.Sum64String(term) & uint64(bucketCount-1))
}

func buildStringIndex(stringTerms map[string]*RGSet) *StringIndex {
	si := &StringIndex{
		Terms:     make([]string, 0, len(stringTerms)),
		RGBitmaps: make([]*RGSet, 0, len(stringTerms)),
	}
	terms := make([]string, 0, len(stringTerms))
	for term := range stringTerms {
		terms = append(terms, term)
	}
	sort.Strings(terms)
	for _, term := range terms {
		si.Terms = append(si.Terms, term)
		si.RGBitmaps = append(si.RGBitmaps, stringTerms[term])
	}
	return si
}

type adaptivePromotionCandidate struct {
	term     string
	coverage int
}

func (b *GINBuilder) selectAdaptivePromotedTerms(pd *pathBuildData) map[string]struct{} {
	if b.config.AdaptivePromotedTermCap == 0 || len(pd.stringTerms) == 0 {
		return map[string]struct{}{}
	}

	candidates := make([]adaptivePromotionCandidate, 0, len(pd.stringTerms))
	for term, rgSet := range pd.stringTerms {
		coverage := rgSet.Count()
		if coverage < b.config.AdaptiveMinRGCoverage {
			continue
		}
		if float64(coverage)/float64(b.numRGs) > b.config.AdaptiveCoverageCeiling {
			continue
		}
		candidates = append(candidates, adaptivePromotionCandidate{
			term:     term,
			coverage: coverage,
		})
	}

	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].coverage == candidates[j].coverage {
			return candidates[i].term < candidates[j].term
		}
		return candidates[i].coverage > candidates[j].coverage
	})

	if len(candidates) > b.config.AdaptivePromotedTermCap {
		candidates = candidates[:b.config.AdaptivePromotedTermCap]
	}

	promoted := make(map[string]struct{}, len(candidates))
	for _, candidate := range candidates {
		promoted[candidate.term] = struct{}{}
	}
	return promoted
}

func (b *GINBuilder) buildAdaptiveStringIndex(pd *pathBuildData) *AdaptiveStringIndex {
	promoted := b.selectAdaptivePromotedTerms(pd)
	terms := make([]string, 0, len(promoted))
	rgBitmaps := make([]*RGSet, 0, len(promoted))
	bucketBitmaps := make([]*RGSet, b.config.AdaptiveBucketCount)

	for bucketID := range bucketBitmaps {
		bucketBitmaps[bucketID] = MustNewRGSet(b.numRGs)
	}

	for term := range promoted {
		terms = append(terms, term)
	}
	sort.Strings(terms)
	for _, term := range terms {
		rgBitmaps = append(rgBitmaps, pd.stringTerms[term].Clone())
	}

	for term, rgSet := range pd.stringTerms {
		if _, ok := promoted[term]; ok {
			continue
		}
		bucketID := adaptiveBucketIndex(term, len(bucketBitmaps))
		bucketBitmaps[bucketID].UnionWith(rgSet)
	}

	adaptive, err := NewAdaptiveStringIndex(terms, rgBitmaps, bucketBitmaps)
	if err != nil {
		panic(err)
	}
	return adaptive
}

func (b *GINBuilder) shouldEnableTrigrams(path string) bool {
	if !b.config.EnableTrigrams {
		return false
	}
	if len(b.config.ftsPaths) == 0 {
		return true
	}
	for _, pattern := range b.config.ftsPaths {
		if matchFTSPath(pattern, path) {
			return true
		}
	}
	return false
}

func matchFTSPath(pattern, path string) bool {
	if strings.HasSuffix(pattern, ".*") {
		prefix := strings.TrimSuffix(pattern, ".*")
		return path == prefix || strings.HasPrefix(path, prefix+".")
	}
	return pattern == path
}

func (b *GINBuilder) getOrCreatePath(path string) *pathBuildData {
	if pd, ok := b.pathData[path]; ok {
		return pd
	}
	pd := &pathBuildData{
		pathID:            uint16(len(b.pathData)),
		uniqueValues:      make(map[string]struct{}),
		stringTerms:       make(map[string]*RGSet),
		numericStats:      make(map[int]*RGNumericStat),
		stringLengthStats: make(map[int]*RGStringLengthStat),
		nullRGs:           MustNewRGSet(b.numRGs),
		presentRGs:        MustNewRGSet(b.numRGs),
		containerRGs:      MustNewRGSet(b.numRGs),
		presentDocs:       make([]uint32, b.numRGs),
		hll:               MustNewHyperLogLog(b.config.HLLPrecision),
	}
	if b.shouldEnableTrigrams(path) {
		pd.trigrams = MustNewTrigramIndex(b.numRGs)
	}
	b.pathData[path] = pd
	return pd
}

func (b *GINBuilder) AddDocument(docID DocID, jsonDoc []byte) error {
	if b.tragicErr != nil {
		return errors.Wrap(b.tragicErr, "builder closed by prior tragic failure; discard and rebuild")
	}
	pos, exists := b.docIDToPos[docID]
	if !exists {
		pos = b.nextPos
		if pos >= b.numRGs {
			return errors.Errorf("position %d exceeds numRGs %d", pos, b.numRGs)
		}
	}

	// Parse errors become parser-layer IngestErrors unless soft-mode or a
	// stage-callback error takes the document down a different path. Reset the
	// handoff fields before dispatch so AddDocument can verify Parse called
	// BeginDocument exactly once with the expected row-group id.
	b.currentDocState = nil
	b.beginDocumentCalls = 0
	parsing := true
	defer func() {
		b.currentDocState = nil
		b.beginDocumentCalls = 0
		if recovered := recover(); recovered != nil {
			if parsing {
				b.tragicErr = errors.Wrap(panicValueAsError(recovered), "builder tragic: parser panic")
			}
			panic(recovered)
		}
	}()

	parseErr := b.parser.Parse(jsonDoc, pos, b)
	parsing = false
	if err := parseErr; err != nil {
		if isParserLifecycleError(err) {
			b.tragicErr = errors.Wrap(err, "builder tragic: parser lifecycle failure")
			return b.tragicErr
		}
		if isSkipDocument(err) {
			// Invariant: bare errSkipDocument sentinels (softSkipKindOther)
			// originate only from the parser path here. Numeric and other
			// skip sites must construct a typed softSkipDocumentError with
			// an explicit kind; if a new non-parser site returns a bare
			// sentinel, it will be misclassified as a parser skip.
			kind := softSkipDocumentKind(err)
			if kind == softSkipKindOther {
				kind = softSkipKindParser
			}
			b.recordSoftDocumentSkip(kind)
			return nil
		}
		if isStageCallbackError(err) {
			return unwrapStageCallbackError(err)
		}
		if b.config.ParserFailureMode == IngestFailureSoft {
			b.recordSoftDocumentSkip(softSkipKindParser)
			return nil
		}
		return newIngestErrorString(IngestLayerParser, "", string(jsonDoc), err)
	}

	if b.beginDocumentCalls == 0 {
		return errors.Errorf("parser %q did not call BeginDocument", b.parserName)
	}
	if b.beginDocumentCalls != 1 {
		return errors.Errorf(
			"parser %q called BeginDocument %d times; want exactly 1",
			b.parserName,
			b.beginDocumentCalls,
		)
	}
	if b.currentDocState.rgID != pos {
		return errors.Errorf(
			"parser %q BeginDocument rgID mismatch: got %d, want %d",
			b.parserName,
			b.currentDocState.rgID,
			pos,
		)
	}
	return b.mergeDocumentState(docID, pos, exists, b.currentDocState)
}

func normalizeWalkPath(path string) string {
	if !strings.Contains(path, "['") && !strings.Contains(path, `["`) {
		return path
	}
	return NormalizePath(path)
}

func (b *GINBuilder) walkJSON(path string, value any, rgID int) error {
	if b.tragicErr != nil {
		return errors.Wrap(b.tragicErr, "builder closed by prior tragic failure; discard and rebuild")
	}

	state := newDocumentBuildState(rgID)
	if err := b.stageMaterializedValue(path, value, state, true); err != nil {
		return err
	}
	return b.commitStagedPaths(state)
}

func ensureDecoderEOF(decoder *json.Decoder) error {
	if _, err := decoder.Token(); err == io.EOF {
		return nil
	} else if err != nil {
		return err
	}
	return errors.New("unexpected trailing JSON content")
}

func decodeAny(decoder *json.Decoder) (any, error) {
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, err
	}
	return value, nil
}

func sortedObjectKeys(values map[string]any) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func prepareTransformerValue(value any) any {
	switch v := value.(type) {
	case json.Number:
		if floatVal, err := strconv.ParseFloat(v.String(), 64); err == nil {
			return floatVal
		}
		return v.String()
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = prepareTransformerValue(item)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(v))
		for key, item := range v {
			out[key] = prepareTransformerValue(item)
		}
		return out
	default:
		return value
	}
}

func (b *GINBuilder) stageScalarToken(canonicalPath string, token any, state *documentBuildState) error {
	pathState, err := b.getOrCreateStagedPath(state, canonicalPath)
	if err != nil {
		return err
	}
	pathState.present = true

	switch v := token.(type) {
	case nil:
		pathState.observedTypes |= TypeNull
		pathState.isNull = true
		return nil
	case bool:
		pathState.observedTypes |= TypeBool
		pathState.stringTerms[strconv.FormatBool(v)] = struct{}{}
		return nil
	case string:
		pathState.observedTypes |= TypeString
		pathState.stringTerms[v] = struct{}{}
		return nil
	case json.Number:
		return b.stageJSONNumberLiteral(canonicalPath, v.String(), state)
	default:
		return newIngestError(
			IngestLayerSchema,
			canonicalPath,
			token,
			errors.Errorf("unsupported JSON token type %T", token),
		)
	}
}

func (b *GINBuilder) stageMaterializedValue(path string, value any, state *documentBuildState, allowTransform bool) error {
	canonicalPath := normalizeWalkPath(path)
	pathState, err := b.getOrCreateStagedPath(state, canonicalPath)
	if err != nil {
		return err
	}
	pathState.present = true
	if allowTransform {
		if err := b.stageCompanionRepresentations(canonicalPath, value, state); err != nil {
			return err
		}
	}

	switch v := value.(type) {
	case nil:
		pathState.observedTypes |= TypeNull
		pathState.isNull = true
		return nil
	case bool:
		pathState.observedTypes |= TypeBool
		pathState.stringTerms[strconv.FormatBool(v)] = struct{}{}
		return nil
	case string:
		pathState.observedTypes |= TypeString
		pathState.stringTerms[v] = struct{}{}
		return nil
	case json.Number:
		return b.stageJSONNumberLiteral(canonicalPath, v.String(), state)
	case float64:
		return b.stageNativeNumeric(canonicalPath, v, state)
	case float32:
		return b.stageNativeNumeric(canonicalPath, float64(v), state)
	case int:
		return b.stageNativeNumeric(canonicalPath, int64(v), state)
	case int8:
		return b.stageNativeNumeric(canonicalPath, int64(v), state)
	case int16:
		return b.stageNativeNumeric(canonicalPath, int64(v), state)
	case int32:
		return b.stageNativeNumeric(canonicalPath, int64(v), state)
	case int64:
		return b.stageNativeNumeric(canonicalPath, v, state)
	case uint:
		return b.stageNativeNumeric(canonicalPath, v, state)
	case uint8:
		return b.stageNativeNumeric(canonicalPath, int64(v), state)
	case uint16:
		return b.stageNativeNumeric(canonicalPath, int64(v), state)
	case uint32:
		return b.stageNativeNumeric(canonicalPath, int64(v), state)
	case uint64:
		return b.stageNativeNumeric(canonicalPath, v, state)
	case []any:
		for _, item := range v {
			if err := b.stageMaterializedValue(path+"[*]", item, state, true); err != nil {
				return err
			}
		}
		return nil
	case map[string]any:
		for _, key := range sortedObjectKeys(v) {
			if err := b.stageMaterializedValue(path+"."+key, v[key], state, true); err != nil {
				return err
			}
		}
		return nil
	default:
		return newIngestError(
			IngestLayerSchema,
			canonicalPath,
			value,
			errors.Errorf("unsupported transformed value type %T", value),
		)
	}
}

func (b *GINBuilder) stageCompanionRepresentations(canonicalPath string, value any, state *documentBuildState) error {
	registrations := b.config.representations(canonicalPath)
	if len(registrations) == 0 {
		return nil
	}

	prepared := prepareTransformerValue(value)
	for _, registration := range registrations {
		transformed, ok := registration.FieldTransformer(prepared)
		if !ok {
			if normalizeTransformerFailureMode(registration.Transformer.FailureMode) == IngestFailureSoft {
				state.softRepresentationSkips++
				continue
			}
			return newIngestError(
				IngestLayerTransformer,
				canonicalPath,
				value,
				errors.Errorf("companion transformer %q failed to produce a value", registration.Alias),
			)
		}
		if err := b.stageMaterializedValue(registration.TargetPath, transformed, state, false); err != nil {
			remapCompanionIngestErrorPath(err, canonicalPath, registration.TargetPath)
			return err
		}
	}

	return nil
}

// remapCompanionIngestErrorPath rewrites a leaked companion target path back
// to the source path (found via errors.As) on hard schema, numeric, or resource ingest
// errors. It is a no-op when err is not an *IngestError, the path is empty,
// or the path does not match the companion target/internal-prefix shape.
func remapCompanionIngestErrorPath(err error, sourcePath, targetPath string) {
	var ingestErr *IngestError
	if !errors.As(err, &ingestErr) || ingestErr == nil {
		return
	}
	path := ingestErr.Path()
	if path == "" {
		return
	}
	if path == targetPath ||
		strings.HasPrefix(path, targetPath+".") ||
		strings.HasPrefix(path, targetPath+"[") ||
		strings.HasPrefix(path, internalRepresentationPathPrefix) {
		ingestErr.path = sourcePath
	}
}

func (b *GINBuilder) stageJSONNumberLiteral(path, raw string, state *documentBuildState) error {
	isInt, intVal, floatVal, err := parseJSONNumberLiteral(raw)
	if err != nil {
		if b.config.NumericFailureMode == IngestFailureSoft {
			return newSoftSkipNumericDocumentError(path)
		}
		return newIngestErrorString(IngestLayerNumeric, path, raw, errors.Wrap(err, "parse numeric"))
	}
	return b.stageNumericObservation(path, stagedNumericValue{
		isInt:    isInt,
		intVal:   intVal,
		floatVal: floatVal,
		raw:      raw,
	}, state)
}

func parseJSONNumberLiteral(raw string) (bool, int64, float64, error) {
	if strings.ContainsAny(raw, ".eE") {
		floatVal, err := strconv.ParseFloat(raw, 64)
		if err != nil {
			return false, 0, 0, err
		}
		if math.IsNaN(floatVal) || math.IsInf(floatVal, 0) {
			return false, 0, 0, errors.New("non-finite numeric value")
		}
		return false, 0, floatVal, nil
	}

	intVal, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return false, 0, 0, errors.Wrap(err, "unsupported integer literal")
	}
	return true, intVal, 0, nil
}

func (b *GINBuilder) stageNativeNumeric(path string, value any, state *documentBuildState) error {
	obs, err := stagedNumericFromValue(value)
	if err != nil {
		if b.config.NumericFailureMode == IngestFailureSoft {
			return newSoftSkipNumericDocumentError(path)
		}
		return newIngestError(IngestLayerNumeric, path, value, errors.Wrap(err, "parse numeric"))
	}
	return b.stageNumericObservation(path, obs, state)
}

func stagedNumericFromValue(value any) (stagedNumericValue, error) {
	switch v := value.(type) {
	case int64:
		return stagedNumericValue{isInt: true, intVal: v}, nil
	case uint:
		if v > math.MaxInt64 {
			return stagedNumericValue{}, errors.New("unsupported integer")
		}
		return stagedNumericValue{isInt: true, intVal: int64(v)}, nil
	case uint64:
		if v > math.MaxInt64 {
			return stagedNumericValue{}, errors.New("unsupported integer")
		}
		return stagedNumericValue{isInt: true, intVal: int64(v)}, nil
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return stagedNumericValue{}, errors.New("non-finite numeric value")
		}
		if v == math.Trunc(v) && v >= math.MinInt64 && v < maxInt64AsFloat64 {
			return stagedNumericValue{isInt: true, intVal: int64(v)}, nil
		}
		return stagedNumericValue{floatVal: v}, nil
	default:
		return stagedNumericValue{}, errors.Errorf("unsupported numeric type %T", value)
	}
}

func formatStagedNumericValue(value stagedNumericValue) string {
	if value.raw != "" {
		return value.raw
	}
	if value.isInt {
		return strconv.FormatInt(value.intVal, 10)
	}
	return strconv.FormatFloat(value.floatVal, 'g', -1, 64)
}

func (b *GINBuilder) stageNumericObservation(path string, observation stagedNumericValue, state *documentBuildState) error {
	pathState, err := b.getOrCreateStagedPath(state, path)
	if err != nil {
		return err
	}
	pathState.present = true
	b.seedNumericSimulation(path, pathState)

	if !pathState.numericSimHasValue {
		pathState.numericSimHasValue = true
		if observation.isInt {
			pathState.numericSimValueType = NumericValueTypeIntOnly
			pathState.numericSimIntMin = observation.intVal
			pathState.numericSimIntMax = observation.intVal
			pathState.observedTypes |= TypeInt
		} else {
			pathState.numericSimValueType = NumericValueTypeFloatMixed
			pathState.numericSimFloatMin = observation.floatVal
			pathState.numericSimFloatMax = observation.floatVal
			pathState.observedTypes |= TypeFloat
		}
		pathState.numericValues = append(pathState.numericValues, observation)
		return nil
	}

	if pathState.numericSimValueType == NumericValueTypeIntOnly {
		if observation.isInt {
			if observation.intVal < pathState.numericSimIntMin {
				pathState.numericSimIntMin = observation.intVal
			}
			if observation.intVal > pathState.numericSimIntMax {
				pathState.numericSimIntMax = observation.intVal
			}
			pathState.observedTypes |= TypeInt
			pathState.numericValues = append(pathState.numericValues, observation)
			return nil
		}

		if !canRepresentIntAsExactFloat(pathState.numericSimIntMin) || !canRepresentIntAsExactFloat(pathState.numericSimIntMax) {
			if b.config.NumericFailureMode == IngestFailureSoft {
				return newSoftSkipNumericDocumentError(path)
			}
			return newIngestErrorString(
				IngestLayerNumeric,
				path,
				formatStagedNumericValue(observation),
				errors.New("unsupported mixed numeric promotion"),
			)
		}

		pathState.numericSimValueType = NumericValueTypeFloatMixed
		pathState.numericSimFloatMin = math.Min(float64(pathState.numericSimIntMin), observation.floatVal)
		pathState.numericSimFloatMax = math.Max(float64(pathState.numericSimIntMax), observation.floatVal)
		pathState.observedTypes |= TypeFloat
		pathState.numericValues = append(pathState.numericValues, observation)
		return nil
	}

	if observation.isInt {
		if !canRepresentIntAsExactFloat(observation.intVal) {
			if b.config.NumericFailureMode == IngestFailureSoft {
				return newSoftSkipNumericDocumentError(path)
			}
			return newIngestErrorString(
				IngestLayerNumeric,
				path,
				formatStagedNumericValue(observation),
				errors.New("unsupported mixed numeric promotion"),
			)
		}
		floatVal := float64(observation.intVal)
		if floatVal < pathState.numericSimFloatMin {
			pathState.numericSimFloatMin = floatVal
		}
		if floatVal > pathState.numericSimFloatMax {
			pathState.numericSimFloatMax = floatVal
		}
		pathState.observedTypes |= TypeInt
		pathState.numericValues = append(pathState.numericValues, observation)
		return nil
	}

	if observation.floatVal < pathState.numericSimFloatMin {
		pathState.numericSimFloatMin = observation.floatVal
	}
	if observation.floatVal > pathState.numericSimFloatMax {
		pathState.numericSimFloatMax = observation.floatVal
	}
	pathState.observedTypes |= TypeFloat
	pathState.numericValues = append(pathState.numericValues, observation)
	return nil
}

func (b *GINBuilder) seedNumericSimulation(path string, pathState *stagedPathData) {
	if pathState.numericSeeded {
		return
	}
	pathState.numericSeeded = true

	pd, ok := b.pathData[path]
	if !ok || !pd.hasNumericValues {
		return
	}

	pathState.numericSimHasValue = true
	pathState.numericSimValueType = pd.numericValueType
	if pd.numericValueType == NumericValueTypeIntOnly {
		pathState.numericSimIntMin = pd.intGlobalMin
		pathState.numericSimIntMax = pd.intGlobalMax
		return
	}
	pathState.numericSimFloatMin = pd.floatGlobalMin
	pathState.numericSimFloatMax = pd.floatGlobalMax
}

func canRepresentIntAsExactFloat(value int64) bool {
	return value >= -maxExactFloatInt && value <= maxExactFloatInt
}

func (b *GINBuilder) mergeDocumentState(docID DocID, pos int, exists bool, state *documentBuildState) error {
	if err := b.commitStagedPaths(state); err != nil {
		if isSkipDocument(err) {
			b.recordSoftDocumentSkip(softSkipDocumentKind(err))
			return nil
		}
		return err
	}

	if !exists {
		b.docIDToPos[docID] = pos
		b.posToDocID = append(b.posToDocID, docID)
		b.nextPos++
	}

	if pos > b.maxRGID {
		b.maxRGID = pos
	}
	b.numDocs++
	b.docCounts[pos]++
	return nil
}

func (b *GINBuilder) commitStagedPaths(state *documentBuildState) error {
	if err := b.validateStagedPaths(state); err != nil {
		return err
	}
	if err := runMergeWithRecover(b.config.Logger, func() { b.mergeStagedPaths(state) }); err != nil {
		b.tragicErr = err
		return err
	}
	// Soft-skip logging happens only here, after a successful merge, so a
	// document that is later rejected or never committed never logs a skip.
	for i := uint64(0); i < state.softRepresentationSkips; i++ {
		logging.Info(
			b.config.Logger,
			"builder skipped companion representation after soft transformer failure",
			logging.AttrOperation("builder.transform"),
			logging.AttrStatus("skipped"),
			logging.AttrErrorType(telemetry.ErrorTypeOther),
		)
	}
	b.numSoftRepresentationSkips += state.softRepresentationSkips
	return nil
}

func runMergeWithRecover(logger logging.Logger, fn func()) (err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			attrs := []logging.Attr{
				logging.AttrErrorType(telemetry.ErrorTypeOther),
				logging.Attr{Key: "panic_type", Value: fmt.Sprintf("%T", recovered)},
			}
			if message, ok := safeMergePanicMessage(recovered); ok {
				attrs = append(attrs, logging.Attr{Key: "panic_message", Value: message})
			}
			logging.Error(logger, "builder tragic: recovered panic in merge", attrs...)
			if e, ok := recovered.(error); ok {
				err = errors.Wrap(e, "builder tragic: recovered panic in merge")
				return
			}
			err = errors.Errorf("builder tragic: recovered panic in merge: %v", recovered)
		}
	}()
	fn()
	return nil
}

func safeMergePanicMessage(recovered any) (string, bool) {
	e, ok := recovered.(error)
	if !ok {
		return "", false
	}
	message := e.Error()
	if strings.HasPrefix(message, validatorMissedPanicPrefix) {
		return message, true
	}
	if _, ok := recovered.(runtime.Error); ok {
		return message, true
	}
	return "", false
}

// NumSoftSkippedDocuments reports how many documents were dropped because a
// builder-level soft ingest mode chose skip-over-error semantics.
func (b *GINBuilder) NumSoftSkippedDocuments() uint64 {
	return b.numSoftSkips
}

// SoftSkippedDocuments reports how many documents were dropped because a
// builder-level soft ingest mode chose skip-over-error semantics.
//
// Deprecated: use NumSoftSkippedDocuments.
func (b *GINBuilder) SoftSkippedDocuments() uint64 {
	return b.NumSoftSkippedDocuments()
}

// NumSoftSkippedRepresentations reports how many companion representations
// were omitted because a per-transformer soft failure kept the source document
// and skipped only the failed derived value.
func (b *GINBuilder) NumSoftSkippedRepresentations() uint64 {
	return b.numSoftRepresentationSkips
}

// Err returns the tragic builder error that closes the builder, if any.
// User-input document failures are reported from AddDocument and do not appear here.
func (b *GINBuilder) Err() error {
	return b.tragicErr
}

func (b *GINBuilder) recordSoftDocumentSkip(kind softSkipKind) {
	b.numSoftSkips++
	message := "builder skipped document after soft ingest failure"
	errorType := telemetry.ErrorTypeOther
	switch kind {
	case softSkipKindParser:
		message = "builder skipped document after soft parser failure"
		errorType = errorTypeDeserialization
	case softSkipKindNumeric:
		message = "builder skipped document after soft numeric failure"
	}
	logging.Info(
		b.config.Logger,
		message,
		logging.AttrOperation("builder.add_document"),
		logging.AttrStatus("skipped"),
		logging.AttrErrorType(errorType),
	)
}

// +hard-ingest
// validateStagedPaths replays buffered numeric observations through a fresh
// preview state so cross-document promotions or unrepresentable transitions
// surface before merge.
func (b *GINBuilder) validateStagedPaths(state *documentBuildState) error {
	preview := newDocumentBuildState(state.rgID)
	paths := make([]string, 0, len(state.paths))
	for path := range state.paths {
		paths = append(paths, path)
	}
	sort.Strings(paths)

	for _, path := range paths {
		staged := state.paths[path]
		for _, observation := range staged.numericValues {
			if err := b.stageNumericObservation(path, observation, preview); err != nil {
				return err
			}
		}
	}
	return nil
}

// MUST_BE_CHECKED_BY_VALIDATOR
func (b *GINBuilder) mergeStagedPaths(state *documentBuildState) {
	paths := make([]string, 0, len(state.paths))
	for path := range state.paths {
		paths = append(paths, path)
	}
	sort.Strings(paths)

	for _, path := range paths {
		staged := state.paths[path]
		if b.testHooks.mergeStagedPathsPanicHook != nil {
			b.testHooks.mergeStagedPathsPanicHook()
		}
		pd := b.getOrCreatePath(path)
		pd.observedTypes |= staged.observedTypes
		if staged.present {
			pd.presentRGs.Set(state.rgID)
			pd.presentDocs[state.rgID]++
		}
		if staged.isNull {
			pd.nullRGs.Set(state.rgID)
		}
		if staged.present && !staged.isNull && len(staged.stringTerms) == 0 && len(staged.numericValues) == 0 {
			pd.containerRGs.Set(state.rgID)
		}

		if len(staged.stringTerms) > 0 {
			terms := make([]string, 0, len(staged.stringTerms))
			for term := range staged.stringTerms {
				terms = append(terms, term)
			}
			sort.Strings(terms)
			for _, term := range terms {
				b.addStringTerm(pd, term, state.rgID, path)
			}
		}

		for _, observation := range staged.numericValues {
			b.mergeNumericObservation(pd, observation, state.rgID, path)
		}
	}
}

func (b *GINBuilder) addStringTerm(pd *pathBuildData, term string, rgID int, path string) {
	pd.uniqueValues[term] = struct{}{}
	pd.hll.AddString(term)

	if _, ok := pd.stringTerms[term]; !ok {
		pd.stringTerms[term] = MustNewRGSet(b.numRGs)
	}
	pd.stringTerms[term].Set(rgID)

	b.bloom.AddString(path + "=" + term)

	b.addStringLengthStat(pd, len(term), rgID)

	if pd.trigrams != nil && utf8.RuneCountInString(term) >= b.config.TrigramMinLength {
		pd.trigrams.Add(term, rgID)
	}
}

// MUST_BE_CHECKED_BY_VALIDATOR
func (b *GINBuilder) mergeNumericObservation(pd *pathBuildData, observation stagedNumericValue, rgID int, path string) {
	if !pd.hasNumericValues {
		pd.hasNumericValues = true
		if observation.isInt {
			pd.numericValueType = NumericValueTypeIntOnly
			pd.intGlobalMin = observation.intVal
			pd.intGlobalMax = observation.intVal
			b.addIntNumericValue(pd, observation.intVal, rgID)
			b.bloom.AddString(path + "=" + strconv.FormatInt(observation.intVal, 10))
			return
		}
		pd.numericValueType = NumericValueTypeFloatMixed
		pd.floatGlobalMin = observation.floatVal
		pd.floatGlobalMax = observation.floatVal
		b.addFloatNumericValue(pd, observation.floatVal, rgID)
		b.bloom.AddString(path + "=" + strconv.FormatFloat(observation.floatVal, 'f', -1, 64))
		return
	}

	if pd.numericValueType == NumericValueTypeIntOnly && !observation.isInt {
		b.promoteNumericPathToFloat(pd)
	}

	if pd.numericValueType == NumericValueTypeIntOnly {
		if observation.intVal < pd.intGlobalMin {
			pd.intGlobalMin = observation.intVal
		}
		if observation.intVal > pd.intGlobalMax {
			pd.intGlobalMax = observation.intVal
		}
		b.addIntNumericValue(pd, observation.intVal, rgID)
		b.bloom.AddString(path + "=" + strconv.FormatInt(observation.intVal, 10))
		return
	}

	floatVal := observation.floatVal
	if observation.isInt {
		if !canRepresentIntAsExactFloat(observation.intVal) {
			panic(errors.Errorf("%s at %s", validatorMissedMixedNumericPromotion, path))
		}
		floatVal = float64(observation.intVal)
	}

	if floatVal < pd.floatGlobalMin {
		pd.floatGlobalMin = floatVal
	}
	if floatVal > pd.floatGlobalMax {
		pd.floatGlobalMax = floatVal
	}
	b.addFloatNumericValue(pd, floatVal, rgID)
	b.bloom.AddString(path + "=" + strconv.FormatFloat(floatVal, 'f', -1, 64))
}

// MUST_BE_CHECKED_BY_VALIDATOR
func (b *GINBuilder) promoteNumericPathToFloat(pd *pathBuildData) {
	if pd.numericValueType == NumericValueTypeFloatMixed {
		return
	}
	if !canRepresentIntAsExactFloat(pd.intGlobalMin) || !canRepresentIntAsExactFloat(pd.intGlobalMax) {
		panic(errors.New(validatorMissedMixedNumericPromotion))
	}
	for _, stat := range pd.numericStats {
		if !stat.HasValue {
			continue
		}
		if !canRepresentIntAsExactFloat(stat.IntMin) || !canRepresentIntAsExactFloat(stat.IntMax) {
			panic(errors.New(validatorMissedMixedNumericPromotion))
		}
	}
	pd.numericValueType = NumericValueTypeFloatMixed
	pd.floatGlobalMin = float64(pd.intGlobalMin)
	pd.floatGlobalMax = float64(pd.intGlobalMax)
	for _, stat := range pd.numericStats {
		if !stat.HasValue {
			continue
		}
		stat.Min = float64(stat.IntMin)
		stat.Max = float64(stat.IntMax)
	}
}

func (b *GINBuilder) addIntNumericValue(pd *pathBuildData, val int64, rgID int) {
	stat, ok := pd.numericStats[rgID]
	if !ok {
		pd.numericStats[rgID] = &RGNumericStat{
			IntMin: val,
			IntMax: val,
			// Int-only query logic uses IntMin/IntMax; Min/Max are kept for exported stats.
			Min:      float64(val),
			Max:      float64(val),
			HasValue: true,
		}
		return
	}
	if val < stat.IntMin {
		stat.IntMin = val
		stat.Min = float64(val)
	}
	if val > stat.IntMax {
		stat.IntMax = val
		stat.Max = float64(val)
	}
}

func (b *GINBuilder) addFloatNumericValue(pd *pathBuildData, val float64, rgID int) {
	stat, ok := pd.numericStats[rgID]
	if !ok {
		pd.numericStats[rgID] = &RGNumericStat{
			Min:      val,
			Max:      val,
			HasValue: true,
		}
		return
	}
	if val < stat.Min {
		stat.Min = val
	}
	if val > stat.Max {
		stat.Max = val
	}
}

func (b *GINBuilder) addStringLengthStat(pd *pathBuildData, length int, rgID int) {
	stat, ok := pd.stringLengthStats[rgID]
	if !ok {
		pd.stringLengthStats[rgID] = &RGStringLengthStat{
			Min:      uint32(length),
			Max:      uint32(length),
			HasValue: true,
		}
		return
	}
	if uint32(length) < stat.Min {
		stat.Min = uint32(length)
	}
	if uint32(length) > stat.Max {
		stat.Max = uint32(length)
	}
}

// Finalize returns an immutable index for all successfully committed documents.
// If the builder previously encountered a tragic internal failure, Finalize
// returns nil and logs the refusal; callers that continue after AddDocument
// errors must nil-check the result before using it.
func (b *GINBuilder) Finalize() *GINIndex {
	if b.tragicErr != nil {
		logging.Error(
			b.config.Logger,
			"builder finalize refused after tragic failure",
			logging.AttrOperation("builder.finalize"),
			logging.AttrStatus("error"),
			logging.AttrErrorType("integrity"),
		)
		return nil
	}

	idx := NewGINIndex()
	idx.GlobalBloom = b.bloom
	idx.Header.NumRowGroups = uint32(b.numRGs)
	idx.Header.NumDocs = b.numDocs
	idx.Header.CardinalityThresh = b.config.CardinalityThreshold
	idx.DocIDMapping = b.posToDocID
	idx.Config = &b.config
	aggregatedRGs := b.aggregatedRowGroups()

	paths := make([]string, 0, len(b.pathData))
	for p := range b.pathData {
		paths = append(paths, p)
	}
	sort.Strings(paths)

	for i, path := range paths {
		pd := b.pathData[path]
		pd.pathID = uint16(i)

		cardinality := uint32(pd.hll.Estimate())
		mode := PathModeClassic
		flags := uint8(0)
		adaptivePromotedTerms := uint16(0)
		adaptiveBucketCount := uint16(0)
		highCardinality := cardinality > b.config.CardinalityThreshold
		adaptiveEligible := b.config.AdaptiveEnabled() &&
			(pd.observedTypes&(TypeString|TypeBool) != 0) &&
			len(pd.stringTerms) > 0
		if highCardinality && !adaptiveEligible {
			mode = PathModeBloomOnly
		} else if highCardinality {
			mode = PathModeAdaptiveHybrid
			adaptiveBucketCount = uint16(b.config.AdaptiveBucketCount)
		}
		if pd.trigrams != nil && pd.trigrams.TrigramCount() > 0 {
			flags |= FlagTrigramIndex
		}

		entry := PathEntry{
			PathID:                pd.pathID,
			PathName:              path,
			ObservedTypes:         pd.observedTypes,
			Cardinality:           cardinality,
			Mode:                  mode,
			Flags:                 flags,
			AdaptivePromotedTerms: adaptivePromotedTerms,
			AdaptiveBucketCount:   adaptiveBucketCount,
		}
		if pd.observedTypes&TypeString != 0 || pd.observedTypes&TypeBool != 0 {
			switch {
			case mode == PathModeAdaptiveHybrid:
				adaptive := b.buildAdaptiveStringIndex(pd)
				idx.AdaptiveStringIndexes[pd.pathID] = adaptive
				entry.AdaptivePromotedTerms = uint16(len(adaptive.Terms))
			case mode == PathModeClassic && len(pd.stringTerms) > 0:
				idx.StringIndexes[pd.pathID] = buildStringIndex(pd.stringTerms)
			}

			if len(pd.stringLengthStats) > 0 {
				sli := &StringLengthIndex{
					RGStats: make([]RGStringLengthStat, b.numRGs),
				}
				first := true
				for rgID, stat := range pd.stringLengthStats {
					if rgID < len(sli.RGStats) {
						sli.RGStats[rgID] = *stat
					}
					if first {
						sli.GlobalMin = stat.Min
						sli.GlobalMax = stat.Max
						first = false
					} else {
						if stat.Min < sli.GlobalMin {
							sli.GlobalMin = stat.Min
						}
						if stat.Max > sli.GlobalMax {
							sli.GlobalMax = stat.Max
						}
					}
				}
				idx.StringLengthIndexes[pd.pathID] = sli
			}
		}

		idx.PathDirectory = append(idx.PathDirectory, entry)
		idx.pathLookup[path] = pd.pathID

		idx.PathCardinality[pd.pathID] = pd.hll

		if pd.observedTypes&(TypeInt|TypeFloat) != 0 && len(pd.numericStats) > 0 {
			ni := &NumericIndex{
				ValueType: pd.numericValueType,
				RGStats:   make([]RGNumericStat, b.numRGs),
			}
			if pd.numericValueType == NumericValueTypeIntOnly {
				ni.IntGlobalMin = pd.intGlobalMin
				ni.IntGlobalMax = pd.intGlobalMax
				ni.GlobalMin = float64(pd.intGlobalMin)
				ni.GlobalMax = float64(pd.intGlobalMax)
			} else {
				ni.GlobalMin = pd.floatGlobalMin
				ni.GlobalMax = pd.floatGlobalMax
			}
			for rgID, stat := range pd.numericStats {
				if rgID < len(ni.RGStats) {
					ni.RGStats[rgID] = *stat
				}
			}
			idx.NumericIndexes[pd.pathID] = ni
		}

		if pd.nullRGs.Count() > 0 || pd.presentRGs.Count() > 0 {
			idx.NullIndexes[pd.pathID] = &NullIndex{
				NullRGBitmap:    pd.nullRGs,
				PresentRGBitmap: pd.presentRGs,
			}
		}
		if agg := b.buildAggregateIndex(pd, aggregatedRGs); agg != nil {
			idx.AggregateIndexes[pd.pathID] = agg
		}

		if pd.trigrams != nil && pd.trigrams.TrigramCount() > 0 {
			idx.TrigramIndexes[pd.pathID] = pd.trigrams
		}
	}

	idx.Header.NumPaths = uint32(len(idx.PathDirectory))
	idx.representations = collectMaterializedRepresentationsFromConfig(idx.Config, idx.pathLookup)
	if err := idx.rebuildRepresentationLookup(); err != nil {
		// Finalize() only panics here on broken builder invariants. User-driven
		// cases such as missing derived values are filtered out above when we
		// collect only materialized representations.
		panic(err)
	}
	if err := idx.buildCompanionTransformers(idx.Config); err != nil {
		// Every representation comes from the builder's config here, so
		// none is classified on its own.
		panic(errors.Wrap(err, "build companion transformers"))
	}
	return idx
}

// aggregatedRowGroups lists the row groups that received more than one
// document. It is empty for one-document-per-DocID indexes, which then carry
// no AggregateIndex at all.
func (b *GINBuilder) aggregatedRowGroups() []int {
	var rgs []int
	for rg, n := range b.docCounts {
		if n >= 2 {
			rgs = append(rgs, rg)
		}
	}
	return rgs
}

func (b *GINBuilder) buildAggregateIndex(pd *pathBuildData, aggregatedRGs []int) *AggregateIndex {
	if len(aggregatedRGs) == 0 {
		return nil
	}
	multiDoc := MustNewRGSet(b.numRGs)
	absent := MustNewRGSet(b.numRGs)
	for _, rg := range aggregatedRGs {
		n := pd.presentDocs[rg]
		if n >= 2 {
			multiDoc.Set(rg)
		}
		if n < b.docCounts[rg] {
			absent.Set(rg)
		}
	}
	multiValue := NoRGs(b.numRGs)
	var distinct []uint32
	if !multiDoc.IsEmpty() {
		multiValue, distinct = b.multiValueRowGroups(pd, multiDoc)
	}
	if multiValue.IsEmpty() && absent.IsEmpty() {
		return nil
	}
	return &AggregateIndex{MultiValueRGs: multiValue, AbsentRGs: absent, DistinctCounts: distinct}
}

// multiValueRowGroups returns the row groups of multiDoc holding at least
// two distinct values, with one count per returned row group in bit order.
// See AggregateIndex.DistinctCounts for what counts as one value. The
// numeric loop runs last because a range resets the count to 0 (unknown).
func (b *GINBuilder) multiValueRowGroups(pd *pathBuildData, multiDoc *RGSet) (*RGSet, []uint32) {
	counts := make([]uint32, b.numRGs)
	countRG := func(rg uint32) bool {
		counts[rg]++
		return true
	}
	pd.nullRGs.Roaring().Iterate(countRG)
	pd.containerRGs.Roaring().Iterate(countRG)
	for _, bitmap := range pd.stringTerms {
		bitmap.Roaring().Iterate(countRG)
	}
	multi := MustNewRGSet(b.numRGs)
	for rg, stat := range pd.numericStats {
		if !stat.HasValue {
			continue
		}
		if stat.IntMin != stat.IntMax || stat.Min != stat.Max {
			counts[rg] = 0
			multi.Set(rg)
			continue
		}
		counts[rg]++
	}
	for rg, n := range counts {
		if n >= 2 {
			multi.Set(rg)
		}
	}
	multiValue := multi.Intersect(multiDoc)
	if multiValue.IsEmpty() {
		return multiValue, nil
	}
	rgs := multiValue.ToSlice()
	distinct := make([]uint32, len(rgs))
	for i, rg := range rgs {
		distinct[i] = counts[rg]
	}
	return multiValue, distinct
}
