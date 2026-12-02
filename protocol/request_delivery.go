package protocol

import (
	"context"
	"errors"
	"sync/atomic"
	"time"

	ebuserrors "github.com/Project-Helianthus/helianthus-ebusgo/errors"
	"github.com/Project-Helianthus/helianthus-ebusgo/transport"
)

// RequestDelivery describes the command telegram's transmission separately from
// the response or error. It does not report whether the target applied it.
type RequestDelivery uint32

const (
	// RequestNotSent means command transmission did not start.
	RequestNotSent RequestDelivery = iota
	// RequestDeliveryUnknown means transmission may have started, but the bus
	// cannot establish that the complete command was transmitted.
	RequestDeliveryUnknown
	// RequestSent means the bus transmitted the complete command telegram and
	// observed its echo. A missing response does not change this evidence.
	RequestSent

	requestCanceled
)

// SendOnce enqueues a frame with at most one command transmission. It does not
// retry arbitration, reconnect and resend, or retransmit a NACKed command.
// It can request a retransmission of a response whose CRC does not match.
// Cancellation can return before the transport completes. If cancellation
// wins before command transmission starts, the queued request cannot send.
func (b *Bus) SendOnce(ctx context.Context, frame Frame) (RequestDelivery, *Frame, error) {
	return b.send(ctx, frame, &requestDelivery{})
}

type requestDelivery struct {
	progress atomic.Uint32
}

func (d *requestDelivery) begin() bool {
	return d.progress.CompareAndSwap(uint32(RequestNotSent), uint32(RequestDeliveryUnknown))
}

func (d *requestDelivery) markSent() {
	d.progress.Store(uint32(RequestSent))
}

func (d *requestDelivery) cancel() RequestDelivery {
	if d != nil {
		d.progress.CompareAndSwap(uint32(RequestNotSent), uint32(requestCanceled))
	}
	return d.state()
}

func (d *requestDelivery) state() RequestDelivery {
	if d == nil {
		return RequestNotSent
	}
	state := RequestDelivery(d.progress.Load())
	if state == requestCanceled {
		return RequestNotSent
	}
	return state
}

func (b *Bus) sendOnce(runCtx context.Context, request *busRequest) busResult {
	const attempt = 1
	start := time.Now()
	frameType := request.frame.Type()
	err := b.startArbitration(request.frame.Source, frameType, attempt)
	var response *Frame
	if err == nil {
		if err = b.contextError(runCtx, request.ctx); err == nil {
			response, err = b.transact(runCtx, request.ctx, request.frame, attempt, request.delivery)
		}
	}
	if errors.Is(err, ebuserrors.ErrBusCollision) {
		lifecycle, token := b.collisionRecoveryLifecycle()
		b.completeCollisionRecovery(lifecycle, token, transport.CollisionRecoveryAbandon)
	}
	b.emitRequestComplete(request.frame, response, frameType, attempt, 0, 0, err, time.Since(start))
	return busResult{frame: response, err: err}
}
