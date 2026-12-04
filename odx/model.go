// Package odx reads ASAM MCD-2D / ISO 22901-1 ODX diagnostic descriptions and
// PDX archives into resolved ECU service catalogs.
//
// It resolves multi-file PDX archives, ODXLINK and SNREF references, layer
// inheritance (PROTOCOL, FUNCTIONAL-GROUP, BASE-VARIANT, ECU-VARIANT, and
// ECU-SHARED-DATA with NOT-INHERITED exclusions), communication parameters,
// state charts, diagnostic services, and UDS payload codecs. Unsupported ODX
// constructs are preserved as explicit diagnostics rather than silently dropped.
package odx

import (
	"encoding/binary"
	"time"
)

// Metadata retains the identity and presentation text of an ODX element.
type Metadata struct {
	ID          string
	ShortName   string
	LongName    string
	Description string
}

// DisplayName returns LongName when present, otherwise ShortName.
func (m Metadata) DisplayName() string {
	if m.LongName != "" {
		return m.LongName
	}
	return m.ShortName
}

// LayerKind identifies the diagnostic layer category in an ODX hierarchy.
type LayerKind string

const (
	LayerProtocol        LayerKind = "PROTOCOL"
	LayerFunctionalGroup LayerKind = "FUNCTIONAL-GROUP"
	LayerBaseVariant     LayerKind = "BASE-VARIANT"
	LayerECUVariant      LayerKind = "ECU-VARIANT"
	LayerECUSharedData   LayerKind = "ECU-SHARED-DATA"
)

// LayerInfo summarizes one diagnostic layer declared in a Document.
type LayerInfo struct {
	Metadata
	Kind      LayerKind
	Container string
}

// DiagnosticKind classifies a non-fatal problem encountered while loading or
// resolving an ODX database.
type DiagnosticKind string

const (
	DiagnosticDocument    DiagnosticKind = "document"
	DiagnosticReference   DiagnosticKind = "reference"
	DiagnosticInheritance DiagnosticKind = "inheritance"
	DiagnosticService     DiagnosticKind = "service"
	DiagnosticMessage     DiagnosticKind = "message"
	DiagnosticCodec       DiagnosticKind = "codec"
	DiagnosticComParam    DiagnosticKind = "comparam"
	DiagnosticState       DiagnosticKind = "state"
	DiagnosticDID         DiagnosticKind = "did"
)

// Diagnostic reports an incomplete or unsupported part of a Document or Database.
type Diagnostic struct {
	Path    string
	Source  Metadata
	Kind    DiagnosticKind
	Message string
}

// Database is the resolved diagnostic catalog for one selected ODX layer.
// Treat all returned catalog objects as read-only.
type Database struct {
	Layer          LayerInfo
	Parents        []LayerInfo
	Services       []*Service
	DIDs           []*DID
	States         []State
	Sessions       []State
	SecurityLevels []State
	ComParams      []ComParam
	CAN            CANConfig
	Diagnostics    []Diagnostic

	servicesByName   map[string]int
	didsByName       map[string]int
	didsByIdentifier map[uint16]int
	comParamsByName  map[string]int
}

// ServiceByName returns the resolved service with shortName. Missing or
// ambiguous names return false.
func (db *Database) ServiceByName(shortName string) (*Service, bool) {
	if db == nil {
		return nil, false
	}
	index, ok := db.servicesByName[shortName]
	if !ok || index < 0 {
		return nil, false
	}
	return db.Services[index], true
}

// DIDByIdentifier returns the DID view for identifier. Missing or ambiguous
// identifiers return false; every entry remains available in DIDs.
func (db *Database) DIDByIdentifier(identifier uint16) (*DID, bool) {
	if db == nil {
		return nil, false
	}
	index, ok := db.didsByIdentifier[identifier]
	if !ok || index < 0 {
		return nil, false
	}
	return db.DIDs[index], true
}

