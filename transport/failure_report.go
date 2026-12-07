package transport

import (
	"context"
	"errors"
	"sync/atomic"

	ebuserrors "github.com/Project-Helianthus/helianthus-ebusgo/errors"
)

// LossTrigger identifies the signal that reported a transport failure.
type LossTrigger string

const (
	LossTriggerAdapterConnectionLost LossTrigger = "adapter_connection_lost"
	LossTriggerProxyListenerFailed   LossTrigger = "proxy_listener_failed"
	LossTriggerTransportClosed       LossTrigger = "transport_closed"
	LossTriggerProviderFailed        LossTrigger = "provider_failed"
)

// LossTriggerOf classifies an error. An error that implements
// LossTrigger() LossTrigger can supply an explicit trigger.
func LossTriggerOf(err error) LossTrigger {
	var loss interface{ LossTrigger() LossTrigger }
	if errors.As(err, &loss) {
		switch trigger := loss.LossTrigger(); trigger {
		case LossTriggerAdapterConnectionLost, LossTriggerProxyListenerFailed,
			LossTriggerTransportClosed, LossTriggerProviderFailed:
			return trigger
		}
	}
	switch {
	case errors.Is(err, ebuserrors.ErrAdapterReset):
		return LossTriggerAdapterConnectionLost
	case errors.Is(err, ebuserrors.ErrTransportClosed):
		return LossTriggerTransportClosed
	default:
		return LossTriggerProviderFailed
	}
}

// WithFailureReport calls report synchronously on the first operation that
// returns ErrTransportClosed, including wrapped errors. It forwards the
// operation's result unchanged.
func WithFailureReport(raw RawTransport, report func(LossTrigger, error)) RawTransport {
	return wrapFailureReport(raw, report, false)
}

// WithPassiveFailureReport calls report synchronously on the first terminal
// read error. It ignores cancellation, timeouts, driver unavailability and
// stale generations. Invalid payloads and adapter resets are recoverable
// unless the error also indicates a closed transport. Context-aware reads
// are ignored if their context has ended when the error is observed.
func WithPassiveFailureReport(raw RawTransport, report func(LossTrigger, error)) RawTransport {
	return wrapFailureReport(raw, report, true)
}

type failureReportingTransport struct {
	RawTransport
	report   func(LossTrigger, error)
	passive  bool
	reported atomic.Bool
}

func (t *failureReportingTransport) callFailed(err error) {
	if !t.passive && errors.Is(err, ebuserrors.ErrTransportClosed) {
		t.reportFailure(err)
	}
}

func (t *failureReportingTransport) readFailed(ctx context.Context, err error) {
	if !t.passive {
		t.callFailed(err)
		return
	}
	if err == nil || (ctx != nil && ctx.Err() != nil) ||
		errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, ebuserrors.ErrTimeout) || errors.Is(err, ErrDriverUnavailable) ||
		errors.Is(err, ErrStaleDriverGeneration) {
		return
	}
	if (errors.Is(err, ebuserrors.ErrInvalidPayload) || errors.Is(err, ebuserrors.ErrAdapterReset)) &&
		!errors.Is(err, ebuserrors.ErrTransportClosed) {
		return
	}
	t.reportFailure(err)
}

func (t *failureReportingTransport) reportFailure(err error) {
	if t.reported.CompareAndSwap(false, true) {
		t.report(LossTriggerOf(err), err)
	}
}

func (t *failureReportingTransport) ReadByte() (byte, error) {
	value, err := t.RawTransport.ReadByte()
	t.readFailed(nil, err)
	return value, err
}

func (t *failureReportingTransport) Write(payload []byte) (int, error) {
	written, err := t.RawTransport.Write(payload)
	t.callFailed(err)
	return written, err
}

func (t *failureReportingTransport) Close() error {
	err := t.RawTransport.Close()
	t.callFailed(err)
	return err
}

type streamFailureReportingTransport struct {
	*failureReportingTransport
	reader StreamEventReader
}

func (t *streamFailureReportingTransport) ReadEvent() (StreamEvent, error) {
	event, err := t.reader.ReadEvent()
	t.readFailed(nil, err)
	return event, err
}

