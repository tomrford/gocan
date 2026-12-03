package dbc

import (
	"errors"
	"fmt"
	"math"

	"github.com/tomrford/gocan"
	"github.com/tomrford/gocan/internal/scalar"
)

// ErrAmbiguousDirection indicates that a message appears in both receive and
// transmit directions on the requested bus and no DirectionFilter was specified.
var ErrAmbiguousDirection = errors.New("dbc: ambiguous frame direction")

// DirectionFilter selects which frame directions DecodeSeries includes.
type DirectionFilter uint8

const (
	// DirectionAuto selects the sole direction present for the message on the
	// bus, or returns ErrAmbiguousDirection if both receive and transmit exist.
	DirectionAuto DirectionFilter = iota
	// DirectionReceive includes only received frames.
	DirectionReceive
	// DirectionTransmit includes only transmitted frames.
	DirectionTransmit
	// DirectionBoth includes received and transmitted frames in capture order.
	DirectionBoth
)

// SeriesOptions configures Capture signal series extraction.
type SeriesOptions struct {
	// Bus selects the logical CAN bus in the capture (required, non-zero).
	Bus gocan.BusID
	// Direction selects which frame directions to decode. Zero (DirectionAuto)
	// uses the sole direction present on Bus, or fails with
	// ErrAmbiguousDirection if both directions exist.
	Direction DirectionFilter
}

// SignalSeries holds dense decoded numeric samples for one DBC signal.
// Times stores Unix nanoseconds in capture order; Values stores physical
// float64 values. Inactive multiplexed frames and incompatible or truncated
// frames are omitted rather than padded with NaN, so len(Times) == len(Values).
type SignalSeries struct {
	Name   string
	Times  []int64
	Values []float64
}

type compiledMuxCheck struct {
	selector Signal
	minBytes int
	ranges   []MultiplexRange
}

// SignalDecoder is a pre-compiled numeric decoder for one signal of a Message.
// It avoids per-frame map lookups, any boxing, and error allocations for
// inactive multiplexed frames, and always produces physical float64 values
// even when the signal declares VAL_ value descriptions.
type SignalDecoder struct {
	message   *Message
	signal    Signal
	minBytes  int
	muxChecks []compiledMuxCheck
	labels    map[int64]string
}

// SignalDecoder compiles a reusable numeric decoder for the named signal.
func (message *Message) SignalDecoder(name string) (*SignalDecoder, error) {
	codec, err := message.usableCodec()
	if err != nil {
		return nil, err
	}
	index, ok := codec.signalsByName[name]
	if !ok {
		return nil, fmt.Errorf("%w: message %q has no signal %q", ErrUnknownSignal, message.Name, name)
	}
	return compileSignalDecoder(message, codec, index), nil
}

func compileSignalDecoder(message *Message, codec *messageCodec, index int) *SignalDecoder {
	sig := message.Signals[index]
	var checks []compiledMuxCheck
	// Walk from the signal up to the root multiplexor, then reverse so checks
	// evaluate root-to-leaf.
	for cur := index; message.Signals[cur].Multiplex != nil; {
		cond := message.Signals[cur].Multiplex
		selIdx := codec.signalsByName[cond.Selector]
		selSig := message.Signals[selIdx]
		checks = append(checks, compiledMuxCheck{
			selector: selSig,
			minBytes: signalMinBytes(selSig),
			ranges:   cond.Ranges,
		})
		cur = selIdx
	}
	for i, j := 0, len(checks)-1; i < j; i, j = i+1, j-1 {
		checks[i], checks[j] = checks[j], checks[i]
	}

	var labels map[int64]string
	if len(sig.Values) > 0 {
		labels = make(map[int64]string, len(sig.Values))
		for _, v := range sig.Values {
			labels[v.Value] = v.Label
		}
	}

	return &SignalDecoder{
		message:   message,
		signal:    sig,
		minBytes:  signalMinBytes(sig),
		muxChecks: checks,
		labels:    labels,
	}
}

// Signal returns the DBC signal definition compiled into this decoder.
func (d *SignalDecoder) Signal() Signal {
	return d.signal
}

// Label returns the declared VAL_ description for raw integer value raw, if any.
func (d *SignalDecoder) Label(raw int64) (string, bool) {
	label, ok := d.labels[raw]
	return label, ok
}

