// Package isotp transports complete payloads over normal-addressed CAN links.
// Physical links support classical CAN and CAN FD, including segmented
// transmission and reception. Functional send paths broadcast single-frame
// payloads and have no receive path.
//
// The package defines no application protocol. It moves opaque byte payloads
// and reports transport failures; UDS, OBD, and other diagnostic semantics
// belong in packages above it.
package isotp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/tomrford/gocan"
	"github.com/tomrford/gocan/internal/transport"
)

const (
	defaultFlowControlTimeout      = time.Second
	defaultConsecutiveFrameTimeout = time.Second
	defaultMaximumPayloadLength    = 4095
	defaultTransmitDataLength      = 8
	defaultWaitFrameLimit          = 10
)

var (
	// ErrProtocol identifies malformed ISO-TP traffic, a Consecutive Frame out
	// of sequence, or a reserved frame type. Frames that no operation awaits are
	// ignored rather than reported; see Receive.
	ErrProtocol = errors.New("isotp: protocol error")
	// ErrExchangeClosed identifies an operation on a closed Exchange, and is the
	// error reported to a Next call that Close cancelled.
	ErrExchangeClosed = errors.New("isotp: exchange is closed")
	// ErrFirstFrameTimeout indicates that no Single or First Frame arrived
	// before the timeout passed to Exchange.Next.
	ErrFirstFrameTimeout = errors.New("isotp: first-frame timeout")
	// ErrFlowControlTimeout indicates that a sender did not receive Flow Control
	// before its configured timeout.
	ErrFlowControlTimeout = errors.New("isotp: flow-control timeout")
	// ErrConsecutiveFrameTimeout indicates that a receiver did not receive the
	// next Consecutive Frame before its configured timeout.
	ErrConsecutiveFrameTimeout = errors.New("isotp: consecutive-frame timeout")
	// ErrFlowControlOverflow indicates that the peer rejected a transmitted PDU.
	ErrFlowControlOverflow = errors.New("isotp: flow-control overflow")
	// ErrWaitFrameLimit indicates that the peer sent more Wait frames than this
	// link permits.
	ErrWaitFrameLimit = errors.New("isotp: wait-frame limit reached")
	// ErrPayloadTooLarge indicates that a PDU exceeds MaximumPayloadLength.
	ErrPayloadTooLarge = errors.New("isotp: payload is too large")
)

var _ io.Closer = (*Exchange)(nil)

// Config defines one physical, normal-addressing ISO-TP link.
type Config struct {
	TransmitID uint32
	ReceiveID  uint32
	FrameFlags gocan.FrameFlags

	// TransmitDataLength is the maximum CAN data length used for transmitted
	// frames. Zero selects 8. CAN FD additionally permits 12, 16, 20, 24, 32,
	// 48, or 64.
	TransmitDataLength uint8
	// TransmitMinDataLength pads shorter frames to this CAN data length.
	// Zero disables optional padding. Valid values are 0 through 8 and, for
	// CAN FD, 12, 16, 20, 24, 32, 48 or 64; the minimum must not exceed
	// the resolved TransmitDataLength. CAN FD always rounds up to a legal data length.
	// Use 8 to pad short frames while allowing longer FD frames to use the
	// smallest fitting length.
	TransmitMinDataLength uint8
	// PaddingByte fills both requested padding and the padding required to reach
	// a legal CAN FD data length.
	PaddingByte byte

	// MaximumPayloadLength limits both transmitted and received PDU allocation.
	// Zero selects 4095 bytes. Values above 4095 use the ISO-TP 32-bit First
	// Frame length form.
	MaximumPayloadLength uint32

	AdvertisedBlockSize      uint8
	AdvertisedSeparationTime time.Duration
	FlowControlTimeout       time.Duration
	ConsecutiveFrameTimeout  time.Duration
	// TransmitRetryTimeout bounds queue-full and bus-off retries for each transmitted frame,
	// including Flow Control. Zero disables retries. This is a local queue
	// budget, not a peer timing guarantee; caller deadlines may shorten it.
	TransmitRetryTimeout time.Duration

	// WaitFrameLimit is how many consecutive Flow Control Wait frames a peer may
	// send before a transmission fails. Zero selects 10 to tolerate peers that
	// wait while erasing or programming memory.
	WaitFrameLimit uint8
}

