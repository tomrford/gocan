package isotp

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/tomrford/gocan"
	"github.com/tomrford/gocan/internal/transport"
)

// Callers hold sending, and receiving for segmented sends or cursor repositioning.
func (link *Link) transmit(ctx context.Context, transmission transmission, repositionCursor bool) error {
	if err := link.sendFrame(ctx, transmission.firstFrame); err != nil {
		return err
	}
	if repositionCursor {
		cursor, err := transport.SentCursor(link.bus, transmission.firstFrame, link.Cursor())
		if err != nil {
			if errors.Is(err, gocan.ErrCursorOutOfRange) {
				link.setCursor(gocan.Cursor{})
			}
			return err
		}
		link.setCursor(cursor)
	}
	if !transmission.multiFrame {
		return nil
	}

	sequence := uint8(1)
	for transmission.offset < len(transmission.payload) {
		control, err := link.waitFlowControl(ctx)
		if err != nil {
			return err
		}

		blockCount := uint8(0)
		for transmission.offset < len(transmission.payload) && (control.blockSize == 0 || blockCount < control.blockSize) {
			if err := waitContext(ctx, control.separationTime); err != nil {
				return err
			}
			capacity := link.transmitDataLength - 1
			end := min(transmission.offset+capacity, len(transmission.payload))
			var buffer [gocan.MaxDataLength]byte
			data := buffer[:1+end-transmission.offset]
			data[0] = 0x20 | sequence
			copy(data[1:], transmission.payload[transmission.offset:end])
			frame, err := link.makeFrame(data, false)
			if err != nil {
				return err
			}
			if err := link.sendFrame(ctx, frame); err != nil {
				return err
			}
			transmission.offset = end
			sequence = (sequence + 1) & 0x0f
			blockCount++
		}
	}
	return nil
}

// waitFlowControl waits for the peer's Flow Control, ignoring Single, First and
// Consecutive Frames meanwhile. Only a Wait restarts the flow-control timeout.
func (link *Link) waitFlowControl(ctx context.Context) (pdu, error) {
	waitFrames := 0
	for {
		frame, err := link.awaitFrame(ctx, link.flowControlTimeout, ErrFlowControlTimeout, func(kind frameType) bool {
			return kind == frameSingle || kind == frameFirst || kind == frameConsecutive
		})
		if err != nil {
			return pdu{}, err
		}
		control, err := parseFrame(frame)
		if err != nil {
			return pdu{}, err
		}

		switch control.flowStatus {
		case flowContinue:
			return control, nil
		case flowWait:
			waitFrames++
			if waitFrames > int(link.waitFrameLimit) {
				return pdu{}, fmt.Errorf("%w: peer sent %d Wait frames", ErrWaitFrameLimit, waitFrames)
			}
		case flowOverflow:
			return pdu{}, ErrFlowControlOverflow
		}
	}
}

func (link *Link) sendFrame(ctx context.Context, frame gocan.Frame) error {
	return gocan.Send(ctx, link.bus, frame, link.transmitRetryTimeout)
}

// awaitFrame returns the next frame on the receive identifier whose announced
// type ignore does not match. Ignored frames are skipped before validation and
// do not restart timeout, a positive limit within ctx whose expiry returns
// timeoutError. A frame too short to announce a type is never ignored.
func (link *Link) awaitFrame(ctx context.Context, timeout time.Duration, timeoutError error, ignore func(frameType) bool) (gocan.Frame, error) {
	waitContext := ctx
	if timeout > 0 {
		var cancel context.CancelFunc
		waitContext, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	for {
		frame, err := link.nextFrame(waitContext)
		if err != nil {
			if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
				return gocan.Frame{}, timeoutError
			}
			return gocan.Frame{}, err
		}
		if kind, ok := announcedType(frame.Frame); !ok || !ignore(kind) {
			return frame.Frame, nil
		}
	}
}

func waitContext(ctx context.Context, duration time.Duration) error {
	if duration <= 0 {
		return nil
	}
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