// DecodePayload decodes the signal's numeric physical value from payload.
// When the signal is excluded by the frame's multiplexing path, DecodePayload
// returns (0, false, nil) without allocating an error. A payload too short to
// hold a required multiplexor or the active signal returns ErrFrameMismatch.
func (d *SignalDecoder) DecodePayload(payload []byte) (value float64, active bool, err error) {
	if uint64(len(payload)) > uint64(d.message.Length) {
		return 0, false, fmt.Errorf("%w: message %q payload length %d exceeds declared length %d", ErrFrameMismatch, d.message.Name, len(payload), d.message.Length)
	}
	for i := range d.muxChecks {
		check := &d.muxChecks[i]
		if len(payload) < check.minBytes {
			return 0, false, fmt.Errorf("%w: multiplexor %q is not present in the %d-byte payload", ErrFrameMismatch, check.selector.Name, len(payload))
		}
		if !rangesContain(check.ranges, readSignalBits(payload, check.selector)) {
			return 0, false, nil
		}
	}
	if len(payload) < d.minBytes {
		return 0, false, fmt.Errorf("%w: signal %q is not present in the %d-byte payload", ErrFrameMismatch, d.signal.Name, len(payload))
	}
	return decodeNumericSignal(d.signal, readSignalBits(payload, d.signal)), true, nil
}

// DecodeFrame validates frame against the message's identity and format rules
// and decodes the signal's numeric physical value. Inactive multiplexed frames
// return (0, false, nil).
func (d *SignalDecoder) DecodeFrame(frame gocan.Frame) (value float64, active bool, err error) {
	if err := frame.Validate(); err != nil {
		return 0, false, err
	}
	if d.message.Format == FrameFormatJ1939 && d.message.Length > 8 {
		return 0, false, fmt.Errorf("%w: J1939 message %q length %d requires transport reassembly", ErrUnsupportedMessage, d.message.Name, d.message.Length)
	}
	if d.message.Length > gocan.MaxDataLength {
		return 0, false, fmt.Errorf("%w: message %q length %d exceeds one CAN FD frame", ErrUnsupportedMessage, d.message.Name, d.message.Length)
	}
	if frame.Flags.Has(gocan.FrameRemote) {
		return 0, false, fmt.Errorf("%w: message %q cannot decode a remote frame", ErrFrameMismatch, d.message.Name)
	}
	if !frameMatchesMessageID(frame, d.message) {
		return 0, false, fmt.Errorf("%w: frame %#x does not match message %q", ErrFrameMismatch, frame.ID, d.message.Name)
	}
	if !frameFormatCompatible(frame, d.message) {
		return 0, false, fmt.Errorf("%w: frame format or length does not match message %q", ErrFrameMismatch, d.message.Name)
	}
	payloadLen := frame.DataLength()
	if payloadLen > int(d.message.Length) {
		payloadLen = int(d.message.Length)
	}
	return d.DecodePayload(frame.Data[:payloadLen])
}

// decodeSeriesPayload is the allocation-free hot path used by DecodeSeries.
func (d *SignalDecoder) decodeSeriesPayload(payload []byte) (value float64, ok bool) {
	for i := range d.muxChecks {
		check := &d.muxChecks[i]
		if len(payload) < check.minBytes {
			return 0, false
		}
		if !rangesContain(check.ranges, readSignalBits(payload, check.selector)) {
			return 0, false
		}
	}
	if len(payload) < d.minBytes {
		return 0, false
	}
	return decodeNumericSignal(d.signal, readSignalBits(payload, d.signal)), true
}

