package dbc

import (
	"errors"
	"fmt"
	"math"
	"reflect"

	"github.com/tomrford/gocan"
	"github.com/tomrford/gocan/internal/scalar"
)

var (
	// ErrInactiveSignal means the selected multiplexing path excludes the
	// signal from this frame. It is an expected absence, not a
	// malformed-payload error.
	ErrInactiveSignal = errors.New("dbc: inactive signal")
	// ErrUnknownSignal means a signal name is not declared by the message.
	ErrUnknownSignal = errors.New("dbc: unknown signal")
	// ErrMissingValue means an encode or patch omitted a signal that is active
	// on the selected multiplexing path, or a multiplexor needed to select it.
	ErrMissingValue = errors.New("dbc: missing value")
	// ErrInvalidValue means a supplied value cannot be encoded for its signal:
	// it has an unsupported type, is outside the declared physical range, does
	// not fit the raw width, or names an unknown value description.
	ErrInvalidValue = errors.New("dbc: invalid value")
	// ErrFrameMismatch means a frame or payload does not match the message's
	// identifier, frame format or length, or is too short to carry a requested
	// signal or the multiplexors that select it. A frame that is itself invalid
	// returns an error wrapping gocan.ErrInvalidFrame instead.
	ErrFrameMismatch = errors.New("dbc: frame does not match message")
	// ErrUnsupportedMessage means the codec cannot perform the operation on
	// this message definition, such as a message not obtained from Parse, a
	// multiplexor wider than 64 bits, a frame operation on a message longer
	// than one frame, or an encode on a message whose definition cannot be
	// written consistently.
	ErrUnsupportedMessage = errors.New("dbc: unsupported message")
	// ErrUnsupportedSignal means the codec cannot perform the operation on one
	// signal, such as a signal wider than 64 bits that is signed, scaled or
	// labelled, or a numeric decode of a byte-array signal. Other signals of
	// the message remain usable; an encode fails only when the signal is
	// active on the selected multiplexing path.
	ErrUnsupportedSignal = errors.New("dbc: unsupported signal")
	// ErrUnrepresentable means Write or Edit cannot express part of the model as
	// DBC text, such as an out-of-range identifier, an invalid name or string, or
	// a character the original encoding cannot represent.
	ErrUnrepresentable = errors.New("dbc: not representable as DBC")
)

type messageCodec struct {
	// signals is the first element of the signal storage the codec compiled.
	signals       *Signal
	signalsByName map[string]int
	constraints   []map[int][]MultiplexRange
	selectors     []bool
	choices       [][]scalar.Choice
	// signalErrs records why the codec cannot represent a signal, without
	// disabling the rest of the message.
	signalErrs []error
	err        error
	writeErr   error
}

// MessageByName returns the message with name.
func (db *Database) MessageByName(name string) (*Message, bool) {
	if db == nil {
		return nil, false
	}
	if db.messagesByName != nil {
		index, ok := db.messagesByName[name]
		if !ok {
			return nil, false
		}
		if index < len(db.Messages) && db.Messages[index].Name == name {
			return &db.Messages[index], true
		}
	}
	for index := range db.Messages {
		if db.Messages[index].Name == name {
			return &db.Messages[index], true
		}
	}
	return nil, false
}

// MessageByID returns the message with arbitration identifier id,
// which is 11-bit unless extended is set. The extended flag is part of the
// identity, so an extended message never answers a standard lookup of the same
// numeric identifier.
//
// A J1939 message matches only its declared identifier, including priority and
// source, so a frame from another source misses here even though Decode accepts
// it. Use MessagesByPGN to match J1939 traffic by parameter group.
func (db *Database) MessageByID(id uint32, extended bool) (*Message, bool) {
	if db == nil {
		return nil, false
	}
	if db.messagesByID != nil {
		index, ok := db.messagesByID[messageID{id: id, extended: extended}]
		if !ok {
			return nil, false
		}
		if index < len(db.Messages) && db.Messages[index].ID == id && db.Messages[index].Extended == extended {
			return &db.Messages[index], true
		}
	}
	for index := range db.Messages {
		if db.Messages[index].ID == id && db.Messages[index].Extended == extended {
			return &db.Messages[index], true
		}
	}
	return nil, false
}

// MessagesByPGN returns the J1939 messages with the canonical 18-bit
// parameter group number pgn, as j1939.Header.PGN reports it, in declaration
// order. More than one message may deliberately describe the same PGN.
// Callers must resolve multiple matches from their device/database context;
// this lookup does not pick a definition based on source or destination.
func (db *Database) MessagesByPGN(pgn uint32) []*Message {
	if db == nil {
		return nil
	}
	if db.messagesByPGN != nil {
		indexes := db.messagesByPGN[pgn]
		if len(indexes) == 0 {
			return nil
		}
		messages := make([]*Message, 0, len(indexes))
		for _, index := range indexes {
			if index < len(db.Messages) && db.Messages[index].Format == FrameFormatJ1939 && pgnOf(db.Messages[index].ID) == pgn {
				messages = append(messages, &db.Messages[index])
			}
		}
		if len(messages) == 0 {
			return nil
		}
		return messages
	}
	var messages []*Message
	for index := range db.Messages {
		if db.Messages[index].Format == FrameFormatJ1939 && pgnOf(db.Messages[index].ID) == pgn {
			messages = append(messages, &db.Messages[index])
		}
	}
	return messages
}

