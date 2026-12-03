// Package trace detects and reads CAN trace files into gocan captures and
// record writers with unified metadata, diagnostics, and input limits.
package trace

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/tomrford/gocan"
	"github.com/tomrford/gocan/asc"
	"github.com/tomrford/gocan/mf4"
)

const (
	defaultMaxInputBytes      = 512 << 20
	defaultMaxDataBytes       = 512 << 20
	defaultMaxAttachmentBytes = 64 << 20
	defaultMaxLineBytes       = 64 << 10
	defaultMaxDiagnostics     = 1024
)

var (
	// ErrUnsupportedFormat indicates that the trace format could not be
	// identified or is not supported.
	ErrUnsupportedFormat = errors.New("trace: unsupported trace format")
	// ErrLimitExceeded indicates that a trace input exceeded a configured Limits bound.
	ErrLimitExceeded = errors.New("trace: input limit exceeded")
)

// Format identifies a supported CAN trace file format.
type Format uint8

const (
	// FormatUnknown indicates an unrecognized or auto-detected format.
	FormatUnknown Format = iota
	// FormatASC is the Vector ASCII CAN trace format.
	FormatASC
	// FormatMF4 is the ASAM MDF 4.x raw CAN bus-logging format.
	FormatMF4
)

// String returns the format name.
func (f Format) String() string {
	switch f {
	case FormatASC:
		return "asc"
	case FormatMF4:
		return "mf4"
	default:
		return "unknown"
	}
}

// Limits bounds resource consumption while reading untrusted or large traces.
// Zero values select safe defaults; MaxRecords 0 means unlimited.
type Limits struct {
	// MaxInputBytes caps total raw bytes read from a streaming io.Reader.
	// Zero defaults to 512 MiB.
	MaxInputBytes int64
	// MaxDataBytes caps decompressed/materialized data bytes in binary formats
	// such as MF4. Zero defaults to 512 MiB.
	MaxDataBytes int64
	// MaxAttachmentBytes caps the uncompressed size of any embedded DBC
	// attachment. Zero defaults to 64 MiB.
	MaxAttachmentBytes int64
	// MaxRecords caps total emitted frames and events. Zero means unlimited.
	MaxRecords int64
	// MaxLineBytes caps any single line in text formats such as ASC.
	// Zero defaults to 64 KiB.
	MaxLineBytes int
	// MaxDiagnostics caps retained Diagnostic entries. Zero defaults to 1024;
	// negative retains none while still counting DroppedDiagnostics.
	MaxDiagnostics int
}

// Options configures Load, LoadFile, and Stream.
type Options struct {
	// Format forces a specific trace format. FormatUnknown auto-detects from
	// header bytes and file name.
	Format Format
	// BaseTime anchors relative timestamps when the trace has no header start
	// time. The zero value defaults to the Unix epoch (1970-01-01T00:00:00Z).
	BaseTime time.Time
	// Location interprets header dates that carry no time zone (such as ASC).
	// Nil defaults to time.Local.
	Location *time.Location
	// Limits bounds memory, record count, and retained diagnostics.
	Limits Limits
}

// Diagnostic reports a non-fatal warning or skipped item encountered during import.
type Diagnostic struct {
	Line    int
	Offset  int64
	Message string
}

// BusInfo describes one CAN bus observed in a trace.
type BusInfo struct {
	ID   gocan.BusID
	Name string
}

// Database holds an embedded DBC extracted from a trace file.
// Bus is 0 when the database is not linked to a specific CAN bus.
type Database struct {
	Bus  gocan.BusID
	Name string
	Data []byte
}

// Metadata describes file-level properties and diagnostics from a trace read.
type Metadata struct {
	Format             Format
	StartTime          time.Time
	HasStartTime       bool
	Buses              []BusInfo
	Databases          []Database
	ToolName           string
	ToolVersion        string
	Comment            string
	Properties         map[string]string
	Diagnostics        []Diagnostic
	DroppedDiagnostics int
}

// Detect identifies a trace format from leading file bytes and/or filename.
// Header magic takes precedence over file extension.
func Detect(name string, header []byte) Format {
	if len(header) >= 8 {
		sig := string(header[:8])
		if sig == "MDF     " || sig == "UnFinMF " {
			return FormatMF4
		}
	}
	switch strings.ToLower(filepath.Ext(name)) {
	case ".mf4", ".mdf":
		return FormatMF4
	case ".asc":
		return FormatASC
	}
	if looksLikeASC(header) {
		return FormatASC
	}
	return FormatUnknown
}

