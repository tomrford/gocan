package isotp

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/tomrford/gocan"
)

// receive waits for a Single or First Frame and returns the payload it starts.
// As ISO 15765-2 handles unexpected frames, a Consecutive Frame or Flow Control
// that arrives first is ignored, and a Single or First Frame that interrupts a
// segmented payload abandons it and starts the payload returned instead.
//
// Callers must hold the receiving token.
func (link *Link) receive(ctx context.Context, firstFrameTimeout time.Duration) ([]byte, error) {
	frame, err := link.awaitFrame(ctx, firstFrameTimeout, ErrFirstFrameTimeout, func(kind frameType) bool {
		return kind == frameConsecutive || kind == frameFlowControl
	})
	for err == nil {
		var first pdu
		if first, err = parseFrame(frame); err != nil {
			break
		}
		switch first.kind {
		case frameSingle:
			if uint32(len(first.payload)) > link.maximumPayloadLength {
				return nil, fmt.Errorf("%w: %d exceeds configured maximum %d", ErrPayloadTooLarge, len(first.payload), link.maximumPayloadLength)
			}
			payload := make([]byte, len(first.payload))
			copy(payload, first.payload)
			return payload, nil
		case frameFirst:
			var payload []byte
			if payload, frame, err = link.receiveMultiFrame(ctx, first); err == nil && payload != nil {
				return payload, nil
			}
		default:
			err = fmt.Errorf("%w: expected a Single or First Frame, got type %#x", ErrProtocol, first.kind)
		}
	}
	return nil, err
}

// receiveMultiFrame reassembles the payload first begins. When a Single or
// First Frame interrupts it, it returns that frame and a nil payload.
func (link *Link) receiveMultiFrame(ctx context.Context, first pdu) ([]byte, gocan.Frame, error) {
	if first.length <= 7 {
		return nil, gocan.Frame{}, fmt.Errorf("%w: First Frame length %d must use a Single Frame", ErrProtocol, first.length)
	}
	if first.length > link.maximumPayloadLength || uint64(first.length) > uint64(math.MaxInt) {
		payloadError := fmt.Errorf("%w: %d exceeds configured maximum %d", ErrPayloadTooLarge, first.length, link.maximumPayloadLength)
		if err := link.sendFlowControl(ctx, flowOverflow); err != nil {
			return nil, gocan.Frame{}, errors.Join(payloadError, err)
		}
		return nil, gocan.Frame{}, payloadError
	}
	total := int(first.length)
	if total <= len(first.payload) {
		return nil, gocan.Frame{}, fmt.Errorf("%w: First Frame length %d does not require segmentation", ErrProtocol, total)
	}

	payload := make([]byte, 0, total)
	payload = append(payload, first.payload...)
	if err := link.sendFlowControl(ctx, flowContinue); err != nil {
		return nil, gocan.Frame{}, err
	}

	expectedSequence := uint8(1)
	blockCount := uint8(0)
	for len(payload) < total {
		frame, err := link.awaitFrame(ctx, link.consecutiveFrameTimeout, ErrConsecutiveFrameTimeout, func(kind frameType) bool {
			return kind == frameFlowControl
		})
		if err != nil {
			return nil, gocan.Frame{}, err
		}
		if kind, ok := announcedType(frame); ok && (kind == frameSingle || kind == frameFirst) {
			return nil, frame, nil
		}
		consecutive, err := parseFrame(frame)
		if err != nil {
			return nil, gocan.Frame{}, err
		}
		if consecutive.sequence != expectedSequence {
			return nil, gocan.Frame{}, fmt.Errorf("%w: Consecutive Frame sequence %#x, expected %#x", ErrProtocol, consecutive.sequence, expectedSequence)
		}

		// Every Consecutive Frame but the last must use the First Frame's CAN
		// data length. A short frame that does not complete the payload means the
		// peer either lost data or is not segmenting to the standard.
		remaining := total - len(payload)
		if len(consecutive.payload) < remaining && consecutive.dataLength != first.dataLength {
			return nil, gocan.Frame{}, fmt.Errorf("%w: Consecutive Frame carries %d bytes before the final frame, expected the First Frame's %d", ErrProtocol, consecutive.dataLength, first.dataLength)
		}
		data := consecutive.payload
		if len(data) > remaining {
			data = data[:remaining]
		}
		payload = append(payload, data...)
		expectedSequence = (expectedSequence + 1) & 0x0f
		blockCount++

		if link.blockSize > 0 && blockCount == link.blockSize && len(payload) < total {
			if err := link.sendFlowControl(ctx, flowContinue); err != nil {
				return nil, gocan.Frame{}, err
			}
			blockCount = 0
		}
	}
	return payload, gocan.Frame{}, nil
}

func (link *Link) sendFlowControl(ctx context.Context, status flowStatus) error {
	frame, err := link.makeFrame([]byte{
		0x30 | byte(status),
		link.blockSize,
		link.separationTime,
	}, false)
	if err != nil {
		return err
	}
	return link.sendFrame(ctx, frame)
}