// SignalByName returns the resolved signal with name.
func (message *Message) SignalByName(name string) (*Signal, bool) {
	if message == nil {
		return nil, false
	}
	// The index describes only the signal storage Parse resolved, so copies,
	// such as those an Edit callback changes, scan. A miss also scans, which
	// keeps a signal renamed in place findable.
	if codec := message.codec; codec != nil && codec.indexes(message.Signals) {
		if index, ok := codec.signalsByName[name]; ok && message.Signals[index].Name == name {
			return &message.Signals[index], true
		}
	}
	for index := range message.Signals {
		if message.Signals[index].Name == name {
			return &message.Signals[index], true
		}
	}
	return nil, false
}

// Encode constructs a complete raw frame from the values of every signal
// active on the selected multiplexing path. A scaled physical value is
// quantized to the nearest raw value, so Decode can differ from the encoded
// input by up to half a scale step. The message must fit one CAN frame; use
// EncodePayload for transported messages.
func (message *Message) Encode(values Values) (gocan.Frame, error) {
	codec, err := message.writableCodec()
	if err != nil {
		return gocan.Frame{}, err
	}
	frame, err := message.newFrame()
	if err != nil {
		return gocan.Frame{}, err
	}
	if err := codec.encode(message, frame.Data[:frame.DataLength()], values); err != nil {
		return gocan.Frame{}, err
	}
	return frame, nil
}

// EncodePayload encodes like Encode but returns exactly Length bytes,
// with unused bits zeroed, for messages carried by a transport.
func (message *Message) EncodePayload(values Values) ([]byte, error) {
	codec, err := message.writableCodec()
	if err != nil {
		return nil, err
	}
	if uint64(message.Length) > uint64(math.MaxInt) {
		return nil, fmt.Errorf("%w: message %q payload length %d exceeds platform capacity", ErrUnsupportedMessage, message.Name, message.Length)
	}
	payload := make([]byte, message.Length)
	if err := codec.encode(message, payload, values); err != nil {
		return nil, err
	}
	return payload, nil
}

func (codec *messageCodec) encode(message *Message, data []byte, values Values) error {
	encoded, err := codec.convertValues(message, values)
	if err != nil {
		return err
	}
	active, err := codec.activeSignals(message, encoded.raw)
	if err != nil {
		return err
	}
	for index, signal := range message.Signals {
		hasValue := encoded.has(index)
		switch {
		case active[index] && !hasValue:
			if err := codec.signalErr(message, index); err != nil {
				return err
			}
			return fmt.Errorf("%w: message %q requires signal %q", ErrMissingValue, message.Name, signal.Name)
		case !active[index] && hasValue:
			return fmt.Errorf("%w: signal %q is inactive for the selected multiplexing path", ErrInactiveSignal, signal.Name)
		}
	}

	for index := range message.Signals {
		if active[index] {
			encoded.write(data, message.Signals[index], index)
		}
	}
	return nil
}

// encodedValues holds converted values: raw integers or float bits for
// signals up to 64 bits, and bytes for byte-array signals.
type encodedValues struct {
	raw   map[int]uint64
	bytes map[int][]byte
}

func (values encodedValues) has(index int) bool {
	if _, ok := values.raw[index]; ok {
		return true
	}
	_, ok := values.bytes[index]
	return ok
}

func (values encodedValues) write(data []byte, signal Signal, index int) {
	if value, ok := values.bytes[index]; ok {
		writeSignalBytes(data, signal, value)
		return
	}
	writeSignalBits(data, signal, values.raw[index])
}

// signalErr returns an error wrapping ErrUnsupportedSignal when the codec
// cannot represent the signal at index.
func (codec *messageCodec) signalErr(message *Message, index int) error {
	if err := codec.signalErrs[index]; err != nil {
		return fmt.Errorf("%w: message %q: %w", ErrUnsupportedSignal, message.Name, err)
	}
	return nil
}

