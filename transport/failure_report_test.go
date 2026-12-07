package transport

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	ebuserrors "github.com/Project-Helianthus/helianthus-ebusgo/errors"
)

type failureReportRaw struct{ err error }

func (t *failureReportRaw) ReadByte() (byte, error)   { return 0x43, t.err }
func (t *failureReportRaw) Write([]byte) (int, error) { return 1, t.err }
func (t *failureReportRaw) Close() error              { return t.err }

type failureReportStream struct{ *failureReportRaw }

var failureReportEvent = StreamEvent{Kind: StreamEventByte, Byte: 0xaa, WasEscaped: true}

func (t *failureReportStream) ReadEvent() (StreamEvent, error) { return failureReportEvent, t.err }

func TestFailureReportActiveFirstClosedOperation(t *testing.T) {
	operations := map[string]func(RawTransport) error{
		"read byte": func(raw RawTransport) error {
			value, err := raw.ReadByte()
			if value != 0x43 {
				return fmt.Errorf("read byte = %x: %v", value, err)
			}
			return err
		},
		"write": func(raw RawTransport) error {
			count, err := raw.Write([]byte{0x43, 0x24})
			if count != 1 {
				return fmt.Errorf("write count = %d: %v", count, err)
			}
			return err
		},
		"read event": func(raw RawTransport) error {
			event, err := raw.(StreamEventReader).ReadEvent()
			if event != failureReportEvent {
				return fmt.Errorf("read event = %+v: %v", event, err)
			}
			return err
		},
	}
	for name, operation := range operations {
		t.Run(name, func(t *testing.T) {
			raw := &failureReportStream{&failureReportRaw{}}
			calls := 0
			closed := fmt.Errorf("operation: %w", ebuserrors.ErrTransportClosed)
			wrapped := WithFailureReport(raw, func(trigger LossTrigger, err error) {
				calls++
				if trigger != "transport_closed" || err != closed {
					t.Errorf("report = (%q, %v), want (transport_closed, %v)", trigger, err, closed)
				}
			})
			for _, err := range []error{nil, io.ErrUnexpectedEOF, ebuserrors.ErrAdapterReset} {
				raw.err = err
				if got := operation(wrapped); got != err || calls != 0 {
					t.Fatalf("operation = %v, reports = %d, want unchanged %v and no report", got, calls, err)
				}
			}
			raw.err = closed
			if got := operation(wrapped); got != closed || calls != 1 {
				t.Fatalf("operation = %v, reports = %d, want unchanged closed error and one report", got, calls)
			}
			for _, later := range operations {
				if got := later(wrapped); got != closed {
					t.Errorf("later operation = %v, want unchanged closed error", got)
				}
			}
			if calls != 1 {
				t.Errorf("reports = %d, want 1", calls)
			}
		})
	}
}

type explicitFailureTrigger struct {
	trigger LossTrigger
	cause   error
}

func (e explicitFailureTrigger) LossTrigger() LossTrigger { return e.trigger }
func (e explicitFailureTrigger) Error() string            { return e.cause.Error() }
func (e explicitFailureTrigger) Unwrap() error            { return e.cause }

func TestLossTriggerOf(t *testing.T) {
	closed := ebuserrors.ErrTransportClosed
	reset := ebuserrors.ErrAdapterReset
	for _, test := range []struct {
		name string
		err  error
		want LossTrigger
	}{
		{"closed", fmt.Errorf("read: %w", closed), "transport_closed"},
		{"reset", fmt.Errorf("read: %w", reset), "adapter_connection_lost"},
		{"closed with reset", errors.Join(closed, reset), "adapter_connection_lost"},
		{"explicit proxy", fmt.Errorf("listener: %w", explicitFailureTrigger{"proxy_listener_failed", reset}), "proxy_listener_failed"},
		{"invalid explicit trigger", explicitFailureTrigger{"other", reset}, "adapter_connection_lost"},
		{"provider", io.ErrUnexpectedEOF, "provider_failed"},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := LossTriggerOf(test.err); got != test.want {
				t.Errorf("LossTriggerOf(%v) = %q, want %q", test.err, got, test.want)
			}
		})
	}
}

func TestFailureReportClassifiesJoinedCloseAndReset(t *testing.T) {
	cause := errors.Join(ebuserrors.ErrTransportClosed, fmt.Errorf("read: %w", ebuserrors.ErrAdapterReset))
	raw := &failureReportRaw{cause}
	var trigger LossTrigger
	wrapped := WithFailureReport(raw, func(got LossTrigger, err error) {
		trigger = got
		if err != cause {
			t.Errorf("reported %v, want the original error %v", err, cause)
		}
	})
	if _, err := wrapped.ReadByte(); err != cause || trigger != "adapter_connection_lost" {
		t.Errorf("read error = %v, trigger = %q, want original error and adapter_connection_lost", err, trigger)
	}
}