// DIDByName returns the DID view with Name equal to name. Missing or ambiguous
// names return false; every entry remains available in DIDs.
func (db *Database) DIDByName(name string) (*DID, bool) {
	if db == nil {
		return nil, false
	}
	index, ok := db.didsByName[name]
	if !ok || index < 0 {
		return nil, false
	}
	return db.DIDs[index], true
}

// ComParam returns the effective communication parameter with shortName.
func (db *Database) ComParam(shortName string) (ComParam, bool) {
	if db == nil {
		return ComParam{}, false
	}
	index, ok := db.comParamsByName[shortName]
	if !ok || index < 0 {
		return ComParam{}, false
	}
	return db.ComParams[index], true
}

// CANConfig summarizes standard ISO 15765 / ISO 11898 CAN addressing and UDS
// timing parameters extracted from the layer's effective ComParams. Absent
// parameters remain nil rather than acquiring invented defaults.
type CANConfig struct {
	PhysRequestID  *uint32
	PhysResponseID *uint32
	FuncRequestID  *uint32
	Baudrate       *uint32
	DataBaudrate   *uint32
	MaxPayloadSize *int
	CANFD          bool
	P2Max          *time.Duration
	P2StarMax      *time.Duration
	S3Client       *time.Duration
}

// ComParam is one effective communication parameter on a resolved layer.
// Simple ComParams populate Value; COMPLEX-COMPARAM instances populate Values
// (keyed by child COMPARAM SHORT-NAME) and RawValues (in positional order).
type ComParam struct {
	Metadata
	Protocol   string
	ParamClass string
	Value      string
	Values     map[string]string
	RawValues  []string
}

// State is one state declared inside a STATE-CHART.
type State struct {
	Metadata
	Chart         Metadata
	ChartSemantic string
}

// StateTransition is one declared transition inside a STATE-CHART.
type StateTransition struct {
	Metadata
	From State
	To   State
}

// Service is one effective DIAG-SERVICE on the selected layer.
type Service struct {
	Metadata
	Semantic          string
	Addressing        string
	TransmissionMode  string
	FunctionalClasses []Metadata
	ServiceID         *uint8
	Preconditions     []State
	Transitions       []StateTransition
	Request           *Message
	PositiveResponses []*Message
	NegativeResponses []*Message
	Err               error
}

// DID is a convenience view of fixed-DID ReadDataByIdentifier (0x22) and
// WriteDataByIdentifier (0x2E) services sharing a 16-bit identifier.
type DID struct {
	Identifier uint16
	Name       string
	Read       []*Service
	Write      []*Service
}

// ParameterKind identifies an ODX PARAM xsi:type.
type ParameterKind string

const (
	ParamCodedConst      ParameterKind = "CODED-CONST"
	ParamPhysConst       ParameterKind = "PHYS-CONST"
	ParamValue           ParameterKind = "VALUE"
	ParamMatchingRequest ParameterKind = "MATCHING-REQUEST-PARAM"
	ParamReserved        ParameterKind = "RESERVED"
	ParamNRCConst        ParameterKind = "NRC-CONST"
	ParamOther           ParameterKind = "OTHER"
)

// Parameter preserves one declared ODX PARAM on a message in source order.
type Parameter struct {
	Metadata
	Kind                ParameterKind
	Semantic            string
	BytePosition        *uint32
	BitPosition         uint8
	BitLength           uint32
	ByteOrder           binary.ByteOrder
	Encoding            Encoding
	BitMask             *uint64
	CodedValue          string
	NumericValue        *uint64
	RawBytes            []byte
	AllowedRawBytes     [][]byte
	RequestBytePosition *uint32
	Err                 error
}

// Message describes a REQUEST, POS-RESPONSE, or NEG-RESPONSE PDU.
//
// Encode and Decode operate on the complete UDS PDU (including leading SID,
// constant prefix bytes, and echoed request bytes). Record exposes only the
// data portion starting at PrefixLength bytes into the PDU, matching the
// payload slices accepted and returned by uds.Client DID helpers.
type Message struct {
	Metadata
	Parameters   []Parameter
	PrefixLength uint32
	Record       *Record
	Err          error

	codec *messageCodec
}

