package asc

import (
	"bufio"
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/tomrford/gocan"
)

const (
	defaultMaxLineBytes   = 64 << 10
	defaultMaxDataBytes   = 512 << 20
	defaultMaxDiagnostics = 1024
	stagedRecordBytes     = 32
)

// ErrLimitExceeded indicates that an ASC input exceeded a configured ReadOptions limit.
var ErrLimitExceeded = errors.New("asc: input limit exceeded")

// Diagnostic reports a non-fatal issue encountered while reading an ASC trace,
// such as a skipped malformed line or remapped channel.
type Diagnostic struct {
	Line    int
	Message string
}

// ReadOptions configures Read and Load. The zero value uses safe defaults.
type ReadOptions struct {
	// BaseTime anchors timestamps when the file has no valid header date.
	// The zero value defaults to the Unix epoch (1970-01-01T00:00:00Z).
	BaseTime time.Time
	// Location interprets ASC header dates, which carry no time zone.
	// Nil defaults to time.Local, matching Writer.
	Location *time.Location
	// MaxLineBytes bounds the length of any single line. Zero defaults to 64 KiB.
	MaxLineBytes int
	// MaxDataBytes bounds total staged record and payload bytes buffered while
	// ensuring chronological output. Zero defaults to 512 MiB.
	MaxDataBytes int64
	// MaxRecords bounds total emitted frames and events. Zero means unlimited.
	MaxRecords int64
	// MaxDiagnostics bounds retained Diagnostic entries. Zero defaults to 1024;
	// negative retains none while still counting DroppedDiagnostics.
	MaxDiagnostics int
}

// Metadata describes file-level properties observed while reading an ASC trace.
type Metadata struct {
	// StartTime is the parsed header start time in UTC, or the effective
	// BaseTime when HasStartTime is false.
	StartTime time.Time
	// HasStartTime reports whether the trace supplied a parseable header date.
	HasStartTime bool
	// Buses lists distinct bus IDs observed in emitted frames and events, sorted.
	Buses []gocan.BusID
	// Diagnostics records non-fatal parse warnings and skipped lines.
	Diagnostics []Diagnostic
	// DroppedDiagnostics counts diagnostics omitted due to MaxDiagnostics.
	DroppedDiagnostics int
}

// Load reads an ASC trace from input into a new Capture.
func Load(input io.Reader, opts ReadOptions) (*gocan.Capture, Metadata, error) {
	capture := gocan.NewCapture()
	meta, err := Read(input, capture.RecordWriter(), opts)
	if err != nil {
		return nil, meta, err
	}
	return capture, meta, nil
}

// Read streams frames and events from an ASC trace into dst in monotonically
// non-decreasing timestamp order (preserving file order for equal timestamps).
//
// Malformed frame lines are skipped and recorded as Diagnostics rather than
// failing the stream. Writer errors, I/O errors, malformed base directives,
// and configured limit violations stop reading immediately and return the
// Metadata gathered so far alongside the error.
func Read(input io.Reader, dst gocan.RecordWriter, opts ReadOptions) (Metadata, error) {
	if input == nil {
		return Metadata{}, errors.New("asc: reader requires an input")
	}
	if dst == nil {
		return Metadata{}, errors.New("asc: reader requires a destination writer")
	}

	baseTime := opts.BaseTime.UTC()
	if opts.BaseTime.IsZero() {
		baseTime = time.Unix(0, 0).UTC()
	}
	if !validUnixNano(baseTime) {
		return Metadata{}, fmt.Errorf("asc: base time %s is outside the nanosecond Unix range", opts.BaseTime)
	}
	loc := opts.Location
	if loc == nil {
		loc = time.Local
	}
	maxLine := opts.MaxLineBytes
	if maxLine <= 0 {
		maxLine = defaultMaxLineBytes
	}
	maxData := opts.MaxDataBytes
	if maxData <= 0 {
		maxData = defaultMaxDataBytes
	}
	maxDiag := opts.MaxDiagnostics
	if maxDiag == 0 {
		maxDiag = defaultMaxDiagnostics
	} else if maxDiag < 0 {
		maxDiag = 0
	}

	state := ascReader{
		dst:             dst,
		location:        loc,
		baseTime:        baseTime,
		fileStart:       baseTime,
		blockStart:      baseTime,
		radix:           16,
		relative:        false,
		maxDataBytes:    maxData,
		maxRecords:      opts.MaxRecords,
		maxDiagnostics:  maxDiag,
		buses:           make(map[gocan.BusID]struct{}),
		mappedZeroBusOK: false,
	}

	br := bufio.NewReaderSize(input, min(maxLine, 64<<10))
	var lineBuf []byte
	lineNum := 0
	var readErr error

	for {
		line, eof, err := readBoundedLine(br, &lineBuf, maxLine)
		if err != nil {
			readErr = err
			break
		}
		if len(line) == 0 && eof {
			break
		}
		lineNum++
		if lineNum == 1 {
			line = bytes.TrimPrefix(line, []byte{0xEF, 0xBB, 0xBF})
		}
		line = trimASCIIWhitespace(line)
		if len(line) > 0 {
			if err := state.processLine(lineNum, line); err != nil {
				readErr = err
				break
			}
		}
		if eof {
			break
		}
	}

	// On MaxRecords, flush the records admitted up to the limit before returning
	// ErrLimitExceeded so dst receives the accepted prefix consistently.
	if readErr != nil {
		if errors.Is(readErr, ErrLimitExceeded) && state.maxRecords > 0 && state.records >= state.maxRecords {
			if ferr := state.flush(); ferr != nil {
				return state.metadata(), ferr
			}
		}
		return state.metadata(), readErr
	}

	if err := state.flush(); err != nil {
		return state.metadata(), err
	}
	return state.metadata(), nil
}