// Link binds one ISO-TP transmit and receive identifier to a raw CAN bus.
// Use one Link per endpoint, exclusively owning its transmit ID during operations.
// Links with overlapping bus and receive addresses cannot distinguish traffic.
//
// Link uses half-duplex transfers. A segmented send owns the receive path
// while it waits for Flow Control. It cannot reassemble an independent
// incoming payload at the same time.
//
// Link maintains one receive position. Begin and segmented Send reposition it to
// the accepted first frame, and Reset discards unread captured traffic by
// repositioning it to the current end of the capture.
// ISO-TP has no transaction identifier: finish or recover earlier exchanges
// before reusing the receive address, including late replies and traffic
// buffered in the driver. Capture loss fails the operation with
// gocan.ErrCursorOutOfRange; the next starts at the oldest retained record.
//
// Send and Receive calls are serialised independently. Begin owns both paths
// until its Exchange closes. Use Link as a client (Begin) or a server
// (alternating Receive and Send). A server must finish Receive before Send:
// segmented reception sends Flow Control without taking the sending token.
type Link struct {
	bus     gocan.Bus
	capture *gocan.Capture

	transmitter
	receiveKey gocan.FrameKey

	blockSize               uint8
	separationTime          uint8
	flowControlTimeout      time.Duration
	consecutiveFrameTimeout time.Duration
	waitFrameLimit          uint8

	// Take sending before receiving when both tokens are needed.
	sending   chan struct{}
	receiving chan struct{}
	cursorMu  sync.Mutex
	cursor    gocan.Cursor
	retaining bool
}

// Exchange owns its Link from Begin until Close. Each Next returns one complete
// payload; the application protocol determines how many replies to receive.
type Exchange struct {
	link   *Link
	ctx    context.Context
	cancel context.CancelCauseFunc

	mu     sync.Mutex
	closed bool
}

// New validates config and prepares a physical, normal-addressing ISO-TP Link.
func New(bus gocan.Bus, config Config) (*Link, error) {
	if bus == nil {
		return nil, errors.New("isotp: link requires a bus")
	}
	capture := bus.Capture()
	if capture == nil {
		return nil, errors.New("isotp: bus requires a capture")
	}
	transmitter, err := newTransmitter(FunctionalConfig{
		TransmitID:            config.TransmitID,
		FrameFlags:            config.FrameFlags,
		TransmitDataLength:    config.TransmitDataLength,
		TransmitMinDataLength: config.TransmitMinDataLength,
		PaddingByte:           config.PaddingByte,
		TransmitRetryTimeout:  config.TransmitRetryTimeout,
	})
	if err != nil {
		return nil, err
	}
	if err := validateID(config.ReceiveID, config.FrameFlags); err != nil {
		return nil, fmt.Errorf("isotp: receive ID: %w", err)
	}

	separationTime, err := encodeSeparationTime(config.AdvertisedSeparationTime)
	if err != nil {
		return nil, err
	}
	flowControlTimeout, err := configuredTimeout(config.FlowControlTimeout, defaultFlowControlTimeout, "flow-control")
	if err != nil {
		return nil, err
	}
	consecutiveFrameTimeout, err := configuredTimeout(config.ConsecutiveFrameTimeout, defaultConsecutiveFrameTimeout, "consecutive-frame")
	if err != nil {
		return nil, err
	}
	transmitter.maximumPayloadLength = config.MaximumPayloadLength
	if transmitter.maximumPayloadLength == 0 {
		transmitter.maximumPayloadLength = defaultMaximumPayloadLength
	}
	waitFrameLimit := config.WaitFrameLimit
	if waitFrameLimit == 0 {
		waitFrameLimit = defaultWaitFrameLimit
	}

	link := &Link{
		bus:                     bus,
		capture:                 capture,
		transmitter:             transmitter,
		receiveKey:              gocan.FrameKey{Bus: bus.ID(), ID: config.ReceiveID, Direction: gocan.DirectionReceive, Extended: config.FrameFlags.Has(gocan.FrameExtended)},
		blockSize:               config.AdvertisedBlockSize,
		separationTime:          separationTime,
		flowControlTimeout:      flowControlTimeout,
		consecutiveFrameTimeout: consecutiveFrameTimeout,
		waitFrameLimit:          waitFrameLimit,
		sending:                 make(chan struct{}, 1),
		receiving:               make(chan struct{}, 1),
		cursor:                  capture.End(),
	}
	link.sending <- struct{}{}
	link.receiving <- struct{}{}
	return link, nil
}