// Patch applies changes to frame. Signals omitted from changes retain their
// existing raw bits. Changing a multiplexing path requires values for every
// signal that becomes active on the new path. Patch validates all changes
// before modifying frame. Messages longer than the 64-byte raw frame
// representation are not supported.
func (message *Message) Patch(frame *gocan.Frame, changes Values) error {
	codec, err := message.writableCodec()
	if err != nil {
		return err
	}
	if frame == nil {
		return fmt.Errorf("dbc: message %q cannot patch a nil frame", message.Name)
	}
	if err := message.validateFrame(*frame); err != nil {
		return err
	}
	changed, err := codec.convertValues(message, changes)
	if err != nil {
		return err
	}

	data := frame.Data[:frame.DataLength()]
	oldSelectors := codec.selectorValues(message, data)
	newSelectors := make(map[int]uint64, len(oldSelectors))
	for index, value := range oldSelectors {
		newSelectors[index] = value
	}
	for index, value := range changed.raw {
		if codec.selectors[index] {
			newSelectors[index] = value
		}
	}
	oldActive, err := codec.activeSignals(message, oldSelectors)
	if err != nil {
		return err
	}
	newActive, err := codec.activeSignals(message, newSelectors)
	if err != nil {
		return err
	}

	for index, signal := range message.Signals {
		if codec.selectors[index] && newActive[index] && !oldActive[index] && !changed.has(index) {
			return fmt.Errorf("%w: multiplexor %q became active and requires a value", ErrMissingValue, signal.Name)
		}
	}
	for index, signal := range message.Signals {
		isChanged := changed.has(index)
		switch {
		case newActive[index] && !oldActive[index] && !isChanged:
			if err := codec.signalErr(message, index); err != nil {
				return err
			}
			return fmt.Errorf("%w: signal %q became active and requires a value", ErrMissingValue, signal.Name)
		case !newActive[index] && isChanged:
			return fmt.Errorf("%w: signal %q is inactive for the selected multiplexing path", ErrInactiveSignal, signal.Name)
		}
	}

	for index := range message.Signals {
		if changed.has(index) {
			changed.write(data, message.Signals[index], index)
		}
	}
	return nil
}

// Decode returns the physical value of one named signal from frame. A raw
// value carrying a value description decodes to its label; other values decode
// numerically, and a signal wider than 64 bits decodes to a new []byte as
// described by Values. It reads only that signal and the multiplexors needed to
// establish whether it is active. The message must fit one CAN frame; use
// DecodePayload for transported messages.
// J1939 definitions match by canonical PGN, regardless of priority, source or
// destination. Select the appropriate definition first when a PGN is ambiguous.
// An inactive signal returns an error wrapping ErrInactiveSignal.
func (message *Message) Decode(frame gocan.Frame, name string) (any, error) {
	if err := message.validateFrame(frame); err != nil {
		return nil, err
	}
	return message.DecodePayload(frame.Data[:message.Length], name)
}

// DecodePayload returns the physical value of one named signal from a payload.
// The payload may be shorter than the declared message length. Only multiplexors
// needed to determine activity and the active signal's bits must be present.
// An inactive signal returns an error wrapping ErrInactiveSignal, even if its
// bits are absent. The payload must not exceed the declared message length.
func (message *Message) DecodePayload(payload []byte, name string) (any, error) {
	codec, err := message.usableCodec()
	if err != nil {
		return nil, err
	}
	if uint64(len(payload)) > uint64(message.Length) {
		return nil, fmt.Errorf("%w: message %q payload length %d exceeds declared length %d", ErrFrameMismatch, message.Name, len(payload), message.Length)
	}
	index, ok := codec.signalsByName[name]
	if !ok {
		return nil, fmt.Errorf("%w: message %q has no signal %q", ErrUnknownSignal, message.Name, name)
	}
	active, err := codec.signalActiveInPayload(message, payload, index)
	if err != nil {
		return nil, err
	}
	if !active {
		return nil, fmt.Errorf("%w: signal %q", ErrInactiveSignal, name)
	}
	if err := codec.signalErr(message, index); err != nil {
		return nil, err
	}
	if !signalAvailable(message.Signals[index], len(payload)) {
		return nil, fmt.Errorf("%w: signal %q is not present in the %d-byte payload", ErrFrameMismatch, name, len(payload))
	}
	if isByteArray(message.Signals[index]) {
		return readSignalBytes(payload, message.Signals[index]), nil
	}
	return decodeSignalValue(message.Signals[index], codec.choices[index], readSignalBits(payload, message.Signals[index])), nil
}

func (message *Message) usableCodec() (*messageCodec, error) {
	if message == nil {
		return nil, fmt.Errorf("dbc: message is nil")
	}
	if message.codec == nil || !message.codec.matches(message.Signals) {
		return nil, fmt.Errorf("%w: message %q has no resolved codec; obtain messages from Parse", ErrUnsupportedMessage, message.Name)
	}
	if message.codec.err != nil {
		return nil, fmt.Errorf("%w: message %q cannot be encoded or decoded: %w", ErrUnsupportedMessage, message.Name, message.codec.err)
	}
	return message.codec, nil
}

func (message *Message) writableCodec() (*messageCodec, error) {
	codec, err := message.usableCodec()
	if err != nil {
		return nil, err
	}
	if codec.writeErr != nil {
		return nil, fmt.Errorf("%w: message %q cannot be encoded or patched: %w", ErrUnsupportedMessage, message.Name, codec.writeErr)
	}
	return codec, nil
}