func looksLikeASC(header []byte) bool {
	h := bytes.TrimPrefix(header, []byte{0xEF, 0xBB, 0xBF})
	h = bytes.TrimLeft(h, " \t\r\n")
	if len(h) == 0 {
		return false
	}
	prefixes := []string{
		"date ",
		"base hex",
		"base dec",
		"Begin Triggerblock",
		"begin triggerblock",
		"internal events logged",
		"no internal events logged",
		"// version",
	}
	for _, p := range prefixes {
		if bytes.HasPrefix(h, []byte(p)) {
			return true
		}
	}
	return false
}

// LoadFile opens path and loads the trace into a new Capture.
func LoadFile(path string, opts Options) (*gocan.Capture, Metadata, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, Metadata{}, err
	}
	defer f.Close()
	return Load(f, filepath.Base(path), opts)
}

// Load reads a trace from input into a new Capture.
func Load(input io.Reader, name string, opts Options) (*gocan.Capture, Metadata, error) {
	capture := gocan.NewCapture()
	meta, err := Stream(input, name, capture.RecordWriter(), opts)
	if err != nil {
		return nil, meta, err
	}
	return capture, meta, nil
}

// Stream detects (unless opts.Format is set) and streams a trace into dst.
func Stream(input io.Reader, name string, dst gocan.RecordWriter, opts Options) (Metadata, error) {
	if input == nil {
		return Metadata{}, errors.New("trace: reader requires an input")
	}
	if dst == nil {
		return Metadata{}, errors.New("trace: reader requires a destination writer")
	}

	maxInput := opts.Limits.MaxInputBytes
	if maxInput <= 0 {
		maxInput = defaultMaxInputBytes
	}

	// Fast path when input supports random access, known size, and current offset.
	if ra, size, ok := readerAtWithSize(input); ok {
		if size > maxInput {
			format := opts.Format
			if format == FormatUnknown {
				format = Detect(name, nil)
			}
			return Metadata{Format: format}, fmt.Errorf("%w: input size %d exceeds %d bytes", ErrLimitExceeded, size, maxInput)
		}
		var head [64]byte
		n := int(min(size, int64(len(head))))
		if n > 0 {
			if _, err := ra.ReadAt(head[:n], 0); err != nil && !errors.Is(err, io.EOF) {
				return Metadata{}, err
			}
		}
		format := opts.Format
		if format == FormatUnknown {
			format = Detect(name, head[:n])
		}
		switch format {
		case FormatMF4:
			return streamMF4(ra, size, dst, opts)
		case FormatASC:
			return streamASC(io.NewSectionReader(ra, 0, size), dst, opts)
		default:
			return Metadata{}, fmt.Errorf("%w: %q", ErrUnsupportedFormat, name)
		}
	}

	// Streaming path: apply MaxInputBytes during sniffing and preserve reader errors.
	bounded := &boundedReader{r: input, remaining: maxInput}
	var head [64]byte
	sniffCap := int(min(int64(len(head)), maxInput))
	n := 0
	for n < sniffCap {
		k, err := bounded.Read(head[n:sniffCap])
		n += k
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return Metadata{}, err
		}
	}
	prefix := head[:n]
	combined := io.MultiReader(bytes.NewReader(prefix), bounded)

	format := opts.Format
	if format == FormatUnknown {
		format = Detect(name, prefix)
	}

	switch format {
	case FormatASC:
		return streamASC(combined, dst, opts)

	case FormatMF4:
		data, err := io.ReadAll(combined)
		if err != nil {
			return Metadata{Format: FormatMF4}, err
		}
		return streamMF4(bytes.NewReader(data), int64(len(data)), dst, opts)

	default:
		if bounded.remaining <= 0 {
			var probe [1]byte
			if _, perr := bounded.Read(probe[:]); perr != nil && !errors.Is(perr, io.EOF) {
				return Metadata{}, perr
			}
		}
		return Metadata{}, fmt.Errorf("%w: %q", ErrUnsupportedFormat, name)
	}
}

func streamASC(r io.Reader, dst gocan.RecordWriter, opts Options) (Metadata, error) {
	maxLine := opts.Limits.MaxLineBytes
	if maxLine <= 0 {
		maxLine = defaultMaxLineBytes
	}
	maxData := opts.Limits.MaxDataBytes
	if maxData <= 0 {
		maxData = defaultMaxDataBytes
	}
	maxDiag := opts.Limits.MaxDiagnostics
	if maxDiag == 0 {
		maxDiag = defaultMaxDiagnostics
	}

	am, err := asc.Read(r, dst, asc.ReadOptions{
		BaseTime:       opts.BaseTime,
		Location:       opts.Location,
		MaxLineBytes:   maxLine,
		MaxDataBytes:   maxData,
		MaxRecords:     opts.Limits.MaxRecords,
		MaxDiagnostics: maxDiag,
	})
	meta := Metadata{
		Format:             FormatASC,
		StartTime:          am.StartTime,
		HasStartTime:       am.HasStartTime,
		DroppedDiagnostics: am.DroppedDiagnostics,
	}
	if len(am.Buses) > 0 {
		meta.Buses = make([]BusInfo, len(am.Buses))
		for i, id := range am.Buses {
			meta.Buses[i] = BusInfo{ID: id}
		}
	}
	if len(am.Diagnostics) > 0 {
		meta.Diagnostics = make([]Diagnostic, len(am.Diagnostics))
		for i, d := range am.Diagnostics {
			meta.Diagnostics[i] = Diagnostic{Line: d.Line, Message: d.Message}
		}
	}
	if errors.Is(err, asc.ErrLimitExceeded) {
		return meta, fmt.Errorf("%w: %w", ErrLimitExceeded, err)
	}
	return meta, err
}

