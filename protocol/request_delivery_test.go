package protocol

import (
	"context"
	"errors"
	"io"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	ebuserrors "github.com/Project-Helianthus/helianthus-ebusgo/errors"
	"github.com/Project-Helianthus/helianthus-ebusgo/transport"
)

func TestSendOnceDelivery(t *testing.T) {
	frame := Frame{FrameType: FrameTypeInitiatorTarget, Source: 0x10, Target: 0x08, Primary: 0x01, Secondary: 0x02}
	positive := []txStepRead{{value: SymbolAck}, {value: 1}, {value: 0x10}, {value: CRC([]byte{1, 0x10})}}
	tests := []struct {
		name      string
		replies   []txStepRead
		short     bool
		delivery  RequestDelivery
		wantError error
	}{
		{name: "response", replies: positive, delivery: RequestSent},
		{name: "missing reply", replies: []txStepRead{{value: SymbolAck}, {err: ebuserrors.ErrTimeout}}, delivery: RequestSent, wantError: ebuserrors.ErrTimeout},
		{name: "command nack is not retried", replies: []txStepRead{{value: SymbolNack}}, delivery: RequestSent, wantError: ebuserrors.ErrNACK},
		{name: "partial write", short: true, delivery: RequestDeliveryUnknown, wantError: io.ErrShortWrite},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			log := &txStepLog{}
			transport := &deliveryTransport{txStepTransport: txStepTransport{log: log, replies: tc.replies}, short: tc.short}
			bus := NewBus(transport, DefaultBusConfig(), 4)
			bus.Run(ctx)
			state, reply, err := bus.SendOnce(ctx, frame)
			if state != tc.delivery || !errors.Is(err, tc.wantError) {
				t.Fatalf("delivery=%v reply=%v err=%v", state, reply, err)
			}
			if tc.wantError == nil && (reply == nil || len(reply.Data) != 1 || reply.Data[0] != 0x10) {
				t.Fatalf("response=%+v", reply)
			}
			if starts := strings.Count(strings.Join(log.entries, "\n"), "write 10"); starts != 1 {
				t.Fatalf("command starts=%d; trace %v", starts, log.entries)
			}
		})
	}
}

func TestSendOnceSeparatesConcurrentIdenticalRequests(t *testing.T) {
	ctx, shutdown := context.WithTimeout(context.Background(), 2*time.Second)
	defer shutdown()
	log := &txStepLog{}
	raw := &deliveryTransport{
		txStepTransport: txStepTransport{log: log},
		firstWrite:      make(chan struct{}),
		releaseWrite:    make(chan struct{}),
	}
	bus := NewBus(raw, DefaultBusConfig(), 2)
	bus.Run(ctx)
	frame := Frame{FrameType: FrameTypeInitiatorTarget, Source: 0x10, Target: 0x08, Primary: 1, Secondary: 2}

	type outcome struct {
		state RequestDelivery
		err   error
	}
	send := func(reqCtx context.Context, result chan<- outcome) {
		state, _, err := bus.SendOnce(reqCtx, frame)
		result <- outcome{state, err}
	}
	firstCtx, firstCancel := context.WithCancel(ctx)
	defer firstCancel()
	first := make(chan outcome, 1)
	go send(firstCtx, first)
	select {
	case <-raw.firstWrite:
	case <-ctx.Done():
		t.Fatal("first request did not reach transport")
	}
	release := sync.OnceFunc(func() { close(raw.releaseWrite) })
	defer release()

	secondCtx, secondCancel := context.WithCancel(ctx)
	defer secondCancel()
	second := make(chan outcome, 1)
	go send(secondCtx, second)
	for {
		bus.queueMu.Lock()
		queued := bus.queue.Len()
		bus.queueMu.Unlock()
		if queued == 1 {
			break
		}
		if ctx.Err() != nil {
			t.Fatal("second request did not enter the queue")
		}
		runtime.Gosched()
	}

	secondCancel()
	firstCancel()
	if got := <-second; got.state != RequestNotSent || !errors.Is(got.err, context.Canceled) {
		t.Fatalf("queued request: %+v", got)
	}
	if got := <-first; got.state != RequestDeliveryUnknown || !errors.Is(got.err, context.Canceled) {
		t.Fatalf("request inside transport: %+v", got)
	}
	release()
	if err := bus.RawTransportOp(ctx, func(transport.RawTransport) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if len(log.entries) != 1 || log.entries[0] != "write 10" {
		t.Fatalf("canceled requests emitted extra bytes: %v", log.entries)
	}
}

type deliveryTransport struct {
	txStepTransport
	short        bool
	firstWrite   chan struct{}
	releaseWrite chan struct{}
}

func (t *deliveryTransport) Write(data []byte) (int, error) {
	if t.firstWrite != nil {
		close(t.firstWrite)
		<-t.releaseWrite
		t.firstWrite = nil
	}
	n, err := t.txStepTransport.Write(data)
	if t.short {
		return 0, io.ErrShortWrite
	}
	return n, err
}