type byteContextReader interface {
	ReadByteContext(context.Context) (byte, error)
}

type eventContextReader interface {
	ReadEventContext(context.Context) (StreamEvent, error)
}

type byteContextFailureReporter struct{ transport *failureReportingTransport }

func (t byteContextFailureReporter) ReadByteContext(ctx context.Context) (byte, error) {
	value, err := t.transport.RawTransport.(byteContextReader).ReadByteContext(ctx)
	t.transport.readFailed(ctx, err)
	return value, err
}

type eventContextFailureReporter struct{ transport *failureReportingTransport }

func (t eventContextFailureReporter) ReadEventContext(ctx context.Context) (StreamEvent, error) {
	event, err := t.transport.RawTransport.(eventContextReader).ReadEventContext(ctx)
	t.transport.readFailed(ctx, err)
	return event, err
}

type arbitratingTransport interface {
	EscapeAware
	EscapeFlaggedReader
	StreamEventReader
	InfoRequester
	StartArbitration(byte) error
	ArbitrationSendsSource() bool
}

type arbitratingFailureReportingTransport struct {
	*streamFailureReportingTransport
	raw arbitratingTransport
}

func (t *arbitratingFailureReportingTransport) BytesAreUnescaped() bool {
	return t.raw.BytesAreUnescaped()
}

func (t *arbitratingFailureReportingTransport) ArbitrationSendsSource() bool {
	return t.raw.ArbitrationSendsSource()
}

func (t *arbitratingFailureReportingTransport) ReadByteWithEscape() (byte, bool, error) {
	value, escaped, err := t.raw.ReadByteWithEscape()
	t.readFailed(nil, err)
	return value, escaped, err
}

func (t *arbitratingFailureReportingTransport) StartArbitration(initiator byte) error {
	err := t.raw.StartArbitration(initiator)
	t.callFailed(err)
	return err
}

func (t *arbitratingFailureReportingTransport) RequestInfo(id AdapterInfoID) ([]byte, error) {
	data, err := t.raw.RequestInfo(id)
	t.callFailed(err)
	return data, err
}

type enhancedReportingTransport interface {
	arbitratingTransport
	Reconnectable
	ResponderTransport
	PostGrantWindowExpiredReporter
}

type enhancedFailureReportingTransport struct {
	*arbitratingFailureReportingTransport
	raw enhancedReportingTransport
}

func (t *enhancedFailureReportingTransport) Reconnect() error {
	err := t.raw.Reconnect()
	t.callFailed(err)
	return err
}

func (t *enhancedFailureReportingTransport) SendResponderBytes(payload []byte) (int, error) {
	written, err := t.raw.SendResponderBytes(payload)
	t.callFailed(err)
	return written, err
}

func (t *enhancedFailureReportingTransport) PostGrantWindowExpiredCount() uint64 {
	return t.raw.PostGrantWindowExpiredCount()
}

type adapterDirectReportingTransport interface {
	arbitratingTransport
	StructuralWriteSignaler
}

type enhancedStreamTransport interface {
	enhancedReportingTransport
	RawSymbolStreamReader
	BaudObservability
	RequestStart(byte) error
}

type enhancedStreamFailureReportingTransport struct {
	*enhancedFailureReportingTransport
	BaudObservability
	raw enhancedStreamTransport
}

func (t *enhancedStreamFailureReportingTransport) ReadEventWithRawSymbol() (StreamEvent, byte, bool, error) {
	event, symbol, present, err := t.raw.ReadEventWithRawSymbol()
	t.readFailed(nil, err)
	return event, symbol, present, err
}

func (t *enhancedStreamFailureReportingTransport) RequestStart(initiator byte) error {
	err := t.raw.RequestStart(initiator)
	t.callFailed(err)
	return err
}