// Send transmits one complete ISO-TP payload and returns when the local bus has
// accepted every frame. This does not confirm delivery to the peer. The Link is
// free again once Send returns. While waiting for Flow Control, Send ignores
// Single, First and Consecutive Frames without restarting the timeout.
//
// A segmented payload additionally repositions the receive position so that
// only Flow Control sent in reply to this payload can satisfy it.
func (link *Link) Send(ctx context.Context, payload []byte) error {
	transmission, err := link.prepareTransmission(payload)
	if err != nil {
		return err
	}
	if err := link.acquire(ctx, link.sending); err != nil {
		return err
	}
	defer link.release(link.sending)

	if transmission.multiFrame {
		if err := link.acquire(ctx, link.receiving); err != nil {
			return err
		}
		link.startReception(true)
		defer link.finishReception()
	}

	operationContext, cancel := link.operationContext(ctx)
	defer cancel()
	return withCause(operationContext, link.transmit(operationContext, transmission, transmission.multiFrame))
}

// Receive waits for and reassembles the next complete ISO-TP payload sent to
// this link, advancing its receive position.
//
// Receive ignores stray Consecutive Frames before a payload starts and
// Flow Control throughout reception. Ignored frames do not restart a timer.
// A new Single or First Frame replaces an incomplete payload without
// reporting the interruption. Exchange.Next follows the same rules.
func (link *Link) Receive(ctx context.Context) ([]byte, error) {
	if err := link.acquire(ctx, link.receiving); err != nil {
		return nil, err
	}
	link.startReception(false)
	defer link.finishReception()

	operationContext, cancel := link.operationContext(ctx)
	defer cancel()
	payload, err := link.receive(operationContext, 0)
	return payload, withCause(operationContext, err)
}

// Reset discards captured traffic this link has not yet consumed and repositions
// its receive position to the current end of the capture, so a later Receive or
// Exchange.Next observes only frames that arrive afterwards. It transmits
// nothing, so a server can drop stale or unread traffic without answering it.
// As with every cursor, this discards captured traffic only; it does not flush
// the driver's receive queue or traffic still arriving.
//
// Reset takes the receiving token, so it waits for an in-progress Receive, a
// segmented Send, or an open Exchange to finish. When that wait ends first, it
// returns the caller's context error or the bus failure and leaves the receive
// position unchanged.
func (link *Link) Reset(ctx context.Context) error {
	if err := link.acquire(ctx, link.receiving); err != nil {
		return err
	}
	// acquire's select may take a free token even when ctx or the bus has
	// already ended, and no operation follows to observe that here.
	if err := link.resetError(ctx); err != nil {
		link.release(link.receiving)
		return err
	}
	link.startReception(true)
	link.finishReception()
	return nil
}

func (link *Link) resetError(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if link.bus.Context().Err() != nil {
		return transport.BusError(link.bus)
	}
	return nil
}