type failureReportContextStream struct {
	*failureReportStream
	read func(context.Context) error
}

func (t *failureReportContextStream) ReadByteContext(ctx context.Context) (byte, error) {
	return 0x24, t.read(ctx)
}

func (t *failureReportContextStream) ReadEventContext(ctx context.Context) (StreamEvent, error) {
	return failureReportEvent, t.read(ctx)
}

func TestPassiveFailureReportFiltersEachRead(t *testing.T) {
	for _, test := range []struct {
		name string
		read func(RawTransport, context.Context) error
	}{
		{"byte", func(raw RawTransport, ctx context.Context) error {
			value, err := raw.(byteContextReader).ReadByteContext(ctx)
			if value != 0x24 {
				return fmt.Errorf("context read byte = %x: %v", value, err)
			}
			return err
		}},
		{"event", func(raw RawTransport, ctx context.Context) error {
			event, err := raw.(eventContextReader).ReadEventContext(ctx)
			if event != failureReportEvent {
				return fmt.Errorf("context read event = %+v: %v", event, err)
			}
			return err
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			raw := &failureReportContextStream{failureReportStream: &failureReportStream{&failureReportRaw{ebuserrors.ErrTransportClosed}}}
			calls := 0
			wrapped := WithPassiveFailureReport(raw, func(trigger LossTrigger, err error) {
				calls++
				if trigger != "provider_failed" || err != io.ErrUnexpectedEOF {
					t.Errorf("report = (%q, %v), want (provider_failed, unexpected EOF)", trigger, err)
				}
			})
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			for _, ignored := range []error{context.Canceled, context.DeadlineExceeded, ebuserrors.ErrTimeout, ErrDriverUnavailable, ErrStaleDriverGeneration} {
				err := errors.Join(ebuserrors.ErrTransportClosed, ignored)
				raw.read = func(readCtx context.Context) error {
					if readCtx != ctx {
						t.Fatal("read context was changed")
					}
					return err
				}
				if got := test.read(wrapped, ctx); got != err || calls != 0 {
					t.Fatalf("read = %v, reports = %d, want unchanged %v and no report", got, calls, err)
				}
			}
			raw.read = func(context.Context) error {
				cancel()
				return io.ErrUnexpectedEOF
			}
			if err := test.read(wrapped, ctx); err != io.ErrUnexpectedEOF || calls != 0 {
				t.Fatalf("read canceled during call = %v, reports = %d, want unexpected EOF and no report", err, calls)
			}
			expired, stop := context.WithDeadline(context.Background(), time.Time{})
			defer stop()
			if err := test.read(wrapped, expired); err != io.ErrUnexpectedEOF || calls != 0 {
				t.Fatalf("read after deadline = %v, reports = %d, want unexpected EOF and no report", err, calls)
			}
			if n, err := wrapped.Write([]byte{0x43}); n != 1 || err != raw.err {
				t.Errorf("passive Write = (%d, %v), want (1, %v)", n, err, raw.err)
			}
			if err := wrapped.Close(); err != raw.err || calls != 0 {
				t.Fatalf("passive Close = %v, reports = %d, want %v and no report", err, calls, raw.err)
			}
			if err := test.read(wrapped, context.Background()); err != io.ErrUnexpectedEOF || calls != 1 {
				t.Fatalf("live read = %v, reports = %d, want unexpected EOF and one report", err, calls)
			}
			_, _ = wrapped.ReadByte()
			_, _ = wrapped.(StreamEventReader).ReadEvent()
			if calls != 1 {
				t.Errorf("reports = %d, want one across all read methods", calls)
			}
		})
	}
}

func TestFailureReportConcurrentReadsAndWrites(t *testing.T) {
	raw := &failureReportRaw{ebuserrors.ErrTransportClosed}
	var readReports, writeReports atomic.Int32
	first := WithFailureReport(raw, func(LossTrigger, error) { readReports.Add(1) })
	second := WithFailureReport(raw, func(LossTrigger, error) { writeReports.Add(1) })
	var done sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < 16; i++ {
		done.Add(1)
		go func() {
			defer done.Done()
			<-start
			_, _ = first.ReadByte()
			_, _ = second.Write(nil)
		}()
	}
	close(start)
	done.Wait()
	if reads, writes := readReports.Load(), writeReports.Load(); reads != 1 || writes != 1 {
		t.Errorf("read and write wrapper reports = (%d, %d), want (1, 1)", reads, writes)
	}
}