// DecodeSeries decodes one or more named signals from capture over r in a
// single pass, returning one dense SignalSeries per requested signal (in the
// order of names) and the advanced cursor for incremental reads.
//
// If names is empty, every signal declared by message is decoded in declaration
// order.
//
// Inactive multiplexed frames and frames whose format or length cannot carry
// the signal are omitted rather than padded with NaN, so every SignalSeries has
// len(Times) == len(Values).
//
// For standard and extended messages, DecodeSeries reads matching FrameKey
// series directly. For single-frame J1939 messages (length <= 8), it matches
// every extended frame on opts.Bus sharing the message's canonical PGN.
func (message *Message) DecodeSeries(
	capture *gocan.Capture,
	r gocan.Range,
	opts SeriesOptions,
	names ...string,
) ([]SignalSeries, gocan.Cursor, error) {
	if capture == nil {
		return nil, gocan.Cursor{}, errors.New("dbc: capture is nil")
	}
	if opts.Bus == 0 {
		return nil, gocan.Cursor{}, errors.New("dbc: series options require a non-zero bus")
	}
	if opts.Direction > DirectionBoth {
		return nil, gocan.Cursor{}, fmt.Errorf("dbc: invalid direction filter %d", opts.Direction)
	}
	codec, err := message.usableCodec()
	if err != nil {
		return nil, gocan.Cursor{}, err
	}
	if message.Format == FrameFormatJ1939 && message.Length > 8 {
		return nil, gocan.Cursor{}, fmt.Errorf("%w: J1939 message %q length %d requires transport reassembly", ErrUnsupportedMessage, message.Name, message.Length)
	}
	if message.Length > gocan.MaxDataLength {
		return nil, gocan.Cursor{}, fmt.Errorf("%w: message %q length %d exceeds one CAN FD frame", ErrUnsupportedMessage, message.Name, message.Length)
	}

	if len(names) == 0 {
		names = make([]string, len(message.Signals))
		for i := range message.Signals {
			names[i] = message.Signals[i].Name
		}
	}

	decoders := make([]*SignalDecoder, len(names))
	series := make([]SignalSeries, len(names))
	for i, name := range names {
		idx, ok := codec.signalsByName[name]
		if !ok {
			return nil, gocan.Cursor{}, fmt.Errorf("%w: message %q has no signal %q", ErrUnknownSignal, message.Name, name)
		}
		decoders[i] = compileSignalDecoder(message, codec, idx)
		series[i].Name = name
	}

	decodeEvent := func(ev gocan.FrameEvent) {
		if ev.Frame.Flags.Has(gocan.FrameRemote) || !frameFormatCompatible(ev.Frame, message) {
			return
		}
		payloadLen := ev.Frame.DataLength()
		if payloadLen > int(message.Length) {
			payloadLen = int(message.Length)
		}
		payload := ev.Frame.Data[:payloadLen]
		ts := ev.Timestamp.UnixNano()
		for i, dec := range decoders {
			if val, ok := dec.decodeSeriesPayload(payload); ok {
				series[i].Times = append(series[i].Times, ts)
				series[i].Values = append(series[i].Values, val)
			}
		}
	}

	if message.Format == FrameFormatJ1939 {
		return decodeJ1939Series(message, capture, r, opts, series, decodeEvent)
	}

	// Standard / extended non-J1939 message.
	dir := opts.Direction
	if dir == DirectionAuto {
		rxKey := gocan.FrameKey{Bus: opts.Bus, ID: message.ID, Extended: message.Extended, Direction: gocan.DirectionReceive}
		txKey := gocan.FrameKey{Bus: opts.Bus, ID: message.ID, Extended: message.Extended, Direction: gocan.DirectionTransmit}
		var hasRx, hasTx bool
		for _, k := range capture.Keys() {
			if k == rxKey {
				hasRx = true
			} else if k == txKey {
				hasTx = true
			}
		}
		switch {
		case hasRx && hasTx:
			return nil, gocan.Cursor{}, fmt.Errorf("%w: message %q (%#x) has both Rx and Tx frames on bus %d", ErrAmbiguousDirection, message.Name, message.ID, opts.Bus)
		case hasTx:
			dir = DirectionTransmit
		case hasRx:
			dir = DirectionReceive
		default:
			// Neither direction has been seen yet; use atomic Frames(r) so any
			// concurrently appended Rx or Tx frame in r is never skipped.
			seq, next, err := capture.Frames(r)
			if err != nil {
				return nil, next, err
			}
			var sawRx, sawTx bool
			for ev := range seq {
				if ev.Bus != opts.Bus || ev.Frame.ID != message.ID || ev.Frame.Flags.Has(gocan.FrameExtended) != message.Extended {
					continue
				}
				if ev.Direction == gocan.DirectionReceive {
					sawRx = true
				} else if ev.Direction == gocan.DirectionTransmit {
					sawTx = true
				}
				if sawRx && sawTx {
					return nil, gocan.Cursor{}, fmt.Errorf("%w: message %q (%#x) has both Rx and Tx frames on bus %d", ErrAmbiguousDirection, message.Name, message.ID, opts.Bus)
				}
				decodeEvent(ev)
			}
			return series, next, nil
		}
	}

	if dir == DirectionBoth {
		seq, next, err := capture.Frames(r)
		if err != nil {
			return nil, next, err
		}
		for ev := range seq {
			if ev.Bus == opts.Bus && ev.Frame.ID == message.ID && ev.Frame.Flags.Has(gocan.FrameExtended) == message.Extended {
				decodeEvent(ev)
			}
		}
		return series, next, nil
	}

	gocanDir := gocan.DirectionReceive
	if dir == DirectionTransmit {
		gocanDir = gocan.DirectionTransmit
	}
	key := gocan.FrameKey{
		Bus:       opts.Bus,
		ID:        message.ID,
		Extended:  message.Extended,
		Direction: gocanDir,
	}
	seq, next, err := capture.Series(key, r)
	if err != nil {
		return nil, next, err
	}
	if opts.Direction == DirectionAuto {
		otherDir := gocan.DirectionTransmit
		if gocanDir == gocan.DirectionTransmit {
			otherDir = gocan.DirectionReceive
		}
		otherKey := gocan.FrameKey{Bus: opts.Bus, ID: message.ID, Extended: message.Extended, Direction: otherDir}
		var postHasKey, postHasOther bool
		for _, k := range capture.Keys() {
			if k == key {
				postHasKey = true
			} else if k == otherKey {
				postHasOther = true
			}
		}
		if postHasOther {
			if postHasKey || r != (gocan.Range{}) {
				return nil, gocan.Cursor{}, fmt.Errorf("%w: message %q (%#x) has both Rx and Tx frames on bus %d", ErrAmbiguousDirection, message.Name, message.ID, opts.Bus)
			}
			// Clear() replaced the capture between Keys() and Series(Range{});
			// fall back to a single atomic Frames(Range{}) snapshot.
			return decodeNonJ1939AutoAtomic(message, capture, r, opts, series, decodeEvent)
		}
	}
	for ev := range seq {
		decodeEvent(ev)
	}
	return series, next, nil
}