// Begin transmits one complete ISO-TP payload and returns an Exchange scoped to
// the payloads captured after its accepted first frame. The caller must Close
// the Exchange.
//
// ISO-TP has no transaction identifier, so Begin repositions the link's receive
// position to the accepted first frame's capture record and discards earlier
// unread captured payloads. It does not flush the driver's receive queue or
// distinguish late replies to earlier requests. For the life of the Exchange
// the endpoint must not carry unrelated traffic on its receive address.
func (link *Link) Begin(ctx context.Context, payload []byte) (*Exchange, error) {
	transmission, err := link.prepareTransmission(payload)
	if err != nil {
		return nil, err
	}
	if err := link.acquire(ctx, link.sending); err != nil {
		return nil, err
	}
	if err := link.acquire(ctx, link.receiving); err != nil {
		link.release(link.sending)
		return nil, err
	}

	exchange := link.newExchange()
	link.startReception(true)
	operationContext, cancel := exchange.operationContext(ctx)
	defer cancel()
	if err := link.transmit(operationContext, transmission, true); err != nil {
		// Resolve the cause before Close cancels the exchange context, or the
		// real transport failure is replaced by ErrExchangeClosed.
		failure := withCause(operationContext, err)
		_ = exchange.Close()
		return nil, failure
	}
	return exchange, nil
}

// Next waits for and reassembles the next complete ISO-TP payload of this
// exchange. firstFrameTimeout limits only the wait for its Single or First
// Frame; zero applies no additional limit. The caller's context and the Link's
// consecutive-frame timeout govern the remainder. Concurrent calls are
// serialised. Expiry of firstFrameTimeout returns ErrFirstFrameTimeout;
// caller cancellation, caller deadlines, and transport errors remain distinct.
func (exchange *Exchange) Next(ctx context.Context, firstFrameTimeout time.Duration) ([]byte, error) {
	if firstFrameTimeout < 0 {
		return nil, errors.New("isotp: first-frame timeout must not be negative")
	}
	exchange.mu.Lock()
	defer exchange.mu.Unlock()
	if exchange.closed {
		return nil, ErrExchangeClosed
	}

	operationContext, cancel := exchange.operationContext(ctx)
	defer cancel()
	payload, err := exchange.link.receive(operationContext, firstFrameTimeout)
	return payload, withCause(operationContext, err)
}

// Close releases the Link for another operation and returns nil. It is
// idempotent. A Next already in progress is cancelled and reports
// ErrExchangeClosed, so Close waits only for that call to unwind rather than
// for a protocol timeout.
func (exchange *Exchange) Close() error {
	exchange.cancel(ErrExchangeClosed)
	exchange.mu.Lock()
	defer exchange.mu.Unlock()
	if exchange.closed {
		return nil
	}
	exchange.closed = true
	exchange.link.finishReception()
	exchange.link.release(exchange.link.sending)
	return nil
}

func (link *Link) newExchange() *Exchange {
	ctx, cancel := transport.BusContext(context.Background(), link.bus)
	return &Exchange{link: link, ctx: ctx, cancel: cancel}
}

// RetentionCursor returns receive progress during Receive, a segmented Send,
// or an open Exchange, and the capture's end otherwise. Pass it with other
// readers' cursors to Capture.Prune. Queued operations do not retain history.
// It is safe to call during an operation and does not wait for reception.
//
// This policy releases unsolicited traffic while idle. Use Cursor instead
// when later Receive calls must consume that traffic. Capture loss can
// invalidate an active cursor, as described by Cursor.
func (link *Link) RetentionCursor() gocan.Cursor {
	link.cursorMu.Lock()
	defer link.cursorMu.Unlock()
	if link.retaining {
		return link.cursor
	}
	return link.capture.End()
}

// Callers hold the receiving token. Reset and activation share the retention
// lock so an idle snapshot cannot advance past a new operation's boundary.
func (link *Link) startReception(reset bool) {
	link.cursorMu.Lock()
	defer link.cursorMu.Unlock()
	if reset {
		link.cursor = link.capture.End()
	}
	link.retaining = true
}

func (link *Link) finishReception() {
	link.cursorMu.Lock()
	link.retaining = false
	link.cursorMu.Unlock()
	link.release(link.receiving)
}

