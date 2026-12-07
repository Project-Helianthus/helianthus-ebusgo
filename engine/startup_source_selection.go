package engine

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
)

var ErrSourceSelectionBusInquiryUnsupported = errors.New("source address selection: inquiry not supported (InquiryEnabled=false)")

// TransportSourceSelectionPath is the startup source-selection dispatch for a transport.
type TransportSourceSelectionPath uint8

const (
	// TransportSourceSelectionCapable denotes a direct transport that
	// runs the source-address selector before sending non-explicit active frames.
	TransportSourceSelectionCapable TransportSourceSelectionPath = iota + 1

	// TransportSourceSelectionStaticFallback uses the configured source on ebusd-tcp.
	TransportSourceSelectionStaticFallback
)

type sourceSelectionBusAdapter struct {
	reconstructor  *PassiveTransactionReconstructor
	name           string
	priority       PassiveSubscriberPriority
	buffer         int
	inquiryEnabled bool
}

// NewSourceSelectionBusAdapter returns a protocol.SourceAddressSelectionBus subscribed to
// the given reconstructor with priority=NonCritical and default buffer.
func NewSourceSelectionBusAdapter(reconstructor *PassiveTransactionReconstructor, name string, inquiryEnabled bool) (protocol.SourceAddressSelectionBus, error) {
	if reconstructor == nil {
		return nil, fmt.Errorf("source address selection: reconstructor is nil")
	}
	if name == "" {
		name = "startup_source_selection_bus"
	}
	return &sourceSelectionBusAdapter{
		reconstructor:  reconstructor,
		name:           name,
		priority:       PassiveSubscriberNonCritical,
		buffer:         0,
		inquiryEnabled: inquiryEnabled,
	}, nil
}

func (a *sourceSelectionBusAdapter) Listen(ctx context.Context, onFrame func(protocol.Frame)) error {
	if ctx == nil {
		ctx = context.Background()
	}

	subscription, err := a.reconstructor.Subscribe(a.name, a.priority, a.buffer)
	if err != nil {
		return fmt.Errorf("source address selection: subscribe: %w", err)
	}
	defer subscription.Close()

	events := subscription.Events()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case event, ok := <-events:
			if !ok {
				return nil
			}
			forwardSourceSelectionBusEvent(event, onFrame)
		}
	}
}

func forwardSourceSelectionBusEvent(event PassiveClassifiedEvent, onFrame func(protocol.Frame)) {
	if onFrame == nil {
		return
	}

	switch event.Kind {
	case PassiveClassifiedEventBroadcastFrame, PassiveClassifiedEventMasterFrame:
		onFrame(event.Request)
	case PassiveClassifiedEventTransaction:
		onFrame(event.Request)
		if event.HasResponse {
			onFrame(event.Response)
		}
	}
}

func (a *sourceSelectionBusAdapter) InquiryExistence(ctx context.Context) error {
	return ErrSourceSelectionBusInquiryUnsupported
}

// ClassifyTransportSourceSelection returns the startup source-selection path for a transport.
// Unknown or empty values return zero and an error.
func ClassifyTransportSourceSelection(kind TransportProtocol) (TransportSourceSelectionPath, error) {
	switch kind {
	case TransportENH, TransportENS, TransportUDPPlain, TransportTCPPlain:
		return TransportSourceSelectionCapable, nil
	case TransportEbusdTCP:
		return TransportSourceSelectionStaticFallback, nil
	case TransportAdapterDirect:
		return 0, fmt.Errorf("source-selection bus: adapter-direct is a multiplexer, classify its underlying transport")
	case "":
		return 0, fmt.Errorf("source-selection bus: empty transport protocol")
	default:
		return 0, fmt.Errorf("source-selection bus: unknown transport protocol %q", kind)
	}
}

// ResolveSourceSelectionPath handles adapter-direct multiplexers as source-selection
// capable. The second return value indicates whether that special case applied.
// Empty and unknown protocols use the static fallback.
func ResolveSourceSelectionPath(kind TransportProtocol) (path TransportSourceSelectionPath, adapterDirectSpecialCase bool) {
	if isAdapterDirectTransportProtocol(kind) {
		return TransportSourceSelectionCapable, true
	}
	resolved, err := ClassifyTransportSourceSelection(kind)
	if err != nil {
		return TransportSourceSelectionStaticFallback, false
	}
	return resolved, false
}

// DefaultStartupSourceSelectionConfig returns the selector configuration
// for source-selection-capable direct transports.
func DefaultStartupSourceSelectionConfig() protocol.SourceAddressSelectionConfig {
	return protocol.SourceAddressSelectionConfig{
		ListenWarmup:   5 * time.Second,
		InquiryEnabled: false,
	}
}

// StartupSourceSelectionConfigWithHint adds a candidate that the selector tries first
// when hintSet is true. The selector still listens and validates the candidate.
func StartupSourceSelectionConfigWithHint(hint byte, hintSet bool) protocol.SourceAddressSelectionConfig {
	cfg := DefaultStartupSourceSelectionConfig()
	if hintSet {
		cfg.HintCandidate = hint
		cfg.HintCandidateSet = true
	}
	return cfg
}

type noObservationSourceSelectionBus struct{}

func (noObservationSourceSelectionBus) Listen(context.Context, func(protocol.Frame)) error {
	return nil
}

func (noObservationSourceSelectionBus) InquiryExistence(context.Context) error {
	return ErrSourceSelectionBusInquiryUnsupported
}

// SelectDefaultStartupSourceAddress applies the startup source-selection policy
// without passive observations.
func SelectDefaultStartupSourceAddress(ctx context.Context) (protocol.SourceAddressSelection, error) {
	cfg := DefaultStartupSourceSelectionConfig()
	cfg.ListenWarmup = time.Nanosecond
	cfg.InquiryEnabled = false
	selector := protocol.NewSourceAddressSelector(noObservationSourceSelectionBus{}, cfg)
	return selector.Select(ctx)
}
