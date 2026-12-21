package gocan

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

const (
	initialCaptureChunkPayloadCapacity = 256 << 10
	initialCaptureChunkRecordCapacity  = initialCaptureChunkPayloadCapacity / MaxDataLength
	maxCaptureChunkPayloadCapacity     = 4 << 20

	noCaptureRecord = ^uint32(0)
	// noCaptureKey is the key index of a FrameKey the capture has not interned.
	noCaptureKey = ^uint32(0)
)

// Capture stores explicitly managed, multi-bus frames and events in append
// order.
//
// The zero Capture is not usable; create captures with NewCapture.
//
// Capture is safe for concurrent append and read operations. Frame payloads
// returned to callers own their payload storage. Each read observes the
// capture as it was at call time; later appends are not included. A read that
// starts before Clear continues against the records it observed.
//
// Records remain until Clear or Prune; callers own the retention policy.
type Capture struct {
	mu     sync.RWMutex
	origin time.Time

	generation uint64
	chunks     []*captureChunk
	active     *captureChunk
	next       *captureChunk

	allocatingNext bool
	nextFor        *captureChunk
	nextRecordCap  int
	nextPayloadCap int
	// keyIndexes interns each FrameKey appended since NewCapture or Clear to a
	// dense index into the active chunk's keys and keyStates, and into latest.
	keyIndexes   map[FrameKey]uint32
	latest       []FrameEvent
	latestStates map[BusID]Event
	waiters      map[FrameKey]*captureWaiter
	length       int
	// pruneSeam keeps the last discarded record's cursor usable as a read boundary.
	pruneSeam Cursor
}

var captureEpochs atomic.Uint64

// NewCapture creates an empty capture.
func NewCapture() *Capture {
	active := newCaptureChunk(
		initialCaptureChunkRecordCapacity,
		initialCaptureChunkPayloadCapacity,
	)
	return &Capture{
		origin:     time.Now(),
		generation: captureEpochs.Add(1),
		chunks:     []*captureChunk{active},
		active:     active,
		next: newCaptureChunk(
			initialCaptureChunkRecordCapacity*2,
			initialCaptureChunkPayloadCapacity*2,
		),
		keyIndexes:   make(map[FrameKey]uint32),
		latestStates: make(map[BusID]Event),
	}
}

type captureRecordKind uint8

const (
	captureRecordFrame captureRecordKind = iota + 1
	captureRecordEvent
)

// captureRecord is the common 24-byte storage envelope for frames and events.
// Variant-specific fields are encoded and decoded only through typed helpers.
// Records are written exactly once before append releases the capture mutex
// and are never modified afterwards.
type captureRecord struct {
	timestamp int64
	word0     uint32
	word1     uint32
	previous  uint32
	kind      captureRecordKind
	detail0   uint8
	detail1   uint8
	detail2   uint8
}

// frameRecordData is the typed frame view of a capture record. Direction is
// retained once in the key table rather than in every record. KeyIndex is the
// key's interned index. Previous links to the prior frame with the same key in
// the same chunk, or noCaptureRecord.
type frameRecordData struct {
	payloadOffset uint32
	keyIndex      uint32
	previous      uint32
	dlc           uint8
	flags         FrameFlags
}

type eventRecordData struct {
	bus              BusID
	previous         uint32
	kind             EventKind
	state            ControllerState
	txErrorCount     uint8
	rxErrorCount     uint8
	errorCountsKnown bool
}

func makeFrameRecord(timestamp int64, data frameRecordData) captureRecord {
	return captureRecord{
		timestamp: timestamp,
		word0:     data.payloadOffset,
		word1:     data.keyIndex,
		previous:  data.previous,
		kind:      captureRecordFrame,
		detail0:   data.dlc,
		detail1:   uint8(data.flags),
	}
}

func (record captureRecord) frameData() frameRecordData {
	if record.kind != captureRecordFrame {
		panic("gocan: capture record is not a frame")
	}
	return frameRecordData{
		payloadOffset: record.word0,
		keyIndex:      record.word1,
		previous:      record.previous,
		dlc:           record.detail0,
		flags:         FrameFlags(record.detail1),
	}
}