func wrapFailureReport(raw RawTransport, report func(LossTrigger, error), passive bool) RawTransport {
	if raw == nil || report == nil {
		return raw
	}
	base := &failureReportingTransport{RawTransport: raw, report: report, passive: passive}
	if reader, ok := raw.(StreamEventReader); ok {
		stream := &streamFailureReportingTransport{failureReportingTransport: base, reader: reader}
		if arbitration, ok := raw.(arbitratingTransport); ok {
			bus := &arbitratingFailureReportingTransport{streamFailureReportingTransport: stream, raw: arbitration}
			switch raw := raw.(type) {
			case interface {
				adapterDirectReportingTransport
				CollisionRecoveryLifecycle
			}:
				return struct {
					*arbitratingFailureReportingTransport
					StructuralWriteSignaler
					CollisionRecoveryLifecycle
				}{bus, raw, raw}
			case adapterDirectReportingTransport:
				return struct {
					*arbitratingFailureReportingTransport
					StructuralWriteSignaler
				}{bus, raw}
			case enhancedStreamTransport:
				enhanced := &enhancedFailureReportingTransport{arbitratingFailureReportingTransport: bus, raw: raw}
				return &enhancedStreamFailureReportingTransport{enhancedFailureReportingTransport: enhanced, BaudObservability: raw, raw: raw}
			case enhancedReportingTransport:
				return &enhancedFailureReportingTransport{arbitratingFailureReportingTransport: bus, raw: raw}
			}
			return bus
		}
		return wrapStreamFailureReport(stream)
	}
	return wrapContextFailureReport(base)
}

func wrapContextFailureReport(base *failureReportingTransport) RawTransport {
	byteContext := byteContextFailureReporter{base}
	eventContext := eventContextFailureReporter{base}
	switch raw := base.RawTransport.(type) {
	case interface {
		EscapeAware
		byteContextReader
		eventContextReader
	}:
		return struct {
			*failureReportingTransport
			EscapeAware
			byteContextFailureReporter
			eventContextFailureReporter
		}{base, raw, byteContext, eventContext}
	case interface {
		byteContextReader
		eventContextReader
	}:
		return struct {
			*failureReportingTransport
			byteContextFailureReporter
			eventContextFailureReporter
		}{base, byteContext, eventContext}
	case interface {
		EscapeAware
		eventContextReader
	}:
		return struct {
			*failureReportingTransport
			EscapeAware
			eventContextFailureReporter
		}{base, raw, eventContext}
	case interface {
		EscapeAware
		byteContextReader
	}:
		return struct {
			*failureReportingTransport
			EscapeAware
			byteContextFailureReporter
		}{base, raw, byteContext}
	case eventContextReader:
		return struct {
			*failureReportingTransport
			eventContextFailureReporter
		}{base, eventContext}
	case byteContextReader:
		return struct {
			*failureReportingTransport
			byteContextFailureReporter
		}{base, byteContext}
	case EscapeAware:
		return struct {
			*failureReportingTransport
			EscapeAware
		}{base, raw}
	default:
		return base
	}
}

func wrapStreamFailureReport(stream *streamFailureReportingTransport) RawTransport {
	base := stream.failureReportingTransport
	byteContext := byteContextFailureReporter{base}
	eventContext := eventContextFailureReporter{base}
	switch raw := base.RawTransport.(type) {
	case interface {
		EscapeAware
		byteContextReader
		eventContextReader
	}:
		return struct {
			*streamFailureReportingTransport
			EscapeAware
			byteContextFailureReporter
			eventContextFailureReporter
		}{stream, raw, byteContext, eventContext}
	case interface {
		byteContextReader
		eventContextReader
	}:
		return struct {
			*streamFailureReportingTransport
			byteContextFailureReporter
			eventContextFailureReporter
		}{stream, byteContext, eventContext}
	case interface {
		EscapeAware
		eventContextReader
	}:
		return struct {
			*streamFailureReportingTransport
			EscapeAware
			eventContextFailureReporter
		}{stream, raw, eventContext}
	case interface {
		EscapeAware
		byteContextReader
	}:
		return struct {
			*streamFailureReportingTransport
			EscapeAware
			byteContextFailureReporter
		}{stream, raw, byteContext}
	case eventContextReader:
		return struct {
			*streamFailureReportingTransport
			eventContextFailureReporter
		}{stream, eventContext}
	case byteContextReader:
		return struct {
			*streamFailureReportingTransport
			byteContextFailureReporter
		}{stream, byteContext}
	case EscapeAware:
		return struct {
			*streamFailureReportingTransport
			EscapeAware
		}{stream, raw}
	default:
		return stream
	}
}