type stagedRecord struct {
	timestamp     int64
	payloadOffset int
	id            uint32
	bus           gocan.BusID
	payloadLen    uint8
	dlc           uint8
	flags         gocan.FrameFlags
	direction     gocan.Direction
	eventKind     gocan.EventKind
	ctrlState     gocan.ControllerState
	txErr         uint8
	rxErr         uint8
	countsKnown   bool
}

type ascReader struct {
	dst          gocan.RecordWriter
	location     *time.Location
	baseTime     time.Time
	fileStart    time.Time
	blockStart   time.Time
	hasStart     bool
	radix        int
	relative     bool
	relOffset    int64
	records      int64
	maxRecords   int64
	stagedBytes  int64
	maxDataBytes int64

	staged     []stagedRecord
	payloads   []byte
	hasLastTS  bool
	lastTS     int64
	outOfOrder bool

	buses           map[gocan.BusID]struct{}
	mappedZeroBusOK bool

	maxDiagnostics     int
	diagnostics        []Diagnostic
	droppedDiagnostics int
}

func (r *ascReader) metadata() Metadata {
	buses := make([]gocan.BusID, 0, len(r.buses))
	for bus := range r.buses {
		buses = append(buses, bus)
	}
	slices.Sort(buses)
	return Metadata{
		StartTime:          r.fileStart,
		HasStartTime:       r.hasStart,
		Buses:              buses,
		Diagnostics:        r.diagnostics,
		DroppedDiagnostics: r.droppedDiagnostics,
	}
}

func (r *ascReader) addDiagnostic(line int, format string, args ...any) {
	if len(r.diagnostics) < r.maxDiagnostics {
		r.diagnostics = append(r.diagnostics, Diagnostic{
			Line:    line,
			Message: fmt.Sprintf(format, args...),
		})
	} else {
		r.droppedDiagnostics++
	}
}

func (r *ascReader) checkRecordLimit(payloadLen int) error {
	if r.maxRecords > 0 && r.records >= r.maxRecords {
		return fmt.Errorf("%w: record count exceeds %d", ErrLimitExceeded, r.maxRecords)
	}
	need := int64(stagedRecordBytes + payloadLen)
	if need > r.maxDataBytes-r.stagedBytes {
		return fmt.Errorf("%w: staged data exceeds %d bytes", ErrLimitExceeded, r.maxDataBytes)
	}
	r.records++
	r.stagedBytes += need
	return nil
}

func (r *ascReader) noteTimestamp(ts int64) {
	if r.hasLastTS && ts < r.lastTS {
		r.outOfOrder = true
	}
	r.hasLastTS = true
	r.lastTS = ts
}

func (r *ascReader) emitFrame(event gocan.FrameEvent) error {
	dataLen := event.Frame.DataLength()
	if err := r.checkRecordLimit(dataLen); err != nil {
		return err
	}
	ts := event.Timestamp.UnixNano()
	r.noteTimestamp(ts)
	offset := len(r.payloads)
	if dataLen > 0 {
		r.payloads = append(r.payloads, event.Frame.Data[:dataLen]...)
	}
	r.staged = append(r.staged, stagedRecord{
		timestamp:     ts,
		payloadOffset: offset,
		id:            event.Frame.ID,
		bus:           event.Bus,
		payloadLen:    uint8(dataLen),
		dlc:           event.Frame.DLC,
		flags:         event.Frame.Flags,
		direction:     event.Direction,
	})
	return nil
}

func (r *ascReader) emitEvent(event gocan.Event) error {
	if err := r.checkRecordLimit(0); err != nil {
		return err
	}
	ts := event.Timestamp.UnixNano()
	r.noteTimestamp(ts)
	r.staged = append(r.staged, stagedRecord{
		timestamp:   ts,
		bus:         event.Bus,
		eventKind:   event.Kind,
		ctrlState:   event.ControllerState,
		txErr:       event.TXErrorCount,
		rxErr:       event.RXErrorCount,
		countsKnown: event.ErrorCountsKnown,
	})
	return nil
}