func TestPassiveFailureReportContextlessRead(t *testing.T) {
	for _, useEvent := range []bool{false, true} {
		raw := &failureReportStream{&failureReportRaw{io.EOF}}
		calls := 0
		wrapped := WithPassiveFailureReport(raw, func(trigger LossTrigger, err error) {
			calls++
			if trigger != "provider_failed" || err != io.EOF {
				t.Errorf("report = (%q, %v), want (provider_failed, EOF)", trigger, err)
			}
		})
		if useEvent {
			_, _ = wrapped.(StreamEventReader).ReadEvent()
		} else {
			_, _ = wrapped.ReadByte()
		}
		if calls != 1 {
			t.Errorf("contextless read with useEvent=%t produced %d reports, want 1", useEvent, calls)
		}
	}
}

func TestPassiveFailureReportReportsFirstENHReadError(t *testing.T) {
	desynced := newSSTConn(sstChunk{data: []byte{0x85}})
	dial, reconnected := sstDialINIT()
	reset := sstReset(0x00)
	for _, test := range []struct {
		name      string
		raw       *ENHTransport
		recovered *sstConn
		read      func(RawTransport) error
		wantErr   error
		want      LossTrigger
	}{
		{"parser desync", NewENHTransport(desynced, 0, 0), desynced, func(raw RawTransport) error {
			_, err := raw.(StreamEventReader).ReadEvent()
			return err
		}, ebuserrors.ErrInvalidPayload, LossTriggerProviderFailed},
		{"adapter reset", NewENHTransport(newSSTConn(sstChunk{data: reset[:]}), 0, 0, WithDialFunc(dial)), reconnected, func(raw RawTransport) error {
			_, err := raw.ReadByte()
			return err
		}, ebuserrors.ErrAdapterReset, LossTriggerAdapterConnectionLost},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Cleanup(func() { _ = test.raw.Close() })
			var calls int
			var trigger LossTrigger
			var reported error
			wrapped := WithPassiveFailureReport(test.raw, func(got LossTrigger, err error) {
				calls++
				trigger, reported = got, err
			})
			firstErr := test.read(wrapped)
			if !errors.Is(firstErr, test.wantErr) {
				t.Fatalf("read error = %v, want %v", firstErr, test.wantErr)
			}
			if calls != 1 || trigger != test.want || reported != firstErr {
				t.Errorf("first read = %v, reports = %d, report = (%q, %v), want one %q report with the read error", firstErr, calls, trigger, reported, test.want)
			}
			test.recovered.push(sstChunk{data: []byte{0x42}})
			if value, err := wrapped.ReadByte(); value != 0x42 || err != nil {
				t.Fatalf("read after recovery = (%x, %v), want (42, nil)", value, err)
			}
			test.recovered.push(sstChunk{err: io.EOF})
			if err := test.read(wrapped); !errors.Is(err, ebuserrors.ErrTransportClosed) || calls != 1 || trigger != test.want || reported != firstErr {
				t.Errorf("terminal read = %v, reports = %d, last report = (%q, %v), want closed error and only the original %q report", err, calls, trigger, reported, test.want)
			}
			test.recovered.push(sstChunk{err: io.EOF})
			if err := test.read(wrapped); !errors.Is(err, ebuserrors.ErrTransportClosed) || calls != 1 {
				t.Errorf("later terminal read = %v, reports = %d, want closed error and one total report", err, calls)
			}
		})
	}
}

func TestPassiveFailureReportClassifiesReadErrors(t *testing.T) {
	for _, test := range []struct {
		cause error
		want  LossTrigger
	}{
		{ebuserrors.ErrInvalidPayload, LossTriggerProviderFailed},
		{ebuserrors.ErrAdapterReset, LossTriggerAdapterConnectionLost},
		{fmt.Errorf("read: %w", ebuserrors.ErrAdapterReset), LossTriggerAdapterConnectionLost},
		{errors.Join(ebuserrors.ErrTransportClosed, ebuserrors.ErrInvalidPayload), LossTriggerTransportClosed},
		{errors.Join(ebuserrors.ErrTransportClosed, ebuserrors.ErrAdapterReset), LossTriggerAdapterConnectionLost},
	} {
		raw := &failureReportRaw{test.cause}
		var trigger LossTrigger
		wrapped := WithPassiveFailureReport(raw, func(got LossTrigger, err error) {
			trigger = got
			if err != test.cause {
				t.Errorf("reported %v, want the original error %v", err, test.cause)
			}
		})
		if _, err := wrapped.ReadByte(); err != test.cause || trigger != test.want {
			t.Errorf("read error = %v, trigger = %q, want original error and %q", err, trigger, test.want)
		}
	}
}

