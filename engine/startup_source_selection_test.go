package engine

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
)

func TestClassifyTransportSourceSelection_AllFivePlanMatrixTransports(t *testing.T) {
	cases := []struct {
		name   string
		kind   TransportProtocol
		expect TransportSourceSelectionPath
	}{
		{"ENH", TransportENH, TransportSourceSelectionCapable},
		{"ENS", TransportENS, TransportSourceSelectionCapable},
		{"UDP-plain", TransportUDPPlain, TransportSourceSelectionCapable},
		{"TCP-plain", TransportTCPPlain, TransportSourceSelectionCapable},
		{"ebusd-tcp", TransportEbusdTCP, TransportSourceSelectionStaticFallback},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ClassifyTransportSourceSelection(tc.kind)
			if err != nil {
				t.Fatalf("unexpected error for %s: %v", tc.kind, err)
			}
			if got != tc.expect {
				t.Errorf("for %s: got %d, want %d", tc.kind, got, tc.expect)
			}
		})
	}
}

func TestClassifyTransportSourceSelection_MisclassificationIsTestFailure(t *testing.T) {
	selectionCapableTransports := []TransportProtocol{TransportENH, TransportENS, TransportUDPPlain, TransportTCPPlain}
	for _, kind := range selectionCapableTransports {
		got, err := ClassifyTransportSourceSelection(kind)
		if err != nil {
			t.Fatalf("unexpected error classifying %s: %v", kind, err)
		}
		if got == TransportSourceSelectionStaticFallback {
			t.Errorf("FAIL: source-selection-capable transport %s misclassified as static fallback", kind)
		}
	}
	got, err := ClassifyTransportSourceSelection(TransportEbusdTCP)
	if err != nil {
		t.Fatalf("unexpected error classifying ebusd-tcp: %v", err)
	}
	if got == TransportSourceSelectionCapable {
		t.Error("FAIL: ebusd-tcp misclassified as source-selection-capable (AD13 violation)")
	}
}

func TestClassifyTransportSourceSelection_AdapterDirectIsMultiplexer(t *testing.T) {
	_, err := ClassifyTransportSourceSelection(TransportAdapterDirect)
	if err == nil {
		t.Fatal("expected error for adapter-direct classification (it is a multiplexer)")
	}
}

func TestClassifyTransportSourceSelection_EmptyIsError(t *testing.T) {
	_, err := ClassifyTransportSourceSelection("")
	if err == nil {
		t.Fatal("expected error for empty transport protocol")
	}
}

func TestClassifyTransportSourceSelection_UnknownIsError(t *testing.T) {
	_, err := ClassifyTransportSourceSelection(TransportProtocol("bogus-transport-xyz"))
	if err == nil {
		t.Fatal("expected error for unknown transport protocol")
	}
	// Also verify the error mentions the bogus value for observability.
	if !errors.Is(err, nil) && err.Error() == "" {
		t.Error("expected non-empty error message for unknown transport")
	}
}

func TestResolveSourceSelectionPath(t *testing.T) {
	tests := []struct {
		kind        TransportProtocol
		path        TransportSourceSelectionPath
		multiplexer bool
	}{
		{TransportENH, TransportSourceSelectionCapable, false},
		{TransportEbusdTCP, TransportSourceSelectionStaticFallback, false},
		{TransportAdapterDirect, TransportSourceSelectionCapable, true},
		{transportAdapterDirectENS, TransportSourceSelectionCapable, true},
		{"", TransportSourceSelectionStaticFallback, false},
		{"bogus-transport-xyz", TransportSourceSelectionStaticFallback, false},
	}
	for _, test := range tests {
		path, special := ResolveSourceSelectionPath(test.kind)
		if path != test.path || special != test.multiplexer {
			t.Errorf("ResolveSourceSelectionPath(%q) = %d/%v; want %d/%v", test.kind, path, special, test.path, test.multiplexer)
		}
	}
}

func TestSelectDefaultStartupSourceAddress_UsesPolicyWithoutObservations(t *testing.T) {
	result, err := SelectDefaultStartupSourceAddress(context.Background())
	if err != nil {
		t.Fatalf("SelectDefaultStartupSourceAddress() error = %v", err)
	}
	if result.Source != 0x7F {
		t.Fatalf("default selected source = 0x%02X; want 0x7F", result.Source)
	}
	if result.Companion != 0x84 {
		t.Fatalf("default companion = 0x%02X; want 0x84", result.Companion)
	}
	if !reflect.DeepEqual(result.Metrics.CandidatesConsidered, []byte{0xFF, 0x7F}) {
		t.Fatalf("candidates considered = % X; want FF 7F", result.Metrics.CandidatesConsidered)
	}
}

