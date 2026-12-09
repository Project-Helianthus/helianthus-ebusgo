package protocol_test

import (
	"context"
	"errors"
	"testing"
	"time"

	ebuserrors "github.com/Project-Helianthus/helianthus-ebusgo/errors"
	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusgo/transport"
)

func TestBusDoneAfterIdleCancellation(t *testing.T) {
	bus := protocol.NewBus(&scriptedTransport{}, protocol.DefaultBusConfig(), 0)
	done := bus.Done()
	if done == nil || bus.Done() != done {
		t.Fatal("Done did not return a stable, non-nil channel before Run")
	}
	select {
	case <-done:
		t.Fatal("Done closed before Run")
	default:
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	bus.Run(ctx)
	if bus.Done() != done {
		t.Fatal("Run changed the Done channel")
	}

	otherCtx, cancelOther := context.WithCancel(context.Background())
	cancelOther()
	bus.Run(otherCtx)
	select {
	case <-done:
		t.Fatal("a second Run ended the loop while the first context was live")
	case <-time.After(50 * time.Millisecond):
	}

	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Done stayed open after cancellation of the idle loop")
	}
	if bus.Done() != done {
		t.Fatal("loop exit changed the Done channel")
	}
}

func TestBusDoneWaitsForRunningTransportCallback(t *testing.T) {
	bus := protocol.NewBus(&scriptedTransport{}, protocol.DefaultBusConfig(), 0)
	done := bus.Done()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	bus.Run(ctx)

	started := make(chan struct{})
	release := make(chan struct{}, 1)
	defer close(release)
	result := make(chan error, 1)
	go func() {
		result <- bus.RawTransportOp(context.Background(), func(transport.RawTransport) error {
			close(started)
			<-release
			return nil
		})
	}()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("transport callback did not start")
	}

	cancel()
	select {
	case <-done:
		t.Fatal("Done closed while the transport callback was blocked")
	case <-time.After(50 * time.Millisecond):
	}

	release <- struct{}{}
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Done stayed open after the transport callback was released")
	}
	select {
	case err := <-result:
		if err != nil {
			t.Fatalf("transport callback result = %v, want nil", err)
		}
	case <-time.After(time.Second):
		t.Fatal("transport callback result was not delivered")
	}

	opCtx, cancelOp := context.WithTimeout(context.Background(), time.Second)
	defer cancelOp()
	err := bus.RawTransportOp(opCtx, func(transport.RawTransport) error { return nil })
	if !errors.Is(err, ebuserrors.ErrTransportClosed) {
		t.Fatalf("transport operation after Done = %v, want ErrTransportClosed", err)
	}
}