func (r *ascReader) flush() error {
	if r.outOfOrder {
		slices.SortStableFunc(r.staged, func(a, b stagedRecord) int {
			return cmp.Compare(a.timestamp, b.timestamp)
		})
	}
	for i := range r.staged {
		rec := &r.staged[i]
		ts := time.Unix(0, rec.timestamp).UTC()
		if rec.eventKind != 0 {
			ev := gocan.Event{
				Bus:              rec.bus,
				Timestamp:        ts,
				Kind:             rec.eventKind,
				ControllerState:  rec.ctrlState,
				TXErrorCount:     rec.txErr,
				RXErrorCount:     rec.rxErr,
				ErrorCountsKnown: rec.countsKnown,
			}
			if err := r.dst.WriteEvent(ev); err != nil {
				return err
			}
			r.buses[ev.Bus] = struct{}{}
			continue
		}
		frame := gocan.Frame{
			ID:    rec.id,
			DLC:   rec.dlc,
			Flags: rec.flags,
		}
		if rec.payloadLen > 0 {
			copy(frame.Data[:], r.payloads[rec.payloadOffset:rec.payloadOffset+int(rec.payloadLen)])
		}
		fe := gocan.FrameEvent{
			Bus:       rec.bus,
			Timestamp: ts,
			Direction: rec.direction,
			Frame:     frame,
		}
		if err := r.dst.WriteFrame(fe); err != nil {
			return err
		}
		r.buses[fe.Bus] = struct{}{}
	}
	return nil
}

func (r *ascReader) processLine(lineNum int, line []byte) error {
	if bytes.HasPrefix(line, []byte("//")) {
		return nil
	}
	if bytes.Equal(line, []byte("internal events logged")) ||
		bytes.Equal(line, []byte("no internal events logged")) ||
		hasPrefixFoldASCII(line, "End TriggerBlock") {
		return nil
	}
	if rest, ok := stripPrefixASCII(line, "date "); ok {
		if !r.hasStart {
			if parsed, err := parseVectorDate(string(rest), r.location); err == nil {
				utc := parsed.UTC()
				r.fileStart = utc
				r.blockStart = utc
				r.hasStart = true
			} else {
				r.addDiagnostic(lineNum, "unrecognized header date")
			}
		}
		return nil
	}
	if hasPrefixFoldASCII(line, "Begin Triggerblock") {
		// Each trigger block restarts relative timestamps from zero and may
		// carry its own block start date. A trigger block date before any
		// records sets Metadata.StartTime; later blocks update blockStart
		// without shifting Metadata.StartTime forward.
		r.relOffset = 0
		if rest, ok := stripPrefixFoldASCII(line, "Begin Triggerblock "); ok {
			if parsed, err := parseVectorDate(string(rest), r.location); err == nil {
				utc := parsed.UTC()
				r.blockStart = utc
				if len(r.staged) == 0 || (r.hasStart && utc.Before(r.fileStart)) {
					r.fileStart = utc
					r.hasStart = true
				}
			}
		}
		return nil
	}
	if hasPrefixASCII(line, "base ") {
		return r.parseBaseLine(lineNum, line)
	}

	var tok lineTokens
	tok.init(line)
	tsTok, ok := tok.next()
	if !ok {
		return nil
	}
	offsetNs, tsErr := parseDecimalSecondsNs(tsTok)
	if tsErr != nil {
		// Non-timestamped unknown header/footer lines (e.g. "Begin Triggerblock")
		// are ignored without failing; overflow/too-precise timestamps are diagnosed.
		if errors.Is(tsErr, errTimestampRange) {
			r.addDiagnostic(lineNum, "%v", tsErr)
		}
		return nil
	}

	if r.relative {
		next, ok := addInt64Checked(r.relOffset, offsetNs)
		if !ok {
			r.addDiagnostic(lineNum, "relative timestamp overflow")
			return nil
		}
		r.relOffset = next
		offsetNs = r.relOffset
	}

	ts, ok := addTimeOffset(r.blockStart, offsetNs)
	if !ok {
		r.addDiagnostic(lineNum, "timestamp outside nanosecond Unix range")
		return nil
	}

	first, ok := tok.next()
	if !ok {
		return nil
	}

	// Known informational markers (no diagnostic needed).
	if bytes.Equal(first, []byte("Start")) && bytes.HasPrefix(tok.rest(), []byte("of measurement")) {
		return nil
	}
	if bytes.Equal(first, []byte("CANFD_STATISTIC")) || bytes.Equal(first, []byte("Statistic:")) {
		return nil
	}

	if bytes.Equal(first, []byte("CANFD")) {
		return r.parseCANFD(lineNum, ts, &tok)
	}

	if bytes.Equal(first, []byte("CAN")) {
		return r.parseCANStatus(lineNum, ts, &tok)
	}

	second, ok := tok.next()
	if !ok {
		return nil
	}

	if bytes.Equal(second, []byte("ErrorFrame")) {
		bus, err := r.parseBus(lineNum, first)
		if err != nil {
			r.addDiagnostic(lineNum, "invalid ErrorFrame channel %q", string(first))
			return nil
		}
		ev, err := gocan.NewErrorFrameEvent(bus, ts)
		if err != nil {
			r.addDiagnostic(lineNum, "invalid ErrorFrame event: %v", err)
			return nil
		}
		return r.emitEvent(ev)
	}

	// Classical CAN: <ts> <ch> <id>[x] <dir> <d|r> ...
	bus, err := r.parseBus(lineNum, first)
	if err != nil {
		// Could be a non-CAN timestamped event line (e.g. "1.000 TriggerEvent ...").
		// Only diagnose if it looks malformed or has a frame-like direction token.
		if dirTok, ok := tok.next(); ok && (parseDirection(dirTok) != 0) {
			r.addDiagnostic(lineNum, "invalid channel %q", string(first))
		}
		return nil
	}

	id, extended, err := parseID(r.radix, second)
	if err != nil {
		// Non-CAN channel event like "0.100 1 Statistic: ..."
		if !bytes.HasPrefix(second, []byte("Statistic")) {
			if dirTok, ok := tok.next(); ok && parseDirection(dirTok) != 0 {
				r.addDiagnostic(lineNum, "invalid CAN identifier %q", string(second))
			}
		}
		return nil
	}

	dirTok, ok := tok.next()
	if !ok {
		return nil
	}
	dir := parseDirection(dirTok)
	if dir == 0 {
		return nil
	}

	kindTok, ok := tok.next()
	if !ok {
		r.addDiagnostic(lineNum, "missing frame kind")
		return nil
	}

	switch {
	case bytes.Equal(kindTok, []byte("d")):
		dlcTok, ok := tok.next()
		if !ok {
			r.addDiagnostic(lineNum, "missing classical CAN DLC")
			return nil
		}
		dlc, err := parseDLC(dlcTok)
		if err != nil {
			r.addDiagnostic(lineNum, "invalid classical CAN DLC %q", string(dlcTok))
			return nil
		}
		dataLen, err := gocan.DLCToLength(dlc, false)
		if err != nil {
			r.addDiagnostic(lineNum, "invalid classical CAN DLC %d", dlc)
			return nil
		}
		var frame gocan.Frame
		frame.ID = id
		frame.DLC = dlc
		if extended {
			frame.Flags = gocan.FrameExtended
		}
		for i := range dataLen {
			bTok, ok := tok.next()
			if !ok {
				r.addDiagnostic(lineNum, "truncated classical CAN payload (got %d of %d bytes)", i, dataLen)
				return nil
			}
			b, err := parseByte(r.radix, bTok)
			if err != nil {
				r.addDiagnostic(lineNum, "invalid payload byte %q", string(bTok))
				return nil
			}
			frame.Data[i] = b
		}
		return r.emitFrame(gocan.FrameEvent{
			Bus:       bus,
			Timestamp: ts,
			Direction: dir,
			Frame:     frame,
		})

	case bytes.Equal(kindTok, []byte("r")):
		var dlc uint8
		if dlcTok, ok := tok.next(); ok {
			parsed, err := parseDLC(dlcTok)
			if err != nil {
				r.addDiagnostic(lineNum, "invalid remote CAN DLC %q", string(dlcTok))
				return nil
			}
			dlc = parsed
		}
		frame, err := gocan.NewRemoteFrame(id, dlc, extended)
		if err != nil {
			r.addDiagnostic(lineNum, "invalid remote frame: %v", err)
			return nil
		}
		return r.emitFrame(gocan.FrameEvent{
			Bus:       bus,
			Timestamp: ts,
			Direction: dir,
			Frame:     frame,
		})

	default:
		return nil
	}
}