func makeEventRecord(timestamp int64, data eventRecordData) captureRecord {
	var detail2 uint8
	if data.errorCountsKnown {
		detail2 = 1
	}
	return captureRecord{
		timestamp: timestamp,
		word1: uint32(data.bus) |
			uint32(data.kind)<<16 |
			uint32(data.state)<<24,
		previous: data.previous,
		kind:     captureRecordEvent,
		detail0:  data.txErrorCount,
		detail1:  data.rxErrorCount,
		detail2:  detail2,
	}
}

func (record captureRecord) eventData() eventRecordData {
	if record.kind != captureRecordEvent {
		panic("gocan: capture record is not an event")
	}
	return eventRecordData{
		bus:              BusID(uint16(record.word1)),
		previous:         record.previous,
		kind:             EventKind(uint8(record.word1 >> 16)),
		state:            ControllerState(uint8(record.word1 >> 24)),
		txErrorCount:     record.detail0,
		rxErrorCount:     record.detail1,
		errorCountsKnown: record.detail2&1 != 0,
	}
}

// captureChunk holds one run of records. keys and keyStates are indexed by
// interned key index. Chunks of one generation share the keys array, each
// seeing the prefix interned by the time it was sealed. keyStates is the
// chunk's own and stops changing once the chunk is sealed; an index beyond its
// length has no frames in the chunk.
type captureChunk struct {
	sequence     uint32
	keys         []FrameKey
	keyStates    []captureIndexState
	eventStates  map[BusID]captureIndexState
	records      []captureRecord
	payload      []byte
	minTimestamp int64
	maxTimestamp int64
}

type captureIndexState struct {
	lastRecord uint32
	count      uint32
}

type captureWaiter struct {
	ready  chan struct{}
	count  int
	event  FrameEvent
	cursor Cursor
}

func newCaptureChunk(recordCapacity, payloadCapacity int) *captureChunk {
	return &captureChunk{
		eventStates: make(map[BusID]captureIndexState),
		records:     make([]captureRecord, 0, recordCapacity),
		payload:     make([]byte, 0, payloadCapacity),
	}
}

// ErrCursorOutOfRange indicates a cursor the capture cannot place: it belongs
// to another Capture, names a position after which Clear or pruning discarded
// history, lies beyond the capture's end, or follows the end of a requested
// range.
var ErrCursorOutOfRange = errors.New("gocan: capture cursor is out of range")

// CursorOutOfRangeError identifies the cursor a capture could not place.
// It unwraps to ErrCursorOutOfRange. The caller decides how to recover from
// the lost position; the capture never silently skips or re-reads history.
type CursorOutOfRangeError struct {
	Cursor Cursor
}

func (err *CursorOutOfRangeError) Error() string {
	return fmt.Sprintf("%s: %+v", ErrCursorOutOfRange, err.Cursor)
}

func (err *CursorOutOfRangeError) Unwrap() error {
	return ErrCursorOutOfRange
}

// Cursor identifies a position in a capture's append order: the boundary just
// after one stored record. The zero Cursor is the position before every
// retained record, so every read accepts it.
//
// Cursors track global capture position, not per-series progress, so a cursor
// returned by one read may be passed to any later read of the same Capture and
// never moves backwards. Cursors hold no references, so retaining one costs
// nothing.
//
// A cursor the capture cannot place, because Clear discarded its generation
// or Prune discarded records after it, fails the read that carries it with
// ErrCursorOutOfRange, as does a range whose end precedes its start. The
// cursor at Prune's discarded boundary still places: it names the boundary
// after the last discarded record. A failed read returns no records and the
// cursor it was given, so a caller either reports the loss or resynchronises
// from the zero Cursor or End. No read silently re-reads or skips history. A
// range whose end equals its start is empty, not an error.
type Cursor struct {
	generation uint64
	chunk      uint32
	record     uint32
}

func locateCursor(
	cursor Cursor,
	generation uint64,
	chunks []*captureChunk,
	activeRecords int,
	pruneSeam Cursor,
) (chunk, boundary int, err error) {
	if cursor == (Cursor{}) {
		return 0, -1, nil
	}
	if cursor.generation != generation {
		return 0, 0, &CursorOutOfRangeError{Cursor: cursor}
	}
	if cursor.chunk < chunks[0].sequence {
		if cursor == pruneSeam {
			return 0, -1, nil
		}
		return 0, 0, &CursorOutOfRangeError{Cursor: cursor}
	}
	offset := cursor.chunk - chunks[0].sequence
	if uint64(offset) >= uint64(len(chunks)) {
		return 0, 0, &CursorOutOfRangeError{Cursor: cursor}
	}
	index := int(offset)
	records := activeRecords
	if index < len(chunks)-1 {
		records = len(chunks[index].records)
	}
	if uint64(cursor.record) >= uint64(records) {
		return 0, 0, &CursorOutOfRangeError{Cursor: cursor}
	}
	return index, int(cursor.record), nil
}