// indexes reports whether signals is the non-empty storage the codec compiled,
// so its name index applies.
func (codec *messageCodec) indexes(signals []Signal) bool {
	return len(signals) > 0 && len(signals) == len(codec.selectors) && &signals[0] == codec.signals
}

// matches reports whether signals still matches the storage the codec compiled,
// including an empty compiled message.
func (codec *messageCodec) matches(signals []Signal) bool {
	if len(signals) == 0 {
		return len(codec.selectors) == 0
	}
	return codec.indexes(signals)
}

func compileMessageCodec(message *Message) *messageCodec {
	codec := &messageCodec{
		signalsByName: make(map[string]int, len(message.Signals)),
		constraints:   make([]map[int][]MultiplexRange, len(message.Signals)),
		selectors:     make([]bool, len(message.Signals)),
		choices:       make([][]scalar.Choice, len(message.Signals)),
		signalErrs:    make([]error, len(message.Signals)),
	}
	if len(message.Signals) > 0 {
		codec.signals = &message.Signals[0]
	}
	for index, signal := range message.Signals {
		if signal.ByteOrder != BigEndian && signal.ByteOrder != LittleEndian {
			codec.err = fmt.Errorf("signal %q has unsupported byte order %v", signal.Name, signal.ByteOrder)
			return codec
		}
		if isByteArray(signal) {
			if signal.IsMultiplexer {
				codec.err = fmt.Errorf("multiplexor %q exceeds 64 bits", signal.Name)
				return codec
			}
			if signal.ValueType != ValueTypeInteger || signal.Signed || signal.Factor != 1 || signal.Offset != 0 || len(signal.Values) > 0 {
				codec.signalErrs[index] = fmt.Errorf("signal %q is wider than 64 bits and is not an unsigned, unscaled, unlabelled integer", signal.Name)
			}
		}
		if len(signal.Values) > 0 {
			choices := make([]scalar.Choice, len(signal.Values))
			for i, value := range signal.Values {
				choices[i] = scalar.Choice{Value: value.Value, Label: value.Label}
			}
			codec.choices[index] = choices
		}
		codec.signalsByName[signal.Name] = index
		codec.selectors[index] = signal.IsMultiplexer
		if codec.signalErrs[index] != nil {
			// The signal is refused wherever it is used, so its scaling and
			// range cannot make the rest of the message unwritable.
			continue
		}
		if codec.writeErr == nil && (signal.Factor == 0 || math.IsNaN(signal.Factor) || math.IsInf(signal.Factor, 0) ||
			math.IsNaN(signal.Offset) || math.IsInf(signal.Offset, 0)) {
			codec.writeErr = fmt.Errorf("signal %q must have a finite nonzero factor and finite offset", signal.Name)
		}
		if signal.Minimum > signal.Maximum && codec.writeErr == nil {
			codec.writeErr = fmt.Errorf("signal %q has minimum greater than maximum", signal.Name)
		}
	}
	for index := range message.Signals {
		constraints, err := codec.signalConstraints(message, index, make(map[int]bool))
		if err != nil {
			codec.err = err
			return codec
		}
		codec.constraints[index] = constraints
	}
	for index, isSelector := range codec.selectors {
		if !isSelector {
			continue
		}
		signal := message.Signals[index]
		if signal.ValueType != ValueTypeInteger || signal.Signed {
			if codec.writeErr == nil {
				codec.writeErr = fmt.Errorf("multiplexor %q must be an unsigned integer signal", signal.Name)
			}
		}
	}
	if err := codec.validateOverlaps(message); err != nil && codec.writeErr == nil {
		codec.writeErr = err
	}
	return codec
}

func (codec *messageCodec) signalConstraints(message *Message, index int, visiting map[int]bool) (map[int][]MultiplexRange, error) {
	if visiting[index] {
		return nil, fmt.Errorf("multiplexer cycle includes signal %q", message.Signals[index].Name)
	}
	condition := message.Signals[index].Multiplex
	if condition == nil {
		return make(map[int][]MultiplexRange), nil
	}
	selector, ok := codec.signalsByName[condition.Selector]
	if !ok {
		return nil, fmt.Errorf("signal %q references unknown multiplexor %q", message.Signals[index].Name, condition.Selector)
	}
	visiting[index] = true
	constraints, err := codec.signalConstraints(message, selector, visiting)
	delete(visiting, index)
	if err != nil {
		return nil, err
	}
	result := make(map[int][]MultiplexRange, len(constraints)+1)
	for parent, ranges := range constraints {
		result[parent] = ranges
	}
	result[selector] = condition.Ranges
	return result, nil
}