func (r *ascReader) parseCANFD(lineNum int, ts time.Time, tok *lineTokens) error {
	chTok, ok := tok.next()
	if !ok {
		r.addDiagnostic(lineNum, "truncated CANFD line: missing channel")
		return nil
	}
	bus, err := r.parseBus(lineNum, chTok)
	if err != nil {
		r.addDiagnostic(lineNum, "invalid CANFD channel %q", string(chTok))
		return nil
	}
	dirTok, ok := tok.next()
	if !ok {
		r.addDiagnostic(lineNum, "truncated CANFD line: missing direction")
		return nil
	}
	if equalFoldASCII(dirTok, "ErrorFrame") {
		ev, err := gocan.NewErrorFrameEvent(bus, ts)
		if err != nil {
			r.addDiagnostic(lineNum, "invalid CANFD ErrorFrame event: %v", err)
			return nil
		}
		return r.emitEvent(ev)
	}
	dir := parseDirection(dirTok)
	if dir == 0 {
		r.addDiagnostic(lineNum, "invalid CANFD direction %q", string(dirTok))
		return nil
	}
	idTok, ok := tok.next()
	if !ok {
		r.addDiagnostic(lineNum, "truncated CANFD line: missing identifier")
		return nil
	}
	if equalFoldASCII(idTok, "ErrorFrame") {
		ev, err := gocan.NewErrorFrameEvent(bus, ts)
		if err != nil {
			r.addDiagnostic(lineNum, "invalid CANFD ErrorFrame event: %v", err)
			return nil
		}
		return r.emitEvent(ev)
	}
	id, extended, err := parseID(r.radix, idTok)
	if err != nil {
		r.addDiagnostic(lineNum, "invalid CANFD identifier %q", string(idTok))
		return nil
	}

	// Optional symbolic name token (e.g. "-" or message name) precedes BRS/ESI.
	afterID, ok := tok.next()
	if !ok {
		r.addDiagnostic(lineNum, "truncated CANFD line: missing BRS")
		return nil
	}
	var brsTok []byte
	if isUnsignedDecimal(afterID) {
		brsTok = afterID
	} else {
		brsTok, ok = tok.next()
		if !ok {
			r.addDiagnostic(lineNum, "truncated CANFD line: missing BRS after symbol")
			return nil
		}
	}
	esiTok, ok := tok.next()
	if !ok {
		r.addDiagnostic(lineNum, "truncated CANFD line: missing ESI")
		return nil
	}
	brs, err := parseBitFlag(brsTok)
	if err != nil {
		r.addDiagnostic(lineNum, "invalid CANFD BRS flag %q", string(brsTok))
		return nil
	}
	esi, err := parseBitFlag(esiTok)
	if err != nil {
		r.addDiagnostic(lineNum, "invalid CANFD ESI flag %q", string(esiTok))
		return nil
	}

	dlcTok, ok := tok.next()
	if !ok {
		r.addDiagnostic(lineNum, "truncated CANFD line: missing DLC")
		return nil
	}
	dlc, err := parseDLC(dlcTok)
	if err != nil {
		r.addDiagnostic(lineNum, "invalid CANFD DLC %q", string(dlcTok))
		return nil
	}
	lenTok, ok := tok.next()
	if !ok {
		r.addDiagnostic(lineNum, "truncated CANFD line: missing data length")
		return nil
	}
	dataLen, err := parseUnsigned(lenTok, 10, gocan.MaxDataLength)
	if err != nil {
		r.addDiagnostic(lineNum, "invalid CANFD data length %q", string(lenTok))
		return nil
	}

	var dataBuf [gocan.MaxDataLength]byte
	for i := range int(dataLen) {
		bTok, ok := tok.next()
		if !ok {
			r.addDiagnostic(lineNum, "truncated CANFD payload (got %d of %d bytes)", i, dataLen)
			return nil
		}
		b, err := parseByte(r.radix, bTok)
		if err != nil {
			r.addDiagnostic(lineNum, "invalid CANFD payload byte %q", string(bTok))
			return nil
		}
		dataBuf[i] = b
	}

	// The CANFD record layout also carries classical CAN data and remote frames.
	// Trailing fields after payload: <MessageDuration> <MessageLength> <FlagsHex>.
	const (
		ascFlagRemoteFrame = 1 << 4
		ascFlagFDFrame     = 1 << 12
	)
	isFD := true
	isRemote := false
	if _, ok := tok.next(); ok {
		if _, ok := tok.next(); ok {
			if flagsTok, ok := tok.next(); ok {
				if rawFlags, err := parseUnsigned(flagsTok, 16, 0xFFFFFFFF); err == nil {
					isFD = rawFlags&ascFlagFDFrame != 0 || dataLen > 8
					isRemote = !isFD && rawFlags&ascFlagRemoteFrame != 0
				}
			}
		}
	}

	if isRemote {
		frame, err := gocan.NewRemoteFrame(id, dlc, extended)
		if err != nil {
			r.addDiagnostic(lineNum, "invalid CANFD-layout remote frame: %v", err)
			return nil
		}
		return r.emitFrame(gocan.FrameEvent{
			Bus:       bus,
			Timestamp: ts,
			Direction: dir,
			Frame:     frame,
		})
	}

	expectedLen, err := gocan.DLCToLength(dlc, isFD)
	if err != nil || int(dataLen) != expectedLen {
		r.addDiagnostic(lineNum, "CANFD data length %d does not match DLC %d", dataLen, dlc)
		return nil
	}

	var flags gocan.FrameFlags
	if extended {
		flags |= gocan.FrameExtended
	}
	if isFD {
		flags |= gocan.FrameFD
		if brs {
			flags |= gocan.FrameBitRateSwitch
		}
		if esi {
			flags |= gocan.FrameErrorStateIndicator
		}
	}
	frame := gocan.Frame{
		ID:    id,
		Data:  dataBuf,
		DLC:   dlc,
		Flags: flags,
	}
	return r.emitFrame(gocan.FrameEvent{
		Bus:       bus,
		Timestamp: ts,
		Direction: dir,
		Frame:     frame,
	})
}