func (chunk *captureChunk) keyState(keyIndex uint32) captureIndexState {
	if uint64(keyIndex) >= uint64(len(chunk.keyStates)) {
		return captureIndexState{}
	}
	return chunk.keyStates[keyIndex]
}

func (chunk *captureChunk) appendPayload(data []byte) uint32 {
	offset := uint32(len(chunk.payload))
	chunk.payload = append(chunk.payload, data...)
	return offset
}

// captureView freezes one chunk's slice headers. A view of a sealed chunk may
// be taken at any time; a view of the active chunk must be taken while
// holding the capture mutex. Either way the storage a view references is
// write-once, so the view may be read freely after the mutex is released.
type captureView struct {
	sequence uint32
	records  []captureRecord
	keys     []FrameKey
	payload  []byte
}

// RecordWriter consumes frames and events in Capture append order. Format
// packages implement this interface and decide how much detail their file
// format can preserve.
type RecordWriter interface {
	WriteFrame(FrameEvent) error
	WriteEvent(Event) error
}

// RecordWriteError reports a RecordWriter failure. Cursor identifies the
// record whose writer call failed. The cursor returned separately by
// WriteRecords identifies the last record whose writer call succeeded.
type RecordWriteError struct {
	Cursor Cursor
	Err    error
}

func (err *RecordWriteError) Error() string {
	return fmt.Sprintf("gocan: write capture record: %v", err.Err)
}

func (err *RecordWriteError) Unwrap() error {
	return err.Err
}

func (chunk *captureChunk) view() captureView {
	return captureView{
		sequence: chunk.sequence,
		records:  chunk.records,
		keys:     chunk.keys,
		payload:  chunk.payload,
	}
}

func (view captureView) frameAt(index uint32) FrameEvent {
	record := view.records[index]
	data := record.frameData()
	key := view.keys[data.keyIndex]
	frame := Frame{
		ID:    key.ID,
		DLC:   data.dlc,
		Flags: data.flags,
	}
	payloadLength := uint32(frame.DataLength())
	copy(frame.Data[:], view.payload[data.payloadOffset:data.payloadOffset+payloadLength])
	return FrameEvent{
		Bus:       key.Bus,
		Timestamp: time.Unix(0, record.timestamp).UTC(),
		Direction: key.Direction,
		Frame:     frame,
	}
}

func (view captureView) eventAt(index uint32) Event {
	record := view.records[index]
	data := record.eventData()
	return Event{
		Bus:              data.bus,
		Timestamp:        time.Unix(0, record.timestamp).UTC(),
		Kind:             data.kind,
		ControllerState:  data.state,
		TXErrorCount:     data.txErrorCount,
		RXErrorCount:     data.rxErrorCount,
		ErrorCountsKnown: data.errorCountsKnown,
	}
}

func (capture *Capture) rotate(payloadLength int) {
	payloadFits := len(capture.active.payload)+payloadLength <= cap(capture.active.payload)
	recordFits := len(capture.active.records) < cap(capture.active.records)
	if payloadFits && recordFits {
		return
	}

	filled := capture.active
	next := capture.next
	capture.next = nil
	if next == nil || cap(next.payload) < payloadLength || cap(next.records) == 0 {
		recordCapacity, payloadCapacity := nextChunkCapacities(filled, len(filled.records), len(filled.payload))
		next = newCaptureChunk(recordCapacity, payloadCapacity)
	}
	next.sequence = filled.sequence + 1
	next.keys = filled.keys
	next.keyStates = make([]captureIndexState, len(filled.keys))
	capture.active = next
	capture.chunks = append(capture.chunks, capture.active)
	recordCapacity, payloadCapacity := nextChunkCapacities(capture.active, len(filled.records), len(filled.payload))
	capture.prepareNextLocked(recordCapacity, payloadCapacity)
}