// Cursor returns the capture position through which the link has consumed or
// deliberately skipped traffic. Pass it with other readers' cursors to
// Capture.Prune. It is safe to call during an operation and does not wait for
// reception. An older snapshot conservatively retains more history.
//
// Capture loss can invalidate this cursor; Prune then reports
// gocan.ErrCursorOutOfRange. When the link detects that loss, it resets its
// cursor to zero before the next operation. Zero prevents pruning.
func (link *Link) Cursor() gocan.Cursor {
	link.cursorMu.Lock()
	defer link.cursorMu.Unlock()
	return link.cursor
}

func (link *Link) setCursor(cursor gocan.Cursor) {
	link.cursorMu.Lock()
	link.cursor = cursor
	link.cursorMu.Unlock()
}

// Callers must hold the receiving token.
func (link *Link) nextFrame(ctx context.Context) (gocan.FrameEvent, error) {
	if err := ctx.Err(); err != nil {
		return gocan.FrameEvent{}, err
	}
	frame, cursor, err := link.capture.Next(ctx, link.receiveKey, link.Cursor())
	if err != nil {
		if errors.Is(err, gocan.ErrCursorOutOfRange) {
			link.setCursor(gocan.Cursor{})
		}
		return gocan.FrameEvent{}, err
	}
	link.setCursor(cursor)
	return frame, nil
}

func (link *Link) acquire(ctx context.Context, token chan struct{}) error {
	select {
	case <-token:
		return nil
	case <-link.bus.Context().Done():
		return transport.BusError(link.bus)
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (link *Link) release(token chan struct{}) {
	token <- struct{}{}
}

func (link *Link) operationContext(parent context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := transport.BusContext(parent, link.bus)
	return ctx, func() { cancel(context.Canceled) }
}

func (exchange *Exchange) operationContext(parent context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := transport.Join(parent, exchange.ctx)
	return ctx, func() { cancel(context.Canceled) }
}

func withCause(operationContext context.Context, err error) error {
	if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) &&
		!errors.Is(err, ErrFirstFrameTimeout) {
		return err
	}
	if cause := context.Cause(operationContext); cause != nil {
		return cause
	}
	return err
}

func configuredTimeout(value, defaultValue time.Duration, name string) (time.Duration, error) {
	if value < 0 {
		return 0, fmt.Errorf("isotp: %s timeout must not be negative", name)
	}
	if value == 0 {
		return defaultValue, nil
	}
	return value, nil
}

func validateID(id uint32, flags gocan.FrameFlags) error {
	if flags.Has(gocan.FrameExtended) {
		if id > gocan.MaxExtendedID {
			return fmt.Errorf("extended identifier %#x exceeds %#x", id, gocan.MaxExtendedID)
		}
		return nil
	}
	if id > gocan.MaxStandardID {
		return fmt.Errorf("standard identifier %#x exceeds %#x", id, gocan.MaxStandardID)
	}
	return nil
}

func validateTransmitDataLength(length int, fd bool) error {
	valid := length == 8
	if fd {
		switch length {
		case 8, 12, 16, 20, 24, 32, 48, 64:
			valid = true
		}
	}
	if !valid {
		return fmt.Errorf("isotp: transmit data length %d is invalid for this CAN frame type", length)
	}
	return nil
}

func encodeSeparationTime(value time.Duration) (uint8, error) {
	if value < 0 {
		return 0, errors.New("isotp: advertised separation time must not be negative")
	}
	if value == 0 {
		return 0, nil
	}
	if value%time.Millisecond == 0 {
		milliseconds := value / time.Millisecond
		if milliseconds <= 0x7f {
			return uint8(milliseconds), nil
		}
	}
	if value%(100*time.Microsecond) == 0 {
		units := value / (100 * time.Microsecond)
		if units >= 1 && units <= 9 {
			return 0xf0 + uint8(units), nil
		}
	}
	return 0, fmt.Errorf("isotp: advertised separation time %s cannot be encoded", value)
}