func (r *ascReader) parseCANStatus(lineNum int, ts time.Time, tok *lineTokens) error {
	chTok, ok := tok.next()
	if !ok {
		return nil
	}
	rest := string(trimASCIIWhitespace(tok.rest()))
	status, ok := strings.CutPrefix(rest, "Status:")
	if !ok {
		return nil
	}
	status = strings.TrimSpace(status)
	bus, err := r.parseBus(lineNum, chTok)
	if err != nil {
		r.addDiagnostic(lineNum, "invalid CAN status channel %q", string(chTok))
		return nil
	}

	if strings.EqualFold(status, "receive queue overrun") {
		ev, err := gocan.NewReceiveOverrunEvent(bus, ts)
		if err != nil {
			r.addDiagnostic(lineNum, "invalid overrun event: %v", err)
			return nil
		}
		return r.emitEvent(ev)
	}

	chip, ok := strings.CutPrefix(status, "chip status ")
	if !ok {
		return nil
	}
	chip = strings.TrimSpace(chip)
	statePart := chip
	countsPart := ""
	if before, after, found := strings.Cut(chip, " - "); found {
		statePart = strings.TrimSpace(before)
		countsPart = strings.TrimSpace(after)
	}

	var ctrlState gocan.ControllerState
	switch strings.ToLower(statePart) {
	case "error active":
		ctrlState = gocan.ControllerActive
	case "error warning":
		ctrlState = gocan.ControllerWarning
	case "error passive":
		ctrlState = gocan.ControllerPassive
	case "bus off":
		ctrlState = gocan.ControllerBusOff
	default:
		r.addDiagnostic(lineNum, "unrecognized CAN chip status %q", statePart)
		return nil
	}

	var txErr, rxErr uint8
	var countsKnown bool
	if countsPart != "" {
		fields := strings.Fields(countsPart)
		var haveTx, haveRx bool
		for i := 0; i+1 < len(fields); i++ {
			switch fields[i] {
			case "TxErr:":
				v, err := strconv.ParseUint(fields[i+1], 10, 8)
				if err != nil {
					r.addDiagnostic(lineNum, "invalid TxErr count %q", fields[i+1])
					return nil
				}
				txErr = uint8(v)
				haveTx = true
				i++
			case "RxErr:":
				v, err := strconv.ParseUint(fields[i+1], 10, 8)
				if err != nil {
					r.addDiagnostic(lineNum, "invalid RxErr count %q", fields[i+1])
					return nil
				}
				rxErr = uint8(v)
				haveRx = true
				i++
			}
		}
		if haveTx && haveRx {
			countsKnown = true
		}
	}

	ev, err := gocan.NewControllerStateEvent(bus, ts, ctrlState, txErr, rxErr, countsKnown)
	if err != nil {
		r.addDiagnostic(lineNum, "invalid controller state event: %v", err)
		return nil
	}
	return r.emitEvent(ev)
}