// Record describes the data portion of a Message starting at Message.PrefixLength.
type Record struct {
	Metadata
	Name      string
	Length    uint32
	MaxLength uint32
	Unbounded bool
	Fields    []Field

	codec *recordCodec
}

// Values maps record or message field short names to their physical values.
// Encoding accepts Go numeric values, json.Number, strings for text and choice
// labels, []byte for A_BYTEFIELD, and []Values for repeated structure fields.
type Values map[string]any

// Encoding describes the coded wire representation of a Field.
type Encoding string

const (
	EncodingUnsigned    Encoding = "A_UINT32"
	EncodingSigned      Encoding = "A_INT32"
	EncodingFloat       Encoding = "A_FLOAT32"
	EncodingDouble      Encoding = "A_FLOAT64"
	EncodingASCII       Encoding = "A_ASCIISTRING"
	EncodingUTF8        Encoding = "A_UTF8STRING"
	EncodingUnicode2    Encoding = "A_UNICODE2STRING"
	EncodingByteField   Encoding = "A_BYTEFIELD"
	EncodingStructArray Encoding = "STRUCT_ARRAY"
)

// Termination identifies how a MIN-MAX-LENGTH-TYPE field terminates.
type Termination string

const (
	TerminationNone     Termination = ""
	TerminationEndOfPDU Termination = "END-OF-PDU"
	TerminationZero     Termination = "ZERO"
	TerminationHexFF    Termination = "HEX-FF"
)

// IntervalBound represents one inclusive or exclusive endpoint of a COMPU-SCALE limit.
type IntervalBound struct {
	Value float64
	Open  bool
}

// LinearConversion maps physical = (Offset + Factor*raw) / Denominator, which
// simplifies to physical = raw*Scale + OffsetScaled.
type LinearConversion struct {
	Scale      float64
	Offset     float64
	LowerLimit *IntervalBound
	UpperLimit *IntervalBound
	InverseRaw *float64
	PhysType   Encoding
}

// Choice maps an exact integer raw value (or closed integer range) to a label.
// HasLower/HasUpper distinguish finite bounds from INFINITE interval endpoints.
type Choice struct {
	Value      int64
	UpperValue int64
	HasLower   bool
	HasUpper   bool
	InverseRaw *int64
	Label      string
}

// ScaleSegment represents one COMPU-SCALE entry in a SCALE-LINEAR conversion.
// Either Label (constant text) or Linear (linear interpolation) is set.
type ScaleSegment struct {
	LowerLimit *IntervalBound
	UpperLimit *IntervalBound
	Label      *string
	InverseRaw *int64
	Linear     *LinearConversion
}

// Extent bounds the byte length (for MIN-MAX-LENGTH-TYPE) or item count (for
// END-OF-PDU-FIELD) of a variable-length field. Max == 0 with Unbounded == true
// means no upper limit was declared.
type Extent struct {
	Min       uint32
	Max       uint32
	Unbounded bool
}

// Field describes one coded data field within a Record or nested structure.
// ByteOffset is relative to the start of the enclosing Record or structure
// item. BitPosition is the bit offset [0..7] from the least-significant bit of
// ByteOffset per ASAM MCD-2D section 7.3.6.3.
type Field struct {
	Metadata
	Datatype        Metadata
	Groups          []Metadata
	Name            string
	ByteOffset      uint32
	BitPosition     uint8
	BitLength       uint32
	ByteOrder       binary.ByteOrder
	Encoding        Encoding
	BitMask         *uint64
	Conversion      *LinearConversion
	Choices         []Choice
	ScaleSegments   []ScaleSegment
	DefaultLabel    *string
	DefaultRaw      *int64
	Unit            string
	Variable        *Extent
	Termination     Termination
	PhysicalDefault *string
	ItemCount       uint32
	ItemByteSize    uint32
	Elements        []Field
}
