package dbc

import (
	"errors"
	"fmt"
	"math"

	"github.com/tomrford/gocan"
	"github.com/tomrford/gocan/internal/scalar"
)

// SeriesOptions configures Capture signal series extraction.
type SeriesOptions struct {
	// Bus selects the logical CAN bus in the capture (required, non-zero).
	Bus gocan.BusID
	// Direction restricts decoding to one frame direction (DirectionReceive or
	// DirectionTransmit). Zero includes both directions in capture order.
	Direction gocan.Direction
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
	if err := codec.numericSignalErr(message, index); err != nil {
		return nil, err
	}
	return compileSignalDecoder(message, codec, index), nil
}

// numericSignalErr returns an error wrapping ErrUnsupportedSignal when the
// signal at index has no numeric decoding.
func (codec *messageCodec) numericSignalErr(message *Message, index int) error {
	if err := codec.signalErr(message, index); err != nil {
		return err
	}
	if isByteArray(message.Signals[index]) {
		return fmt.Errorf("%w: message %q signal %q is a byte array, not a number", ErrUnsupportedSignal, message.Name, message.Signals[index].Name)
	}
	return nil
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
// (using the same contract as Message.Decode) and decodes the signal's numeric
// physical value. Inactive multiplexed frames return (0, false, nil).
func (d *SignalDecoder) DecodeFrame(frame gocan.Frame) (value float64, active bool, err error) {
	if err := d.message.validateFrame(frame); err != nil {
		return 0, false, err
	}
	return d.DecodePayload(frame.Data[:d.message.Length])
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
// If names is empty, every numeric signal declared by message is decoded in
// declaration order; byte-array signals wider than 64 bits and signals the
// codec cannot represent are left out. Naming one returns an error wrapping
// ErrUnsupportedSignal.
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
	if opts.Direction != 0 && opts.Direction != gocan.DirectionReceive && opts.Direction != gocan.DirectionTransmit {
		return nil, gocan.Cursor{}, fmt.Errorf("dbc: invalid direction %v", opts.Direction)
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
		names = make([]string, 0, len(message.Signals))
		for i := range message.Signals {
			if codec.numericSignalErr(message, i) == nil {
				names = append(names, message.Signals[i].Name)
			}
		}
	}

	decoders := make([]*SignalDecoder, len(names))
	series := make([]SignalSeries, len(names))
	for i, name := range names {
		idx, ok := codec.signalsByName[name]
		if !ok {
			return nil, gocan.Cursor{}, fmt.Errorf("%w: message %q has no signal %q", ErrUnknownSignal, message.Name, name)
		}
		if err := codec.numericSignalErr(message, idx); err != nil {
			return nil, gocan.Cursor{}, err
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
		seq, next, err := capture.Frames(r)
		if err != nil {
			return nil, next, err
		}
		targetPGN := pgnOf(message.ID)
		for ev := range seq {
			if ev.Bus != opts.Bus || !ev.Frame.Flags.Has(gocan.FrameExtended) || pgnOf(ev.Frame.ID) != targetPGN {
				continue
			}
			if opts.Direction != 0 && ev.Direction != opts.Direction {
				continue
			}
			decodeEvent(ev)
		}
		return series, next, nil
	}

	if opts.Direction == 0 {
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

	key := gocan.FrameKey{
		Bus:       opts.Bus,
		ID:        message.ID,
		Extended:  message.Extended,
		Direction: opts.Direction,
	}
	seq, next, err := capture.Series(key, r)
	if err != nil {
		return nil, next, err
	}
	for ev := range seq {
		decodeEvent(ev)
	}
	return series, next, nil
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
	visitSignalBits(signal, func(bit, _ uint32) {
		if bit > maxBit {
			maxBit = bit
		}
	})
	return int(maxBit/8) + 1
}