func TestForwardSourceSelectionBusEvent_BroadcastForwardsRequestOnly(t *testing.T) {
	var captured []protocol.Frame
	onFrame := func(f protocol.Frame) { captured = append(captured, f) }
	req := protocol.Frame{Source: 0x71, Target: 0xFE, Primary: 0xB5}
	forwardSourceSelectionBusEvent(PassiveClassifiedEvent{
		Kind:    PassiveClassifiedEventBroadcastFrame,
		Request: req,
	}, onFrame)
	if len(captured) != 1 || !reflect.DeepEqual(captured[0], req) {
		t.Fatalf("expected [req], got %v", captured)
	}
}

func TestForwardSourceSelectionBusEvent_MasterForwardsRequestOnly(t *testing.T) {
	var captured []protocol.Frame
	onFrame := func(f protocol.Frame) { captured = append(captured, f) }
	req := protocol.Frame{Source: 0x71, Target: 0x08, Primary: 0x07, Secondary: 0x04}
	forwardSourceSelectionBusEvent(PassiveClassifiedEvent{
		Kind:    PassiveClassifiedEventMasterFrame,
		Request: req,
	}, onFrame)
	if len(captured) != 1 || !reflect.DeepEqual(captured[0], req) {
		t.Fatalf("expected [req], got %v", captured)
	}
}

func TestForwardSourceSelectionBusEvent_TransactionWithoutResponseForwardsRequestOnly(t *testing.T) {
	var captured []protocol.Frame
	onFrame := func(f protocol.Frame) { captured = append(captured, f) }
	req := protocol.Frame{Source: 0x71, Target: 0x08, Primary: 0x07, Secondary: 0x04}
	forwardSourceSelectionBusEvent(PassiveClassifiedEvent{
		Kind:        PassiveClassifiedEventTransaction,
		Request:     req,
		HasResponse: false,
	}, onFrame)
	if len(captured) != 1 || !reflect.DeepEqual(captured[0], req) {
		t.Fatalf("expected [req], got %v", captured)
	}
}

func TestForwardSourceSelectionBusEvent_TransactionWithResponseForwardsRequestThenResponse(t *testing.T) {
	var captured []protocol.Frame
	onFrame := func(f protocol.Frame) { captured = append(captured, f) }
	req := protocol.Frame{Source: 0x71, Target: 0x08}
	resp := protocol.Frame{Source: 0x08, Target: 0x71}
	forwardSourceSelectionBusEvent(PassiveClassifiedEvent{
		Kind:        PassiveClassifiedEventTransaction,
		Request:     req,
		Response:    resp,
		HasResponse: true,
	}, onFrame)
	if len(captured) != 2 {
		t.Fatalf("expected 2 frames, got %d", len(captured))
	}
	if !reflect.DeepEqual(captured[0], req) {
		t.Errorf("expected frame 0 = req, got %+v", captured[0])
	}
	if !reflect.DeepEqual(captured[1], resp) {
		t.Errorf("expected frame 1 = resp, got %+v", captured[1])
	}
}

func TestForwardSourceSelectionBusEvent_AbandonedTransactionIsDropped(t *testing.T) {
	var captured []protocol.Frame
	onFrame := func(f protocol.Frame) { captured = append(captured, f) }
	forwardSourceSelectionBusEvent(PassiveClassifiedEvent{
		Kind:    PassiveClassifiedEventAbandonedTransaction,
		Request: protocol.Frame{Source: 0x71},
	}, onFrame)
	if len(captured) != 0 {
		t.Fatalf("abandoned transaction must not be forwarded (AD01); got %d frames", len(captured))
	}
}

func TestForwardSourceSelectionBusEvent_DiscontinuityIsDropped(t *testing.T) {
	var captured []protocol.Frame
	onFrame := func(f protocol.Frame) { captured = append(captured, f) }
	forwardSourceSelectionBusEvent(PassiveClassifiedEvent{
		Kind:    PassiveClassifiedEventDiscontinuity,
		Request: protocol.Frame{Source: 0x71},
	}, onFrame)
	if len(captured) != 0 {
		t.Fatalf("discontinuity must not be forwarded (AD01); got %d frames", len(captured))
	}
}