func decodeNonJ1939AutoAtomic(
	message *Message,
	capture *gocan.Capture,
	r gocan.Range,
	opts SeriesOptions,
	series []SignalSeries,
	decodeEvent func(gocan.FrameEvent),
) ([]SignalSeries, gocan.Cursor, error) {
	seq, next, err := capture.Frames(r)
	if err != nil {
		return nil, next, err
	}
	var sawRx, sawTx bool
	for ev := range seq {
		if ev.Bus != opts.Bus || ev.Frame.ID != message.ID || ev.Frame.Flags.Has(gocan.FrameExtended) != message.Extended {
			continue
		}
		if ev.Direction == gocan.DirectionReceive {
			sawRx = true
		} else if ev.Direction == gocan.DirectionTransmit {
			sawTx = true
		}
		if sawRx && sawTx {
			return nil, gocan.Cursor{}, fmt.Errorf("%w: message %q (%#x) has both Rx and Tx frames on bus %d", ErrAmbiguousDirection, message.Name, message.ID, opts.Bus)
		}
		decodeEvent(ev)
	}
	return series, next, nil
}

func decodeJ1939Series(
	message *Message,
	capture *gocan.Capture,
	r gocan.Range,
	opts SeriesOptions,
	series []SignalSeries,
	decodeEvent func(gocan.FrameEvent),
) ([]SignalSeries, gocan.Cursor, error) {
	targetPGN := pgnOf(message.ID)
	dir := opts.Direction

	var matchingKeys []gocan.FrameKey
	var hasRx, hasTx bool
	for _, k := range capture.Keys() {
		if k.Bus != opts.Bus || !k.Extended || pgnOf(k.ID) != targetPGN {
			continue
		}
		if k.Direction == gocan.DirectionReceive {
			hasRx = true
		} else if k.Direction == gocan.DirectionTransmit {
			hasTx = true
		}
		if dir == DirectionAuto || dir == DirectionBoth ||
			(dir == DirectionReceive && k.Direction == gocan.DirectionReceive) ||
			(dir == DirectionTransmit && k.Direction == gocan.DirectionTransmit) {
			matchingKeys = append(matchingKeys, k)
		}
	}

	if dir == DirectionAuto {
		if hasRx && hasTx {
			return nil, gocan.Cursor{}, fmt.Errorf("%w: J1939 message %q (PGN %#x) has both Rx and Tx frames on bus %d", ErrAmbiguousDirection, message.Name, targetPGN, opts.Bus)
		}
		if hasTx {
			dir = DirectionTransmit
		} else {
			dir = DirectionReceive
		}
	}

	// Fast path when one concrete CAN ID carries this PGN on the bus; re-check
	// Keys after taking the snapshot so a concurrently arriving second source or
	// direction falls back cleanly to an atomic Frames(r) pass.
	if len(matchingKeys) == 1 && dir != DirectionBoth {
		seq, next, err := capture.Series(matchingKeys[0], r)
		if err != nil {
			return nil, next, err
		}
		stillSingle := true
		var postHasOrig, postHasOtherDir bool
		for _, k := range capture.Keys() {
			if k.Bus != opts.Bus || !k.Extended || pgnOf(k.ID) != targetPGN {
				continue
			}
			if k == matchingKeys[0] {
				postHasOrig = true
				continue
			}
			if opts.Direction == DirectionAuto && k.Direction != matchingKeys[0].Direction {
				postHasOtherDir = true
			}
			if opts.Direction == DirectionAuto ||
				(dir == DirectionReceive && k.Direction == gocan.DirectionReceive) ||
				(dir == DirectionTransmit && k.Direction == gocan.DirectionTransmit) {
				stillSingle = false
			}
		}
		if postHasOtherDir && (postHasOrig || r != (gocan.Range{})) {
			return nil, gocan.Cursor{}, fmt.Errorf("%w: J1939 message %q (PGN %#x) has both Rx and Tx frames on bus %d", ErrAmbiguousDirection, message.Name, targetPGN, opts.Bus)
		}
		if stillSingle {
			for ev := range seq {
				decodeEvent(ev)
			}
			return series, next, nil
		}
	}

	// Atomic fallback: resolve direction (if DirectionAuto) from the same
	// Capture snapshot as the ranged read. When r == Range{}, Frames(r) visits
	// all retained records so prior Keys() state is not needed (avoiding false
	// ambiguity across Capture.Clear); when r carries a non-zero cursor, Clear
	// fails Frames(r) with ErrCursorOutOfRange so hasRx/hasTx share the same
	// generation.
	seq, next, err := capture.Frames(r)
	if err != nil {
		return nil, next, err
	}
	var sawRx, sawTx bool
	if r != (gocan.Range{}) {
		sawRx, sawTx = hasRx, hasTx
	}
	for ev := range seq {
		if ev.Bus != opts.Bus || !ev.Frame.Flags.Has(gocan.FrameExtended) || pgnOf(ev.Frame.ID) != targetPGN {
			continue
		}
		if opts.Direction == DirectionAuto {
			if ev.Direction == gocan.DirectionReceive {
				sawRx = true
			} else if ev.Direction == gocan.DirectionTransmit {
				sawTx = true
			}
			if sawRx && sawTx {
				return nil, gocan.Cursor{}, fmt.Errorf("%w: J1939 message %q (PGN %#x) has both Rx and Tx frames on bus %d", ErrAmbiguousDirection, message.Name, targetPGN, opts.Bus)
			}
		} else {
			if dir == DirectionReceive && ev.Direction != gocan.DirectionReceive {
				continue
			}
			if dir == DirectionTransmit && ev.Direction != gocan.DirectionTransmit {
				continue
			}
		}
		decodeEvent(ev)
	}
	return series, next, nil
}