type failureReportArbitrating struct {
	*failureReportStream
	initiator byte
	infoID    AdapterInfoID
}

func (t *failureReportArbitrating) BytesAreUnescaped() bool      { return false }
func (t *failureReportArbitrating) ArbitrationSendsSource() bool { return false }
func (t *failureReportArbitrating) ReadByteWithEscape() (byte, bool, error) {
	return 0xaa, true, t.err
}
func (t *failureReportArbitrating) StartArbitration(initiator byte) error {
	t.initiator = initiator
	return t.err
}
func (t *failureReportArbitrating) RequestInfo(id AdapterInfoID) ([]byte, error) {
	t.infoID = id
	return []byte{0x24}, t.err
}

type failureReportEnhanced struct {
	*failureReportArbitrating
	reconnections int
	response      []byte
}

func (t *failureReportEnhanced) Reconnect() error {
	t.reconnections++
	return t.err
}
func (t *failureReportEnhanced) SendResponderBytes(payload []byte) (int, error) {
	t.response = payload
	return 1, t.err
}
func (t *failureReportEnhanced) PostGrantWindowExpiredCount() uint64 { return 42 }

type failureReportAdapterDirect struct {
	*failureReportArbitrating
	signaled bool
	token    uint64
	decision CollisionRecoveryDecision
}

func (t *failureReportAdapterDirect) SignalNextWriteIsStructuralSyn() { t.signaled = true }
func (t *failureReportAdapterDirect) CollisionRecoveryToken() uint64  { return 23 }
func (t *failureReportAdapterDirect) CompleteCollisionRecovery(token uint64, decision CollisionRecoveryDecision) {
	t.token, t.decision = token, decision
}

func TestFailureReportKeepsOptionalInterfacesPerFamily(t *testing.T) {
	for name, wrap := range map[string]func(RawTransport, func(LossTrigger, error)) RawTransport{
		"active": WithFailureReport, "passive": WithPassiveFailureReport,
	} {
		t.Run(name, func(t *testing.T) {
			report := func(trigger LossTrigger, err error) { t.Errorf("unexpected report (%q, %v)", trigger, err) }
			plain := &failureReportRaw{}
			arbitrating := &failureReportArbitrating{failureReportStream: &failureReportStream{plain}}
			enhanced := &failureReportEnhanced{failureReportArbitrating: arbitrating}
			direct := &failureReportAdapterDirect{failureReportArbitrating: arbitrating}
			directShape := struct {
				RawTransport
				adapterDirectReportingTransport
			}{direct, direct}
			contextStream := &failureReportContextStream{failureReportStream: arbitrating.failureReportStream}
			for family, raw := range map[string]RawTransport{
				"plain": plain, "plain TCP": &TCPPlainTransport{}, "plain UDP": &UDPPlainTransport{}, "command bridge": &EbusdTCPTransport{},
				"enhanced": enhanced, "adapter-direct": directShape, "adapter-direct with collision recovery": direct, "enhanced adapter": &ENHTransport{},
				"plain passive": struct {
					RawTransport
					byteContextReader
				}{plain, contextStream},
				"enhanced passive": struct {
					*failureReportContextStream
					EscapeAware
				}{contextStream, arbitrating},
				"logical contextual byte reader": struct {
					RawTransport
					EscapeAware
					byteContextReader
				}{plain, arbitrating, contextStream},
				"logical contextual event reader": struct {
					RawTransport
					EscapeAware
					eventContextReader
				}{plain, arbitrating, contextStream},
				"logical contextual byte and event reader": struct {
					RawTransport
					EscapeAware
					byteContextReader
					eventContextReader
				}{plain, arbitrating, contextStream, contextStream},
			} {
				t.Run(family, func(t *testing.T) {
					wrapped := wrap(raw, report)
					checkFailureReportShape(t, raw, wrapped)
					if raw == enhanced || raw == directShape || raw == direct {
						bus := wrapped.(arbitratingTransport)
						if bus.BytesAreUnescaped() || bus.ArbitrationSendsSource() {
							t.Error("wrapper changed delegated capability values")
						}
						if value, escaped, err := bus.ReadByteWithEscape(); value != 0xaa || !escaped || err != nil {
							t.Errorf("ReadByteWithEscape = (%x, %v, %v)", value, escaped, err)
						}
						if err := bus.StartArbitration(0x43); err != nil || arbitrating.initiator != 0x43 {
							t.Errorf("arbitration initiator = %x, err = %v", arbitrating.initiator, err)
						}
						if data, err := bus.RequestInfo(7); len(data) != 1 || data[0] != 0x24 || err != nil || arbitrating.infoID != 7 {
							t.Errorf("info id = %d, data = %x, err = %v", arbitrating.infoID, data, err)
						}
					}
					if raw == enhanced {
						bus := wrapped.(enhancedReportingTransport)
						if err := bus.Reconnect(); err != nil || enhanced.reconnections != 1 {
							t.Errorf("reconnect count = %d, err = %v", enhanced.reconnections, err)
						}
						payload := []byte{0x43, 0x24}
						if n, err := bus.SendResponderBytes(payload); n != 1 || err != nil || !bytes.Equal(enhanced.response, payload) {
							t.Errorf("response = %x, count = %d, err = %v", enhanced.response, n, err)
						}
						if count := bus.PostGrantWindowExpiredCount(); count != 42 {
							t.Errorf("post-grant expiry count = %d, want 42", count)
						}
					}
					if signaler, ok := wrapped.(StructuralWriteSignaler); ok {
						direct.signaled = false
						signaler.SignalNextWriteIsStructuralSyn()
						if !direct.signaled {
							t.Error("structural SYN signal did not reach raw transport immediately")
						}
					}
					if raw == direct {
						recovery := wrapped.(CollisionRecoveryLifecycle)
						if token := recovery.CollisionRecoveryToken(); token != 23 {
							t.Errorf("collision recovery token = %d, want 23", token)
						}
						for _, call := range []struct {
							token    uint64
							decision CollisionRecoveryDecision
						}{{23, CollisionRecoveryAbandon}, {24, CollisionRecoveryAbandon}, {23, CollisionRecoveryRetry}} {
							recovery.CompleteCollisionRecovery(call.token, call.decision)
							if direct.token != call.token || direct.decision != call.decision {
								t.Errorf("collision recovery finalization = (%d, %d), want (%d, %d)", direct.token, direct.decision, call.token, call.decision)
							}
						}
					}
				})
			}
		})
	}
}