func streamMF4(ra io.ReaderAt, size int64, dst gocan.RecordWriter, opts Options) (Metadata, error) {
	maxData := opts.Limits.MaxDataBytes
	if maxData <= 0 {
		maxData = defaultMaxDataBytes
	}
	maxAtt := opts.Limits.MaxAttachmentBytes
	if maxAtt <= 0 {
		maxAtt = defaultMaxAttachmentBytes
	}
	maxDiag := opts.Limits.MaxDiagnostics
	if maxDiag == 0 {
		maxDiag = defaultMaxDiagnostics
	}

	mm, err := mf4.Read(ra, size, dst, mf4.ReadOptions{
		BaseTime:           opts.BaseTime,
		Location:           opts.Location,
		MaxDataBytes:       maxData,
		MaxAttachmentBytes: maxAtt,
		MaxRecords:         opts.Limits.MaxRecords,
		MaxDiagnostics:     maxDiag,
	})
	meta := Metadata{
		Format:             FormatMF4,
		StartTime:          mm.StartTime,
		HasStartTime:       mm.HasStartTime,
		ToolName:           mm.ToolName,
		ToolVersion:        mm.ToolVersion,
		Comment:            mm.Comment,
		Properties:         mm.Properties,
		DroppedDiagnostics: mm.DroppedDiagnostics,
	}
	if len(mm.Buses) > 0 {
		meta.Buses = make([]BusInfo, len(mm.Buses))
		for i, b := range mm.Buses {
			meta.Buses[i] = BusInfo{ID: b.ID, Name: b.Name}
		}
	}
	if len(mm.Databases) > 0 {
		meta.Databases = make([]Database, len(mm.Databases))
		for i, db := range mm.Databases {
			meta.Databases[i] = Database{Bus: db.Bus, Name: db.Name, Data: db.Data}
		}
	}
	if len(mm.Diagnostics) > 0 {
		meta.Diagnostics = make([]Diagnostic, len(mm.Diagnostics))
		for i, d := range mm.Diagnostics {
			meta.Diagnostics[i] = Diagnostic{Offset: d.Offset, Message: d.Message}
		}
	}
	if errors.Is(err, mf4.ErrLimitExceeded) {
		return meta, fmt.Errorf("%w: %w", ErrLimitExceeded, err)
	}
	return meta, err
}

func readerAtWithSize(r io.Reader) (io.ReaderAt, int64, bool) {
	seeker, ok := r.(io.Seeker)
	if !ok {
		return nil, 0, false
	}
	pos, err := seeker.Seek(0, io.SeekCurrent)
	if err != nil || pos < 0 {
		return nil, 0, false
	}

	var ra io.ReaderAt
	var total int64
	if f, ok := r.(*os.File); ok {
		info, err := f.Stat()
		if err != nil || !info.Mode().IsRegular() {
			return nil, 0, false
		}
		ra = f
		total = info.Size()
	} else {
		type sizer interface {
			io.ReaderAt
			Size() int64
		}
		s, ok := r.(sizer)
		if !ok {
			return nil, 0, false
		}
		ra = s
		total = s.Size()
	}

	if pos > total {
		return nil, 0, false
	}
	if pos == 0 {
		return ra, total, true
	}
	rem := total - pos
	return io.NewSectionReader(ra, pos, rem), rem, true
}

type boundedReader struct {
	r         io.Reader
	remaining int64
}

func (b *boundedReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if b.remaining <= 0 {
		var probe [1]byte
		n, err := b.r.Read(probe[:])
		if n > 0 {
			return 0, fmt.Errorf("%w: input exceeds byte limit", ErrLimitExceeded)
		}
		if err != nil {
			return 0, err
		}
		return 0, nil
	}
	if int64(len(p)) > b.remaining {
		p = p[:b.remaining]
	}
	n, err := b.r.Read(p)
	b.remaining -= int64(n)
	return n, err
}