func frameMatchesMessageID(frame gocan.Frame, message *Message) bool {
	if message.Format == FrameFormatJ1939 {
		return frame.Flags.Has(gocan.FrameExtended) && pgnOf(frame.ID) == pgnOf(message.ID)
	}
	return frame.ID == message.ID && frame.Flags.Has(gocan.FrameExtended) == message.Extended
}

func frameFormatCompatible(frame gocan.Frame, message *Message) bool {
	if message.Format == FrameFormatJ1939 {
		return !frame.Flags.Has(gocan.FrameFD) && message.Length <= 8
	}
	msgFD := message.Format == FrameFormatStandardCANFD || message.Format == FrameFormatExtendedCANFD
	frameFD := frame.Flags.Has(gocan.FrameFD)
	if message.formatExplicit && frameFD != msgFD {
		return false
	}
	if frameFD {
		return frame.DataLength() == legalFDLength(int(message.Length))
	}
	if message.Length > 8 {
		return false
	}
	return true
}

func decodeNumericSignal(signal Signal, raw uint64) float64 {
	switch signal.ValueType {
	case ValueTypeFloat32:
		return float64(math.Float32frombits(uint32(raw)))*signal.Factor + signal.Offset
	case ValueTypeFloat64:
		return math.Float64frombits(raw)*signal.Factor + signal.Offset
	default:
		if signal.Signed {
			return float64(scalar.DecodeSigned(signal.BitLength, raw))*signal.Factor + signal.Offset
		}
		return float64(raw)*signal.Factor + signal.Offset
	}
}

func signalMinBytes(signal Signal) int {
	if signal.BitLength == 0 {
		return 0
	}
	var maxBit uint32
	visitSignalBits(signal, func(bit uint32) {
		if bit > maxBit {
			maxBit = bit
		}
	})
	return int(maxBit/8) + 1
}