func (codec *messageCodec) validateOverlaps(message *Message) error {
	// Each signal's mask covers only the 64-bit words between its lowest and
	// highest bit, so sparse transported messages do not allocate by declared
	// payload size. All masks share one backing slice.
	type signalMask struct {
		first uint32
		count int
		words []uint64
	}
	masks := make([]signalMask, len(message.Signals))
	total := 0
	for index, signal := range message.Signals {
		low, high := ^uint32(0), uint32(0)
		visitSignalBits(signal, func(bit, _ uint32) {
			low, high = min(low, bit), max(high, bit)
		})
		if low > high {
			low, high = 0, 0
		}
		masks[index].first = low / 64
		masks[index].count = int(high/64-low/64) + 1
		total += masks[index].count
	}
	words := make([]uint64, total)
	for index, signal := range message.Signals {
		mask := &masks[index]
		mask.words, words = words[:mask.count:mask.count], words[mask.count:]
		visitSignalBits(signal, func(bit, _ uint32) {
			mask.words[bit/64-mask.first] |= uint64(1) << (bit % 64)
		})
	}
	for left := range message.Signals {
		for right := left + 1; right < len(message.Signals); right++ {
			// A signal the codec refuses is never written, so its overlaps
			// cannot make the rest of the message unwritable.
			if codec.signalErrs[left] != nil || codec.signalErrs[right] != nil ||
				!constraintsCompatible(codec.constraints[left], codec.constraints[right]) {
				continue
			}
			a, b := masks[left], masks[right]
			first := max(a.first, b.first)
			end := min(a.first+uint32(len(a.words)), b.first+uint32(len(b.words)))
			for word := first; word < end; word++ {
				if a.words[word-a.first]&b.words[word-b.first] != 0 {
					return fmt.Errorf("signals %q and %q overlap while active", message.Signals[left].Name, message.Signals[right].Name)
				}
			}
		}
	}
	return nil
}

func constraintsCompatible(left, right map[int][]MultiplexRange) bool {
	for selector, leftRanges := range left {
		rightRanges, shared := right[selector]
		if shared && !rangesIntersect(leftRanges, rightRanges) {
			return false
		}
	}
	return true
}

func rangesIntersect(left, right []MultiplexRange) bool {
	for _, a := range left {
		for _, b := range right {
			if a.First <= b.Last && b.First <= a.Last {
				return true
			}
		}
	}
	return false
}

func (codec *messageCodec) convertValues(message *Message, values Values) (encodedValues, error) {
	encoded := encodedValues{raw: make(map[int]uint64, len(values))}
	for name, value := range values {
		index, ok := codec.signalsByName[name]
		if !ok {
			return encodedValues{}, fmt.Errorf("%w: message %q has no signal %q", ErrUnknownSignal, message.Name, name)
		}
		if err := codec.signalErr(message, index); err != nil {
			return encodedValues{}, err
		}
		signal := message.Signals[index]
		if isByteArray(signal) {
			data, err := encodeSignalBytes(signal, value)
			if err != nil {
				return encodedValues{}, fmt.Errorf("%w: signal %q: %w", ErrInvalidValue, name, err)
			}
			if encoded.bytes == nil {
				encoded.bytes = make(map[int][]byte)
			}
			encoded.bytes[index] = data
			continue
		}
		raw, err := encodeSignalValue(signal, codec.choices[index], value)
		if err != nil {
			return encodedValues{}, fmt.Errorf("%w: signal %q: %w", ErrInvalidValue, name, err)
		}
		encoded.raw[index] = raw
	}
	return encoded, nil
}

func (codec *messageCodec) activeSignals(message *Message, raw map[int]uint64) ([]bool, error) {
	active := make([]bool, len(message.Signals))
	for index := range message.Signals {
		value, err := codec.signalActive(message, index, raw, make(map[int]bool))
		if err != nil {
			return nil, err
		}
		active[index] = value
	}
	return active, nil
}

func (codec *messageCodec) signalActive(message *Message, index int, raw map[int]uint64, visiting map[int]bool) (bool, error) {
	condition := message.Signals[index].Multiplex
	if condition == nil {
		return true, nil
	}
	if visiting[index] {
		return false, fmt.Errorf("dbc: multiplexer cycle includes signal %q", message.Signals[index].Name)
	}
	selector := codec.signalsByName[condition.Selector]
	visiting[index] = true
	selectorActive, err := codec.signalActive(message, selector, raw, visiting)
	delete(visiting, index)
	if err != nil || !selectorActive {
		return false, err
	}
	value, ok := raw[selector]
	if !ok {
		return false, fmt.Errorf("%w: message %q requires multiplexor %q", ErrMissingValue, message.Name, message.Signals[selector].Name)
	}
	return rangesContain(condition.Ranges, value), nil
}

func (codec *messageCodec) selectorValues(message *Message, payload []byte) map[int]uint64 {
	values := make(map[int]uint64)
	for index, isSelector := range codec.selectors {
		if isSelector {
			values[index] = readSignalBits(payload, message.Signals[index])
		}
	}
	return values
}