func (r *ascReader) parseBaseLine(lineNum int, line []byte) error {
	fields := strings.Fields(string(line))
	if len(fields) < 4 || fields[0] != "base" || !strings.EqualFold(fields[2], "timestamps") {
		return fmt.Errorf("asc: line %d: invalid base directive %q", lineNum, string(line))
	}
	switch strings.ToLower(fields[1]) {
	case "hex":
		r.radix = 16
	case "dec":
		r.radix = 10
	default:
		return fmt.Errorf("asc: line %d: unsupported base %q", lineNum, fields[1])
	}
	switch strings.ToLower(fields[3]) {
	case "absolute":
		r.relative = false
	case "relative":
		r.relative = true
	default:
		return fmt.Errorf("asc: line %d: unsupported timestamp mode %q", lineNum, fields[3])
	}
	return nil
}

func (r *ascReader) parseBus(lineNum int, tok []byte) (gocan.BusID, error) {
	v, err := parseUnsigned(tok, 10, 0xFFFF)
	if err != nil {
		return 0, err
	}
	if v == 0 {
		if !r.mappedZeroBusOK {
			r.mappedZeroBusOK = true
			r.addDiagnostic(lineNum, "channel 0 mapped to bus 1")
		}
		return 1, nil
	}
	return gocan.BusID(v), nil
}

func parseDirection(tok []byte) gocan.Direction {
	switch {
	case equalFoldASCII(tok, "Rx"):
		return gocan.DirectionReceive
	case equalFoldASCII(tok, "Tx"), equalFoldASCII(tok, "TxRq"):
		return gocan.DirectionTransmit
	default:
		return 0
	}
}

func parseID(radix int, tok []byte) (uint32, bool, error) {
	if len(tok) == 0 {
		return 0, false, errors.New("empty ID")
	}
	extended := false
	if last := tok[len(tok)-1]; last == 'x' || last == 'X' {
		extended = true
		tok = tok[:len(tok)-1]
	}
	v, err := parseUnsigned(tok, radix, uint64(gocan.MaxExtendedID))
	if err != nil {
		return 0, false, err
	}
	if v > uint64(gocan.MaxStandardID) {
		extended = true
	}
	return uint32(v), extended, nil
}

// Vector writes DLC as one hex digit (so 64 bytes is 'f'); other tools write
// decimal 10..15. The two forms do not collide.
func parseDLC(tok []byte) (uint8, error) {
	radix := 10
	if len(tok) == 1 {
		radix = 16
	}
	v, err := parseUnsigned(tok, radix, 15)
	if err != nil {
		return 0, err
	}
	return uint8(v), nil
}

func parseBitFlag(tok []byte) (bool, error) {
	if len(tok) == 1 {
		if tok[0] == '0' {
			return false, nil
		}
		if tok[0] == '1' {
			return true, nil
		}
	}
	return false, errors.New("invalid bit flag")
}

func parseByte(radix int, tok []byte) (byte, error) {
	v, err := parseUnsigned(tok, radix, 0xFF)
	if err != nil {
		return 0, err
	}
	return byte(v), nil
}

var (
	errTimestampInvalid = errors.New("invalid timestamp")
	errTimestampRange   = errors.New("timestamp precision or range unsupported")
)