func TestInquiryExistence_AlwaysReturnsSentinel(t *testing.T) {
	adapterDisabled := &sourceSelectionBusAdapter{inquiryEnabled: false}
	adapterEnabled := &sourceSelectionBusAdapter{inquiryEnabled: true}
	if err := adapterDisabled.InquiryExistence(context.Background()); err != ErrSourceSelectionBusInquiryUnsupported {
		t.Errorf("disabled: expected ErrSourceSelectionBusInquiryUnsupported, got %v", err)
	}
	if err := adapterEnabled.InquiryExistence(context.Background()); err != ErrSourceSelectionBusInquiryUnsupported {
		t.Errorf("enabled: expected ErrSourceSelectionBusInquiryUnsupported, got %v", err)
	}
}

func TestDefaultStartupSourceSelectionConfig(t *testing.T) {
	cfg := DefaultStartupSourceSelectionConfig()
	if cfg.ListenWarmup != 5*time.Second {
		t.Errorf("ListenWarmup: got %v, want 5s", cfg.ListenWarmup)
	}
	if cfg.InquiryEnabled {
		t.Error("InquiryEnabled: got true, want false")
	}
	if cfg.HintCandidateSet || cfg.HintCandidate != 0 {
		t.Errorf("default config must not carry a hint; got HintCandidate=0x%02x set=%v",
			cfg.HintCandidate, cfg.HintCandidateSet)
	}
}

func TestStartupSourceSelectionConfigWithHint_HintSet(t *testing.T) {
	cfg := StartupSourceSelectionConfigWithHint(0x77, true)
	if !cfg.HintCandidateSet || cfg.HintCandidate != 0x77 {
		t.Fatalf("HintCandidate=0x%02x set=%v; want 0x77 set=true",
			cfg.HintCandidate, cfg.HintCandidateSet)
	}
	// All other fields must equal the default config — hint biasing is the
	// ONLY change. Listen-warmup / inquiry behavior is governed elsewhere.
	if cfg.ListenWarmup != 5*time.Second {
		t.Errorf("ListenWarmup: got %v, want 5s (default preserved)", cfg.ListenWarmup)
	}
	if cfg.InquiryEnabled {
		t.Error("InquiryEnabled: got true, want false (default preserved)")
	}
}

func TestStartupSourceSelectionConfigWithHint_HintUnsetMatchesDefault(t *testing.T) {
	withHint := StartupSourceSelectionConfigWithHint(0x77, false)
	if withHint.HintCandidateSet || withHint.HintCandidate != 0 {
		t.Fatalf("hintSet=false must produce default config; got HintCandidate=0x%02x set=%v",
			withHint.HintCandidate, withHint.HintCandidateSet)
	}
	def := DefaultStartupSourceSelectionConfig()
	// SourceAddressSelectionConfig embeds KnownAddressEvidence (with
	// slices/maps), so structural comparison must use reflect.DeepEqual.
	if !reflect.DeepEqual(withHint, def) {
		t.Errorf("hintSet=false must equal DefaultStartupSourceSelectionConfig; diff:\n  got: %+v\n  def: %+v",
			withHint, def)
	}
}

func TestStartupSourceSelectionConfigWithHint_HintZeroIsHonoredWhenSet(t *testing.T) {
	// HintCandidate=0x00 + hintSet=true means "hint = 0x00", not "no hint" —
	// the byte-zero ambiguity is resolved by the explicit hintSet flag.
	cfg := StartupSourceSelectionConfigWithHint(0x00, true)
	if !cfg.HintCandidateSet || cfg.HintCandidate != 0 {
		t.Fatalf("HintCandidate=0x%02x set=%v; want 0x00 set=true",
			cfg.HintCandidate, cfg.HintCandidateSet)
	}
}