// nextChunkCapacities grows the chunk budget geometrically up to the cap while
// preserving the observed record:payload ratio and flooring the smaller
// dimension at 1/16 of the budget.
func nextChunkCapacities(base *captureChunk, records, payloadBytes int) (recordCapacity, payloadCapacity int) {
	currentScale := max(cap(base.payload), cap(base.records)*MaxDataLength)
	targetPayload := min(max(currentScale*2, initialCaptureChunkPayloadCapacity), maxCaptureChunkPayloadCapacity)
	targetRecords := targetPayload / MaxDataLength
	minPayload := max(targetPayload/16, MaxDataLength)
	minRecords := max(targetRecords/16, 1)

	if records == 0 && payloadBytes == 0 {
		return targetRecords, targetPayload
	}
	recordCapacity = targetRecords
	payloadCapacity = targetPayload
	if int64(payloadBytes)*int64(targetRecords) >= int64(records)*int64(targetPayload) {
		recordCapacity = int(int64(records) * int64(targetPayload) / int64(payloadBytes))
	} else {
		payloadCapacity = int(int64(payloadBytes) * int64(targetRecords) / int64(records))
	}
	return max(recordCapacity, minRecords), max(payloadCapacity, minPayload)
}

func (capture *Capture) prepareNextLocked(recordCapacity, payloadCapacity int) {
	if capture.next != nil {
		return
	}

	capture.nextFor = capture.active
	capture.nextRecordCap = recordCapacity
	capture.nextPayloadCap = payloadCapacity
	if capture.allocatingNext {
		return
	}
	capture.allocatingNext = true
	go capture.allocateNext()
}

func (capture *Capture) allocateNext() {
	capture.mu.Lock()
	for {
		active := capture.nextFor
		recordCapacity := capture.nextRecordCap
		payloadCapacity := capture.nextPayloadCap
		if capture.active != active || capture.next != nil {
			capture.allocatingNext = false
			capture.nextFor = nil
			capture.mu.Unlock()
			return
		}
		capture.mu.Unlock()

		next := newCaptureChunk(recordCapacity, payloadCapacity)

		capture.mu.Lock()
		if capture.active == active && capture.next == nil {
			capture.next = next
			capture.allocatingNext = false
			capture.nextFor = nil
			capture.mu.Unlock()
			return
		}
	}
}

// Append adds a frame event to the capture.
//
// Only the wall-clock reading of event.Timestamp is stored, and it must lie
// within Go's int64 nanosecond Unix range (roughly years 1678 to 2262).
// Retrieved frames carry UTC timestamps with no monotonic reading, so a
// round-tripped event may not compare equal to the original even though the
// instants match.
func (capture *Capture) Append(event FrameEvent) error {
	return capture.appendFrame(event, false)
}

// RecordFrame records a live frame, replacing event.Timestamp with the capture
// clock. RecordFrame and RecordEvent timestamps follow append order across all
// buses sharing this capture, using monotonic elapsed time from NewCapture's
// wall-clock reading. Later wall-clock adjustments do not affect this clock;
// system sleep may pause it on some platforms. Clear does not reset it.
// Mixing these methods with supplied timestamps in Append or AppendEvent does
// not guarantee timestamp order.
func (capture *Capture) RecordFrame(event FrameEvent) error {
	event.Timestamp = capture.origin
	return capture.appendFrame(event, true)
}

func (capture *Capture) appendFrame(event FrameEvent, live bool) error {
	if err := event.Validate(); err != nil {
		return err
	}

	payloadLength := event.Frame.DataLength()
	key := event.Key()
	clear(event.Frame.Data[payloadLength:])

	var timestamp int64
	if !live {
		timestamp = event.Timestamp.UnixNano()
		normalized := time.Unix(0, timestamp).UTC()
		if !normalized.Equal(event.Timestamp) {
			return fmt.Errorf("gocan: timestamp %s is outside the nanosecond Unix range", event.Timestamp)
		}
		event.Timestamp = normalized
	}

	capture.mu.Lock()
	defer capture.mu.Unlock()

	if live {
		timestamp = capture.origin.UnixNano() + time.Since(capture.origin).Nanoseconds()
		event.Timestamp = time.Unix(0, timestamp).UTC()
	}
	capture.rotate(payloadLength)
	chunk := capture.active

	keyIndex, ok := capture.keyIndexes[key]
	if !ok {
		keyIndex = uint32(len(chunk.keys))
		capture.keyIndexes[key] = keyIndex
		chunk.keys = append(chunk.keys, key)
		chunk.keyStates = append(chunk.keyStates, captureIndexState{})
		capture.latest = append(capture.latest, FrameEvent{})
	}
	keyState := &chunk.keyStates[keyIndex]
	previous := noCaptureRecord
	if keyState.count > 0 {
		previous = keyState.lastRecord
	}
	payloadOffset := chunk.appendPayload(event.Frame.Data[:payloadLength])
	recordIndex := uint32(len(chunk.records))
	chunk.records = append(chunk.records, makeFrameRecord(
		timestamp,
		frameRecordData{
			payloadOffset: payloadOffset,
			keyIndex:      keyIndex,
			previous:      previous,
			dlc:           event.Frame.DLC,
			flags:         event.Frame.Flags,
		},
	))
	chunk.updateBounds(recordIndex, timestamp)
	keyState.lastRecord = recordIndex
	keyState.count++

	capture.latest[keyIndex] = event
	capture.length++
	if len(capture.waiters) > 0 {
		capture.wakeWaitersLocked(key, event, Cursor{
			generation: capture.generation,
			chunk:      chunk.sequence,
			record:     recordIndex,
		})
	}
	return nil
}