func parseDecimalSecondsNs(tok []byte) (int64, error) {
	if len(tok) == 0 {
		return 0, errTimestampInvalid
	}
	dot := bytes.IndexByte(tok, '.')
	secBytes := tok
	var fracBytes []byte
	if dot >= 0 {
		secBytes = tok[:dot]
		fracBytes = tok[dot+1:]
		if len(fracBytes) == 0 || bytes.IndexByte(fracBytes, '.') >= 0 {
			return 0, errTimestampInvalid
		}
	}
	if len(secBytes) == 0 || !isUnsignedDecimal(secBytes) {
		return 0, errTimestampInvalid
	}
	if len(fracBytes) > 0 && !isUnsignedDecimal(fracBytes) {
		return 0, errTimestampInvalid
	}
	if len(fracBytes) > 9 {
		return 0, fmt.Errorf("%w: fractional seconds exceed nanosecond precision", errTimestampRange)
	}
	const maxSeconds = (1<<63 - 1) / 1_000_000_000
	secs, err := parseUnsigned(secBytes, 10, maxSeconds)
	if err != nil {
		return 0, fmt.Errorf("%w: timestamp seconds overflow", errTimestampRange)
	}
	ns := int64(secs) * 1_000_000_000
	if len(fracBytes) > 0 {
		frac, err := parseUnsigned(fracBytes, 10, 999_999_999)
		if err != nil {
			return 0, errTimestampInvalid
		}
		scale := int64(1)
		for range 9 - len(fracBytes) {
			scale *= 10
		}
		next, ok := addInt64Checked(ns, int64(frac)*scale)
		if !ok {
			return 0, fmt.Errorf("%w: timestamp nanoseconds overflow", errTimestampRange)
		}
		ns = next
	}
	return ns, nil
}

func parseVectorDate(text string, loc *time.Location) (time.Time, error) {
	fields := strings.Fields(text)
	// Expected: <dow> <Mon> <DD> <HH:MM:SS[.frac]> [am|pm] <YYYY>
	if len(fields) < 5 {
		return time.Time{}, errors.New("too few date tokens")
	}
	month, ok := parseMonth(fields[1])
	if !ok {
		return time.Time{}, errors.New("invalid month")
	}
	day, err := strconv.Atoi(fields[2])
	if err != nil || day < 1 || day > 31 {
		return time.Time{}, errors.New("invalid day")
	}
	hour, minute, second, nsec, err := parseTimeOfDay(fields[3])
	if err != nil {
		return time.Time{}, err
	}
	yearIndex := 4
	if strings.EqualFold(fields[4], "am") || strings.EqualFold(fields[4], "pm") {
		if len(fields) < 6 {
			return time.Time{}, errors.New("missing year after meridiem")
		}
		isPM := strings.EqualFold(fields[4], "pm")
		if hour >= 1 && hour <= 12 {
			if hour == 12 {
				hour = 0
			}
			if isPM {
				hour += 12
			}
		}
		yearIndex = 5
	}
	year, err := strconv.Atoi(fields[yearIndex])
	if err != nil || year < 1678 || year > 2262 {
		return time.Time{}, errors.New("invalid year")
	}
	t := time.Date(year, month, day, hour, minute, second, nsec, loc)
	// Reject rolled-over calendar dates like Feb 30.
	if t.Year() != year || t.Month() != month || t.Day() != day {
		return time.Time{}, errors.New("invalid calendar date")
	}
	if !validUnixNano(t) {
		return time.Time{}, errors.New("date outside nanosecond Unix range")
	}
	return t, nil
}

func parseMonth(text string) (time.Month, bool) {
	switch strings.ToLower(text) {
	case "jan":
		return time.January, true
	case "feb":
		return time.February, true
	case "mar", "mrz", "mär":
		return time.March, true
	case "apr":
		return time.April, true
	case "may", "mai":
		return time.May, true
	case "jun":
		return time.June, true
	case "jul":
		return time.July, true
	case "aug":
		return time.August, true
	case "sep":
		return time.September, true
	case "oct", "okt":
		return time.October, true
	case "nov":
		return time.November, true
	case "dec", "dez":
		return time.December, true
	default:
		return 0, false
	}
}

func parseTimeOfDay(text string) (hour, minute, second, nsec int, err error) {
	parts := strings.Split(text, ":")
	if len(parts) != 3 {
		return 0, 0, 0, 0, errors.New("invalid time of day")
	}
	hour, err = strconv.Atoi(parts[0])
	if err != nil || hour < 0 || hour > 23 {
		return 0, 0, 0, 0, errors.New("invalid hour")
	}
	minute, err = strconv.Atoi(parts[1])
	if err != nil || minute < 0 || minute > 59 {
		return 0, 0, 0, 0, errors.New("invalid minute")
	}
	secPart := parts[2]
	var fracPart string
	if before, after, found := strings.Cut(secPart, "."); found {
		secPart = before
		fracPart = after
		if fracPart == "" || len(fracPart) > 9 {
			return 0, 0, 0, 0, errors.New("invalid fractional seconds")
		}
	}
	second, err = strconv.Atoi(secPart)
	if err != nil || second < 0 || second > 59 {
		return 0, 0, 0, 0, errors.New("invalid second")
	}
	if fracPart != "" {
		if !isUnsignedDecimal([]byte(fracPart)) {
			return 0, 0, 0, 0, errors.New("invalid fractional seconds")
		}
		frac, err := strconv.Atoi(fracPart)
		if err != nil {
			return 0, 0, 0, 0, errors.New("invalid fractional seconds")
		}
		scale := 1
		for range 9 - len(fracPart) {
			scale *= 10
		}
		nsec = frac * scale
	}
	return hour, minute, second, nsec, nil
}