func (codec *messageCodec) signalActiveInPayload(message *Message, payload []byte, index int) (bool, error) {
	condition := message.Signals[index].Multiplex
	if condition == nil {
		return true, nil
	}
	selector := codec.signalsByName[condition.Selector]
	active, err := codec.signalActiveInPayload(message, payload, selector)
	if err != nil || !active {
		return false, err
	}
	if !signalAvailable(message.Signals[selector], len(payload)) {
		return false, fmt.Errorf("%w: multiplexor %q is not present in the %d-byte payload", ErrFrameMismatch, message.Signals[selector].Name, len(payload))
	}
	return rangesContain(condition.Ranges, readSignalBits(payload, message.Signals[selector])), nil
}

func (message *Message) newFrame() (gocan.Frame, error) {
	dlc, flags, err := message.frameShape()
	if err != nil {
		return gocan.Frame{}, err
	}
	return gocan.Frame{ID: message.ID, DLC: dlc, Flags: flags}, nil
}

func (message *Message) validateFrame(frame gocan.Frame) error {
	if message == nil {
		return fmt.Errorf("dbc: message is nil")
	}
	if err := frame.Validate(); err != nil {
		return err
	}
	dlc, flags, err := message.frameShape()
	if err != nil {
		return err
	}
	if frame.Flags.Has(gocan.FrameRemote) {
		return fmt.Errorf("%w: message %q cannot decode a remote frame", ErrFrameMismatch, message.Name)
	}
	matchesID := frame.ID == message.ID
	if message.Format == FrameFormatJ1939 {
		matchesID = pgnOf(frame.ID) == pgnOf(message.ID)
	}
	if !matchesID || frame.Flags.Has(gocan.FrameExtended) != flags.Has(gocan.FrameExtended) {
		return fmt.Errorf("%w: frame %#x does not match message %q", ErrFrameMismatch, frame.ID, message.Name)
	}
	if frame.Flags.Has(gocan.FrameFD) != flags.Has(gocan.FrameFD) {
		return fmt.Errorf("%w: frame format does not match message %q", ErrFrameMismatch, message.Name)
	}
	expectedLength, err := gocan.DLCToLength(dlc, flags.Has(gocan.FrameFD))
	if err != nil {
		return err
	}
	if frame.DataLength() != expectedLength {
		return fmt.Errorf("%w: frame payload length %d does not match message %q length %d", ErrFrameMismatch, frame.DataLength(), message.Name, expectedLength)
	}
	return nil
}

func (message *Message) frameShape() (uint8, gocan.FrameFlags, error) {
	var flags gocan.FrameFlags
	if message.Extended {
		flags |= gocan.FrameExtended
	}
	length := int(message.Length)
	switch message.Format {
	case FrameFormatStandardCAN, FrameFormatExtendedCAN:
		if length > 8 {
			return 0, 0, fmt.Errorf("%w: message %q exceeds classical CAN length", ErrUnsupportedMessage, message.Name)
		}
	case FrameFormatStandardCANFD, FrameFormatExtendedCANFD:
		flags |= gocan.FrameFD
		length = legalFDLength(length)
	case FrameFormatJ1939:
		if length > 8 {
			return 0, 0, fmt.Errorf("%w: J1939 message %q exceeds one classical CAN frame", ErrUnsupportedMessage, message.Name)
		}
	default:
		return 0, 0, fmt.Errorf("%w: message %q has no supported frame format", ErrUnsupportedMessage, message.Name)
	}
	if message.bitRateSwitch {
		if !flags.Has(gocan.FrameFD) {
			return 0, 0, fmt.Errorf("%w: message %q requests bit-rate switching without CAN FD", ErrUnsupportedMessage, message.Name)
		}
		flags |= gocan.FrameBitRateSwitch
	}
	dlc, err := gocan.LengthToDLC(length, flags.Has(gocan.FrameFD))
	if err != nil {
		return 0, 0, fmt.Errorf("%w: message %q: %w", ErrUnsupportedMessage, message.Name, err)
	}
	return dlc, flags, nil
}

// pgnOf returns the canonical J1939 parameter group number of a 29-bit
// identifier, as j1939.ParseID derives it: a PDU1 group drops its destination
// address.
func pgnOf(id uint32) uint32 {
	pgn := id >> 8 & 0x3ffff
	if uint8(pgn>>8) < 0xf0 {
		pgn &= 0x3ff00
	}
	return pgn
}

func legalFDLength(length int) int {
	for _, candidate := range [...]int{0, 1, 2, 3, 4, 5, 6, 7, 8, 12, 16, 20, 24, 32, 48, 64} {
		if length <= candidate {
			return candidate
		}
	}
	return length
}