// AppendEvent adds a non-frame event to the capture.
//
// Only the wall-clock reading of event.Timestamp is stored, and it must lie
// within Go's int64 nanosecond Unix range (roughly years 1678 to 2262).
// Retrieved events carry UTC timestamps with no monotonic reading.
func (capture *Capture) AppendEvent(event Event) error {
	return capture.appendEvent(event, false)
}

// RecordEvent records a live non-frame event, replacing event.Timestamp with
// the same capture clock as RecordFrame.
func (capture *Capture) RecordEvent(event Event) error {
	event.Timestamp = capture.origin
	return capture.appendEvent(event, true)
}

func (capture *Capture) appendEvent(event Event, live bool) error {
	if err := event.Validate(); err != nil {
		return err
	}

	var timestamp int64
	if !live {
		timestamp = event.Timestamp.UnixNano()
		normalized := time.Unix(0, timestamp).UTC()
		if !normalized.Equal(event.Timestamp) {
			return fmt.Errorf("gocan: timestamp %s is outside the nanosecond Unix range", event.Timestamp)
		}
		event.Timestamp = normalized
	}

	capture.mu.Lock()
	defer capture.mu.Unlock()

	if live {
		timestamp = capture.origin.UnixNano() + time.Since(capture.origin).Nanoseconds()
		event.Timestamp = time.Unix(0, timestamp).UTC()
	}
	capture.rotate(0)
	chunk := capture.active
	eventState, ok := chunk.eventStates[event.Bus]
	if !ok {
		eventState.lastRecord = noCaptureRecord
	}

	recordIndex := uint32(len(chunk.records))
	chunk.records = append(chunk.records, makeEventRecord(
		timestamp,
		eventRecordData{
			bus:              event.Bus,
			previous:         eventState.lastRecord,
			kind:             event.Kind,
			state:            event.ControllerState,
			txErrorCount:     event.TXErrorCount,
			rxErrorCount:     event.RXErrorCount,
			errorCountsKnown: event.ErrorCountsKnown,
		},
	))
	chunk.updateBounds(recordIndex, timestamp)
	eventState.lastRecord = recordIndex
	eventState.count++
	chunk.eventStates[event.Bus] = eventState
	if event.Kind == EventControllerState {
		capture.latestStates[event.Bus] = event
	}
	capture.length++
	return nil
}

func (capture *Capture) wakeWaitersLocked(key FrameKey, event FrameEvent, cursor Cursor) {
	waiter := capture.waiters[key]
	if waiter == nil {
		return
	}
	delete(capture.waiters, key)
	waiter.event, waiter.cursor = event, cursor
	close(waiter.ready)
}

// Latest returns an owned copy of the latest frame matching key. The capture
// keeps that copy, so pruning the records it came from does not lose it.
func (capture *Capture) Latest(key FrameKey) (FrameEvent, bool) {
	capture.mu.RLock()
	defer capture.mu.RUnlock()

	keyIndex, ok := capture.keyIndexes[key]
	if !ok {
		return FrameEvent{}, false
	}
	return capture.latest[keyIndex], true
}