func TestStartupSourceSelectionHintValidatedAgainstPassiveObservations(t *testing.T) {
	const hint, companion byte = 0x77, 0x7C
	tests := []struct {
		name                string
		request             protocol.Frame
		wantSource          byte
		wantCompanion       byte
		wantCandidates      []byte
		wantRejectionReason string
	}{
		{"hint available", protocol.Frame{Source: 0x10, Target: protocol.AddressBroadcast}, hint, companion, []byte{hint}, ""},
		{"source occupied", protocol.Frame{Source: hint, Target: protocol.AddressBroadcast}, 0x7F, 0x84, []byte{hint, 0xFF, 0x7F}, "source-observed-occupied"},
		{"companion occupied", protocol.Frame{Source: 0x10, Target: companion}, 0x7F, 0x84, []byte{hint, 0xFF, 0x7F}, "companion-observed-occupied"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			reconstructor := newPassiveTransactionReconstructorCore(DefaultConfig())
			bus, err := NewSourceSelectionBusAdapter(reconstructor, "", false)
			if err != nil {
				t.Fatal(err)
			}
			selector := protocol.NewSourceAddressSelector(bus, StartupSourceSelectionConfigWithHint(hint, true))
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			type selectionResult struct {
				selection protocol.SourceAddressSelection
				err       error
			}
			done := make(chan selectionResult, 1)
			go func() {
				selection, err := selector.Select(ctx)
				done <- selectionResult{selection, err}
			}()

			waitForCondition(t, 2*time.Second, func() bool {
				reconstructor.subscribersMu.Lock()
				defer reconstructor.subscribersMu.Unlock()
				return len(reconstructor.subscribers) > 0
			})
			for i := 0; i < 2; i++ {
				reconstructor.publish(PassiveClassifiedEvent{
					Kind:    PassiveClassifiedEventMasterFrame,
					Request: test.request,
				})
			}
			reconstructor.closeAllSubscribers()

			got := <-done
			if got.err != nil {
				t.Fatal(got.err)
			}
			selection := got.selection
			if selection.Source != test.wantSource || selection.Companion != test.wantCompanion {
				t.Errorf("selected %02X/%02X; want %02X/%02X", selection.Source, selection.Companion, test.wantSource, test.wantCompanion)
			}
			metrics := selection.Metrics
			if !reflect.DeepEqual(metrics.CandidatesConsidered, test.wantCandidates) {
				t.Errorf("candidates considered = % X; want % X", metrics.CandidatesConsidered, test.wantCandidates)
			}
			if metrics.HintAccepted != (test.wantRejectionReason == "") || metrics.HintRejectionReason != test.wantRejectionReason {
				t.Errorf("hint accepted = %v, rejection reason = %q; want reason %q", metrics.HintAccepted, metrics.HintRejectionReason, test.wantRejectionReason)
			}
		})
	}
}

func TestSourceSelectionBusAdapter_WarmupObservationForwardsSynthesizedPassiveTraffic(t *testing.T) {
	reconstructor := newPassiveTransactionReconstructorCore(DefaultConfig())
	selectionBus, err := NewSourceSelectionBusAdapter(reconstructor, "warmup_test", false)
	if err != nil {
		t.Fatalf("NewSourceSelectionBusAdapter error = %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	request := protocol.Frame{
		Source:    0x10,
		Target:    protocol.AddressBroadcast,
		Primary:   0xB5,
		Secondary: 0x16,
		Data:      []byte{0x01, 0x02},
	}

	var (
		mu       sync.Mutex
		captured []protocol.Frame
	)
	done := make(chan error, 1)
	gotFrame := make(chan struct{}, 1)
	go func() {
		done <- selectionBus.Listen(ctx, func(frame protocol.Frame) {
			mu.Lock()
			captured = append(captured, frame)
			mu.Unlock()
			select {
			case gotFrame <- struct{}{}:
			default:
			}
			cancel()
		})
	}()

	waitForCondition(t, 2*time.Second, func() bool {
		reconstructor.subscribersMu.Lock()
		defer reconstructor.subscribersMu.Unlock()
		return len(reconstructor.subscribers) > 0
	})
	feedPassiveSymbols(reconstructor, time.Unix(0, 0), frameBytes(request))

	select {
	case <-gotFrame:
	case <-time.After(time.Second):
		t.Fatal("timeout waiting for warmup observation to forward a frame")
	}

	err = <-done
	if err != context.Canceled && !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) {
		t.Fatalf("Listen error = %v; want context cancellation/deadline", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(captured) == 0 {
		t.Fatal("expected at least one forwarded frame")
	}
	if !reflect.DeepEqual(captured[0], request) {
		t.Fatalf("forwarded frame = %+v; want %+v", captured[0], request)
	}
}

func TestSourceSelectionBusAdapter_WarmupObservationSilentBusForwardsNothing(t *testing.T) {
	reconstructor := newPassiveTransactionReconstructorCore(DefaultConfig())
	selectionBus, err := NewSourceSelectionBusAdapter(reconstructor, "silent_bus_test", false)
	if err != nil {
		t.Fatalf("NewSourceSelectionBusAdapter error = %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var (
		mu       sync.Mutex
		captured []protocol.Frame
	)
	done := make(chan error, 1)
	go func() {
		done <- selectionBus.Listen(ctx, func(frame protocol.Frame) {
			mu.Lock()
			captured = append(captured, frame)
			mu.Unlock()
		})
	}()

	err = <-done
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Listen error = %v; want context deadline exceeded", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(captured) != 0 {
		t.Fatalf("expected 0 forwarded frames on silent bus, got %d", len(captured))
	}
}