func checkFailureReportShape(t *testing.T, raw, wrapped RawTransport) {
	t.Helper()
	for name, implements := range map[string]func(RawTransport) bool{
		"EscapeAware":                    func(t RawTransport) bool { _, ok := t.(EscapeAware); return ok },
		"EscapeFlaggedReader":            func(t RawTransport) bool { _, ok := t.(EscapeFlaggedReader); return ok },
		"StreamEventReader":              func(t RawTransport) bool { _, ok := t.(StreamEventReader); return ok },
		"StartArbitration":               func(t RawTransport) bool { _, ok := t.(interface{ StartArbitration(byte) error }); return ok },
		"ArbitrationSendsSource":         func(t RawTransport) bool { _, ok := t.(interface{ ArbitrationSendsSource() bool }); return ok },
		"InfoRequester":                  func(t RawTransport) bool { _, ok := t.(InfoRequester); return ok },
		"Reconnectable":                  func(t RawTransport) bool { _, ok := t.(Reconnectable); return ok },
		"ResponderTransport":             func(t RawTransport) bool { _, ok := t.(ResponderTransport); return ok },
		"PostGrantWindowExpiredReporter": func(t RawTransport) bool { _, ok := t.(PostGrantWindowExpiredReporter); return ok },
		"StructuralWriteSignaler":        func(t RawTransport) bool { _, ok := t.(StructuralWriteSignaler); return ok },
		"CollisionRecoveryLifecycle":     func(t RawTransport) bool { _, ok := t.(CollisionRecoveryLifecycle); return ok },
		"RawSymbolStreamReader":          func(t RawTransport) bool { _, ok := t.(RawSymbolStreamReader); return ok },
		"BaudObservability":              func(t RawTransport) bool { _, ok := t.(BaudObservability); return ok },
		"RequestStart":                   func(t RawTransport) bool { _, ok := t.(interface{ RequestStart(byte) error }); return ok },
		"ReadByteContext":                func(t RawTransport) bool { _, ok := t.(byteContextReader); return ok },
		"ReadEventContext":               func(t RawTransport) bool { _, ok := t.(eventContextReader); return ok },
	} {
		if got, want := implements(wrapped), implements(raw); got != want {
			t.Errorf("optional interface %s is %v, want %v", name, got, want)
		}
	}
}