// LatestControllerState returns an owned copy of the latest EventControllerState
// event from bus. Error-frame and overrun events do not replace it, so it
// reports the controller's last known state. The capture keeps that copy, so
// pruning the records it came from does not lose it. A bus that has reported
// no controller state since NewCapture or Clear reports false.
func (capture *Capture) LatestControllerState(bus BusID) (Event, bool) {
	capture.mu.RLock()
	defer capture.mu.RUnlock()

	event, ok := capture.latestStates[bus]
	return event, ok
}

// End returns the cursor at the current end of the capture. A caller can pass
// it to Next or Since to observe only later records.
func (capture *Capture) End() Cursor {
	capture.mu.RLock()
	defer capture.mu.RUnlock()
	return capture.endLocked()
}

func (capture *Capture) endLocked() Cursor {
	for chunk := len(capture.chunks) - 1; chunk >= 0; chunk-- {
		if records := len(capture.chunks[chunk].records); records > 0 {
			return Cursor{
				generation: capture.generation,
				chunk:      capture.chunks[chunk].sequence,
				record:     uint32(records - 1),
			}
		}
	}
	return Cursor{}
}

// Prune discards whole sealed chunks ending at or before the earliest cursor.
// A zero Cursor or no cursors prevents pruning. The active chunk is retained.
//
// Every cursor must place; otherwise Prune returns ErrCursorOutOfRange and
// discards nothing. Other readers' cursors may become invalid, as described by
// Cursor. Reads in progress finish against their snapshots; a registered Next
// waiter remains subscribed to the first matching append.
func (capture *Capture) Prune(cursors ...Cursor) error {
	if len(cursors) == 0 {
		return nil
	}

	capture.mu.Lock()
	defer capture.mu.Unlock()

	var chunk, boundary int
	activeRecords := len(capture.active.records)
	for i, cursor := range cursors {
		placedChunk, placedBoundary, err := locateCursor(
			cursor,
			capture.generation,
			capture.chunks,
			activeRecords,
			capture.pruneSeam,
		)
		if err != nil {
			return err
		}
		if i == 0 || placedChunk < chunk ||
			placedChunk == chunk && placedBoundary < boundary {
			chunk, boundary = placedChunk, placedBoundary
		}
	}
	discard := chunk
	if discard < len(capture.chunks)-1 && boundary == len(capture.chunks[discard].records)-1 {
		discard++
	}
	if discard > 0 {
		for i := discard - 1; i >= 0; i-- {
			if records := len(capture.chunks[i].records); records > 0 {
				capture.pruneSeam = Cursor{
					generation: capture.generation,
					chunk:      capture.chunks[i].sequence,
					record:     uint32(records - 1),
				}
				break
			}
		}
		for _, discarded := range capture.chunks[:discard] {
			capture.length -= len(discarded.records)
		}
		// A fresh slice drops the capture's last reference to the discarded
		// chunks, which a trim of the existing one would keep in its array.
		// Readers holding an earlier snapshot keep the chunks they observed.
		capture.chunks = append([]*captureChunk(nil), capture.chunks[discard:]...)
	}
	return nil
}

// FirstSince returns the first retained frame matching key appended after
// cursor without blocking. The returned cursor marks the returned frame, not
// the capture's current end.
//
// When no matching frame is retained after cursor, FirstSince returns the zero
// FrameEvent, cursor, false, and a nil error. If cursor cannot be placed,
// FirstSince returns ErrCursorOutOfRange and cursor unchanged.
func (capture *Capture) FirstSince(key FrameKey, cursor Cursor) (FrameEvent, Cursor, bool, error) {
	capture.mu.RLock()
	search := capture.nextSearchLocked(key, cursor)
	capture.mu.RUnlock()

	if search.err != nil {
		return FrameEvent{}, cursor, false, search.err
	}
	event, next, ok := search.find()
	if !ok {
		return FrameEvent{}, cursor, false, nil
	}
	return event, next, true, nil
}