func readBoundedLine(br *bufio.Reader, scratch *[]byte, maxBytes int) ([]byte, bool, error) {
	*scratch = (*scratch)[:0]
	for {
		chunk, err := br.ReadSlice('\n')
		if len(*scratch)+len(chunk) > maxBytes {
			return nil, false, fmt.Errorf("%w: line exceeds %d bytes", ErrLimitExceeded, maxBytes)
		}
		if err == nil {
			if len(*scratch) == 0 {
				return chunk[:len(chunk)-1], false, nil
			}
			*scratch = append(*scratch, chunk[:len(chunk)-1]...)
			return *scratch, false, nil
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			*scratch = append(*scratch, chunk...)
			continue
		}
		if errors.Is(err, io.EOF) {
			if len(*scratch) == 0 {
				return chunk, true, nil
			}
			*scratch = append(*scratch, chunk...)
			return *scratch, true, nil
		}
		return nil, false, err
	}
}

type lineTokens struct {
	line []byte
	pos  int
}

func (t *lineTokens) init(line []byte) {
	t.line = line
	t.pos = 0
}

func (t *lineTokens) next() ([]byte, bool) {
	n := len(t.line)
	i := t.pos
	for i < n && isASCIIWhitespace(t.line[i]) {
		i++
	}
	if i == n {
		t.pos = i
		return nil, false
	}
	start := i
	for i < n && !isASCIIWhitespace(t.line[i]) {
		i++
	}
	t.pos = i
	return t.line[start:i], true
}

func (t *lineTokens) rest() []byte {
	i := t.pos
	for i < len(t.line) && isASCIIWhitespace(t.line[i]) {
		i++
	}
	return t.line[i:]
}

func isASCIIWhitespace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\r'
}

func trimASCIIWhitespace(b []byte) []byte {
	start := 0
	for start < len(b) && isASCIIWhitespace(b[start]) {
		start++
	}
	end := len(b)
	for end > start && isASCIIWhitespace(b[end-1]) {
		end--
	}
	return b[start:end]
}

func isUnsignedDecimal(b []byte) bool {
	if len(b) == 0 {
		return false
	}
	for _, c := range b {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

func parseUnsigned(b []byte, radix int, maxValue uint64) (uint64, error) {
	if len(b) == 0 {
		return 0, errors.New("empty number")
	}
	var value uint64
	r := uint64(radix)
	for _, c := range b {
		var digit uint64
		switch {
		case c >= '0' && c <= '9':
			digit = uint64(c - '0')
		case c >= 'a' && c <= 'f':
			digit = uint64(c-'a') + 10
		case c >= 'A' && c <= 'F':
			digit = uint64(c-'A') + 10
		default:
			return 0, errors.New("invalid digit")
		}
		if digit >= r {
			return 0, errors.New("digit out of radix")
		}
		if value > (maxValue-digit)/r {
			return 0, errors.New("integer overflow")
		}
		value = value*r + digit
	}
	return value, nil
}

func hasPrefixASCII(b []byte, prefix string) bool {
	return len(b) >= len(prefix) && string(b[:len(prefix)]) == prefix
}

func stripPrefixASCII(b []byte, prefix string) ([]byte, bool) {
	if hasPrefixASCII(b, prefix) {
		return b[len(prefix):], true
	}
	return nil, false
}

func hasPrefixFoldASCII(b []byte, prefix string) bool {
	if len(b) < len(prefix) {
		return false
	}
	return equalFoldASCII(b[:len(prefix)], prefix)
}

func stripPrefixFoldASCII(b []byte, prefix string) ([]byte, bool) {
	if hasPrefixFoldASCII(b, prefix) {
		return b[len(prefix):], true
	}
	return nil, false
}

func equalFoldASCII(b []byte, s string) bool {
	if len(b) != len(s) {
		return false
	}
	for i := range len(b) {
		a := b[i]
		c := s[i]
		if a == c {
			continue
		}
		if a >= 'A' && a <= 'Z' {
			a += 'a' - 'A'
		}
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if a != c {
			return false
		}
	}
	return true
}

func addInt64Checked(a, b int64) (int64, bool) {
	if b > 0 && a > (1<<63-1)-b {
		return 0, false
	}
	if b < 0 && a < (-1<<63)-b {
		return 0, false
	}
	return a + b, true
}

func addTimeOffset(base time.Time, offsetNs int64) (time.Time, bool) {
	ns, ok := addInt64Checked(base.UnixNano(), offsetNs)
	if !ok {
		return time.Time{}, false
	}
	return time.Unix(0, ns).UTC(), true
}

func validUnixNano(t time.Time) bool {
	return !t.IsZero() && time.Unix(0, t.UnixNano()).Equal(t)
}