func encodeSignalValue(signal Signal, choices []scalar.Choice, value any) (uint64, error) {
	if label, ok := scalar.StringValue(value); ok {
		if signal.ValueType != ValueTypeInteger {
			return 0, fmt.Errorf("value descriptions require an integer signal")
		}
		// A value description is an exact raw value sanctioned by the catalog,
		// so it bypasses the physical range like the not-available idiom
		// requires. Decode returns the same label back.
		return scalar.RawForLabel(choices, label, signal.BitLength, signal.Signed)
	}
	if boolean, ok := boolValue(value); ok {
		if signal.ValueType != ValueTypeInteger || signal.BitLength != 1 || signal.Factor != 1 || signal.Offset != 0 {
			return 0, fmt.Errorf("bool requires an unscaled one-bit integer signal")
		}
		physical := 0.0
		if boolean {
			physical = 1
		}
		if err := validatePhysical(signal, physical); err != nil {
			return 0, err
		}
		return uint64(physical), nil
	}
	if signal.ValueType == ValueTypeFloat32 || signal.ValueType == ValueTypeFloat64 {
		physical, err := scalar.NumericFloat(value, 64)
		if err != nil {
			return 0, err
		}
		if err := validatePhysical(signal, physical); err != nil {
			return 0, err
		}
		raw := (physical - signal.Offset) / signal.Factor
		if math.IsNaN(raw) || math.IsInf(raw, 0) {
			return 0, fmt.Errorf("value does not produce a finite raw float")
		}
		if signal.ValueType == ValueTypeFloat32 {
			if signal.Factor == 1 && signal.Offset == 0 {
				// Convert the original input directly to avoid double rounding.
				raw, err = scalar.NumericFloat(value, 32)
				if err != nil {
					return 0, err
				}
			}
			raw32 := float32(raw)
			if math.IsInf(float64(raw32), 0) {
				return 0, fmt.Errorf("value exceeds float32")
			}
			return uint64(math.Float32bits(raw32)), nil
		}
		return math.Float64bits(raw), nil
	}

	if signal.Factor == 1 && signal.Offset == 0 {
		if signal.Signed {
			value, err := scalar.ExactSigned(value)
			if err != nil {
				return 0, err
			}
			if err := validatePhysical(signal, float64(value)); err != nil {
				return 0, err
			}
			return scalar.EncodeSigned(signal.BitLength, value)
		}
		value, err := scalar.ExactUnsigned(value)
		if err != nil {
			return 0, err
		}
		if err := validatePhysical(signal, float64(value)); err != nil {
			return 0, err
		}
		return scalar.EncodeUnsigned(signal.BitLength, value)
	}

	physical, err := scalar.LinearFloat(value)
	if err != nil {
		return 0, err
	}
	if err := validatePhysical(signal, physical); err != nil {
		return 0, err
	}
	raw, err := scalar.LinearRaw(signal.BitLength, signal.Signed, physical, signal.Factor, signal.Offset)
	if err != nil {
		return 0, err
	}
	// Quantization can move a boundary value across the declared range, so the
	// value that reaches the wire is validated again.
	return validateIntegerRaw(signal, raw)
}

func decodeSignalValue(signal Signal, choices []scalar.Choice, raw uint64) any {
	if signal.ValueType == ValueTypeFloat32 {
		return float64(math.Float32frombits(uint32(raw)))*signal.Factor + signal.Offset
	}
	if signal.ValueType == ValueTypeFloat64 {
		return math.Float64frombits(raw)*signal.Factor + signal.Offset
	}
	return scalar.DecodeLinear(signal.BitLength, signal.Signed, raw, signal.Factor, signal.Offset, choices, true)
}

func validateIntegerRaw(signal Signal, raw uint64) (uint64, error) {
	physical := float64(raw)*signal.Factor + signal.Offset
	if signal.Signed {
		physical = float64(scalar.DecodeSigned(signal.BitLength, raw))*signal.Factor + signal.Offset
	}
	if err := validatePhysical(signal, physical); err != nil {
		return 0, err
	}
	return raw, nil
}

func validatePhysical(signal Signal, value float64) error {
	if math.IsNaN(value) || math.IsInf(value, 0) {
		return fmt.Errorf("physical value must be finite")
	}
	// DBC writers commonly use [0|0] when physical limits are unavailable.
	if signal.Minimum == 0 && signal.Maximum == 0 {
		return nil
	}
	if value < signal.Minimum || value > signal.Maximum {
		return fmt.Errorf("physical value %v is outside [%v, %v]", value, signal.Minimum, signal.Maximum)
	}
	return nil
}

func boolValue(value any) (bool, bool) {
	reflected := reflect.ValueOf(value)
	if reflected.IsValid() && reflected.Kind() == reflect.Bool {
		return reflected.Bool(), true
	}
	return false, false
}