// Next returns the first frame matching key after cursor. It returns
// immediately when that frame is already retained and otherwise waits for a
// matching append or context cancellation.
//
// Pass End() to wait only for a frame that has not arrived yet. Pass an older
// cursor to walk forward through retained history. The returned cursor marks
// the returned frame, not the capture's current end.
//
// Next is built for following a frontier: each call costs the key's own
// traffic since cursor, however busy the rest of the capture is. To step
// through deep history, stream with Series and continue from the returned
// cursor.
//
// Clear or Prune after registration cannot invalidate the call: it reads its
// snapshot or receives the first later matching append. See Cursor for validity
// rules when starting a new call.
func (capture *Capture) Next(ctx context.Context, key FrameKey, cursor Cursor) (FrameEvent, Cursor, error) {
	if event, next, ok, err := capture.FirstSince(key, cursor); err != nil {
		return FrameEvent{}, cursor, err
	} else if ok {
		return event, next, nil
	}
	if err := ctx.Err(); err != nil {
		return FrameEvent{}, cursor, err
	}

	waiter, search := capture.addWaiter(key, cursor)
	if search.err != nil {
		return FrameEvent{}, cursor, search.err
	}
	if event, next, ok := search.find(); ok {
		capture.removeWaiter(key, waiter)
		return event, next, nil
	}

	select {
	case <-waiter.ready:
		return waiter.event, waiter.cursor, nil
	case <-ctx.Done():
		capture.removeWaiter(key, waiter)
		return FrameEvent{}, cursor, ctx.Err()
	}
}

// Sealed chunks are immutable; activeView and activeState are frozen under mu.
type nextSearch struct {
	keyIndex    uint32
	generation  uint64
	chunks      []*captureChunk
	activeView  captureView
	activeState captureIndexState
	start       int
	boundary    int
	err         error
}

// keyIndexLocked returns key's interned index, or noCaptureKey when no frame
// with that key has been appended since NewCapture or Clear.
func (capture *Capture) keyIndexLocked(key FrameKey) uint32 {
	if keyIndex, ok := capture.keyIndexes[key]; ok {
		return keyIndex
	}
	return noCaptureKey
}

func (capture *Capture) nextSearchLocked(key FrameKey, cursor Cursor) nextSearch {
	keyIndex := capture.keyIndexLocked(key)
	search := nextSearch{
		keyIndex:    keyIndex,
		generation:  capture.generation,
		chunks:      capture.chunks,
		activeView:  capture.active.view(),
		activeState: capture.active.keyState(keyIndex),
	}
	search.start, search.boundary, search.err = locateCursor(
		cursor,
		search.generation,
		search.chunks,
		len(search.activeView.records),
		capture.pruneSeam,
	)
	return search
}

func (search nextSearch) chunkAt(index int) (captureView, captureIndexState) {
	if index == len(search.chunks)-1 {
		return search.activeView, search.activeState
	}
	chunk := search.chunks[index]
	return chunk.view(), chunk.keyState(search.keyIndex)
}

func (search nextSearch) find() (FrameEvent, Cursor, bool) {
	start, boundary := search.start, search.boundary
	for chunkIndex := start; chunkIndex < len(search.chunks); chunkIndex++ {
		view, state := search.chunkAt(chunkIndex)
		if state.count == 0 {
			continue
		}

		stop := -1
		if chunkIndex == start {
			stop = boundary
		}
		first := noCaptureRecord
		for r := state.lastRecord; r != noCaptureRecord && int(r) > stop; r = view.records[r].frameData().previous {
			first = r
		}
		if first == noCaptureRecord {
			continue
		}

		next := Cursor{
			generation: search.generation,
			chunk:      view.sequence,
			record:     first,
		}
		return view.frameAt(first), next, true
	}
	return FrameEvent{}, Cursor{}, false
}

// Register the waiter and search snapshot atomically to prevent lost wakeups.
func (capture *Capture) addWaiter(key FrameKey, cursor Cursor) (*captureWaiter, nextSearch) {
	capture.mu.Lock()
	defer capture.mu.Unlock()

	search := capture.nextSearchLocked(key, cursor)
	if search.err != nil {
		return nil, search
	}
	waiter := capture.waiters[key]
	if waiter == nil {
		if capture.waiters == nil {
			capture.waiters = make(map[FrameKey]*captureWaiter)
		}
		waiter = &captureWaiter{ready: make(chan struct{})}
		capture.waiters[key] = waiter
	}
	waiter.count++
	return waiter, search
}

func (capture *Capture) removeWaiter(key FrameKey, waiter *captureWaiter) {
	capture.mu.Lock()
	defer capture.mu.Unlock()

	if capture.waiters[key] != waiter {
		return
	}
	waiter.count--
	if waiter.count == 0 {
		delete(capture.waiters, key)
	}
}

func (chunk *captureChunk) updateBounds(recordIndex uint32, timestamp int64) {
	if recordIndex == 0 {
		chunk.minTimestamp = timestamp
		chunk.maxTimestamp = timestamp
		return
	}
	chunk.minTimestamp = min(chunk.minTimestamp, timestamp)
	chunk.maxTimestamp = max(chunk.maxTimestamp, timestamp)
}

// Keys returns every distinct FrameKey with at least one retained frame in the
// capture, sorted by bus, identifier, extended flag, and direction.
func (capture *Capture) Keys() []FrameKey {
	capture.mu.RLock()
	chunks := capture.chunks
	interned := capture.active.keys
	retained := make([]bool, len(interned))
	// The active chunk's key states change with every append, so read them
	// before releasing the mutex.
	for keyIndex, state := range capture.active.keyStates {
		retained[keyIndex] = state.count > 0
	}
	capture.mu.RUnlock()

	for _, chunk := range chunks[:len(chunks)-1] {
		for keyIndex, state := range chunk.keyStates {
			if state.count > 0 {
				retained[keyIndex] = true
			}
		}
	}
	var keys []FrameKey
	for keyIndex, ok := range retained {
		if ok {
			keys = append(keys, interned[keyIndex])
		}
	}
	slices.SortFunc(keys, func(a, b FrameKey) int {
		extended := 0
		if a.Extended != b.Extended {
			extended = -1
			if a.Extended {
				extended = 1
			}
		}
		return cmp.Or(cmp.Compare(a.Bus, b.Bus), cmp.Compare(a.ID, b.ID), extended, cmp.Compare(a.Direction, b.Direction))
	})
	return keys
}

// TimeBounds returns the earliest and latest timestamps across all retained
// frames and events in the capture. An empty capture returns zero times and
// false.
func (capture *Capture) TimeBounds() (earliest, latest time.Time, ok bool) {
	capture.mu.RLock()
	defer capture.mu.RUnlock()

	var minTS, maxTS int64
	for _, chunk := range capture.chunks {
		if len(chunk.records) == 0 {
			continue
		}
		if !ok {
			minTS = chunk.minTimestamp
			maxTS = chunk.maxTimestamp
			ok = true
			continue
		}
		minTS = min(minTS, chunk.minTimestamp)
		maxTS = max(maxTS, chunk.maxTimestamp)
	}
	if !ok {
		return time.Time{}, time.Time{}, false
	}
	return time.Unix(0, minTS).UTC(), time.Unix(0, maxTS).UTC(), true
}

// RecordWriter returns a RecordWriter that appends frames and events into
// capture via Append and AppendEvent.
func (capture *Capture) RecordWriter() RecordWriter {
	return captureRecordWriter{capture: capture}
}

type captureRecordWriter struct {
	capture *Capture
}

func (writer captureRecordWriter) WriteFrame(event FrameEvent) error {
	if writer.capture == nil {
		return errors.New("gocan: capture is nil")
	}
	return writer.capture.Append(event)
}

func (writer captureRecordWriter) WriteEvent(event Event) error {
	if writer.capture == nil {
		return errors.New("gocan: capture is nil")
	}
	return writer.capture.AppendEvent(event)
}

// Len returns the number of frame and event records the capture retains, which
// Clear and Prune reduce.
func (capture *Capture) Len() int {
	capture.mu.RLock()
	defer capture.mu.RUnlock()
	return capture.length
}

// Clear discards all retained records and indexes. Readers already in progress
// finish against their existing snapshot. A Next that has registered its
// waiter remains subscribed and receives the first matching append in the new
// generation. A new read carrying a cursor from the old generation reports
// ErrCursorOutOfRange.
func (capture *Capture) Clear() {
	capture.mu.Lock()
	defer capture.mu.Unlock()

	fresh := capture.next
	capture.next = nil
	if fresh == nil {
		fresh = newCaptureChunk(cap(capture.active.records), cap(capture.active.payload))
	}
	capture.generation = captureEpochs.Add(1)
	capture.active = fresh
	capture.chunks = []*captureChunk{fresh}
	// The fresh chunk starts a new key table, so a snapshot taken before Clear
	// keeps resolving its key indexes against the table it observed.
	clear(capture.keyIndexes)
	capture.latest = capture.latest[:0]
	clear(capture.latestStates)
	capture.length = 0
	capture.pruneSeam = Cursor{}
	capture.prepareNextLocked(cap(fresh.records), cap(fresh.payload))
}