func readSignalBits(data []byte, signal Signal) uint64 {
	var value uint64
	if signal.ByteOrder == LittleEndian {
		for valueBit := uint32(0); valueBit < signal.BitLength; valueBit++ {
			dataBit := signal.StartBit + valueBit
			if data[dataBit/8]&(byte(1)<<(dataBit%8)) != 0 {
				value |= uint64(1) << valueBit
			}
		}
		return value
	}
	dataBit := signal.StartBit
	for valueBit := uint32(0); valueBit < signal.BitLength; valueBit++ {
		value <<= 1
		if data[dataBit/8]&(byte(1)<<(dataBit%8)) != 0 {
			value |= 1
		}
		dataBit = nextBigEndianBit(dataBit)
	}
	return value
}

func writeSignalBits(data []byte, signal Signal, value uint64) {
	if signal.ByteOrder == LittleEndian {
		for valueBit := uint32(0); valueBit < signal.BitLength; valueBit++ {
			dataBit := signal.StartBit + valueBit
			setDataBit(data, dataBit, value&(uint64(1)<<valueBit) != 0)
		}
		return
	}
	dataBit := signal.StartBit
	for valueBit := uint32(0); valueBit < signal.BitLength; valueBit++ {
		shift := signal.BitLength - 1 - valueBit
		setDataBit(data, dataBit, value&(uint64(1)<<shift) != 0)
		dataBit = nextBigEndianBit(dataBit)
	}
}

func setDataBit(data []byte, bit uint32, value bool) {
	mask := byte(1) << (bit % 8)
	if value {
		data[bit/8] |= mask
	} else {
		data[bit/8] &^= mask
	}
}

func signalAvailable(signal Signal, payloadLength int) bool {
	available := true
	payloadBits := uint64(payloadLength) * 8
	visitSignalBits(signal, func(bit, _ uint32) {
		if uint64(bit) >= payloadBits {
			available = false
		}
	})
	return available
}

// visitSignalBits visits each payload bit of signal together with the bit of
// the signal's integer value it carries, counted from the least-significant
// bit.
func visitSignalBits(signal Signal, visit func(dataBit, valueBit uint32)) {
	if signal.ByteOrder == LittleEndian {
		for index := uint32(0); index < signal.BitLength; index++ {
			visit(signal.StartBit+index, index)
		}
		return
	}
	bit := signal.StartBit
	for index := uint32(0); index < signal.BitLength; index++ {
		visit(bit, signal.BitLength-1-index)
		bit = nextBigEndianBit(bit)
	}
}

// isByteArray reports whether signal is too wide for the 64-bit numeric
// representation and is therefore encoded and decoded as bytes.
func isByteArray(signal Signal) bool {
	return signal.BitLength > 64
}

// byteArrayBit locates bit of a signal's integer value, counted from the
// least-significant bit, in its byte-array representation of length bytes:
// little-endian for Intel signals and big-endian for Motorola signals.
func byteArrayBit(signal Signal, length int, bit uint32) (int, byte) {
	index := int(bit / 8)
	if signal.ByteOrder == BigEndian {
		index = length - 1 - index
	}
	return index, byte(1) << (bit % 8)
}

func readSignalBytes(data []byte, signal Signal) []byte {
	value := make([]byte, (signal.BitLength+7)/8)
	visitSignalBits(signal, func(dataBit, valueBit uint32) {
		if data[dataBit/8]&(byte(1)<<(dataBit%8)) != 0 {
			index, mask := byteArrayBit(signal, len(value), valueBit)
			value[index] |= mask
		}
	})
	return value
}

func writeSignalBytes(data []byte, signal Signal, value []byte) {
	visitSignalBits(signal, func(dataBit, valueBit uint32) {
		index, mask := byteArrayBit(signal, len(value), valueBit)
		setDataBit(data, dataBit, value[index]&mask != 0)
	})
}

func encodeSignalBytes(signal Signal, value any) ([]byte, error) {
	length := int((signal.BitLength + 7) / 8)
	// Always copy: the value may share memory with the frame being patched.
	reflected := reflect.ValueOf(value)
	if !reflected.IsValid() || reflected.Kind() != reflect.Slice && reflected.Kind() != reflect.Array ||
		reflected.Type().Elem().Kind() != reflect.Uint8 {
		return nil, fmt.Errorf("byte-array value has type %T, want []byte", value)
	}
	data := make([]byte, reflected.Len())
	for index := range data {
		data[index] = byte(reflected.Index(index).Uint())
	}
	if len(data) != length {
		return nil, fmt.Errorf("byte-array value has %d bytes, want %d", len(data), length)
	}
	for bit := signal.BitLength; bit < uint32(length)*8; bit++ {
		if index, mask := byteArrayBit(signal, length, bit); data[index]&mask != 0 {
			return nil, fmt.Errorf("byte-array value sets bits beyond the signal's %d bits", signal.BitLength)
		}
	}
	return data, nil
}

func nextBigEndianBit(bit uint32) uint32 {
	if bit%8 == 0 {
		return bit + 15
	}
	return bit - 1
}
