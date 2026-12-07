package engine

import (
	"context"
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/engine/evidence/discovery"
	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusgo/transport"
)

func TestBusObservabilityStoreRetainsSeriesOverBudget(t *testing.T) {
	for _, path := range []string{"active", "passive", "abandoned"} {
		t.Run(path, func(t *testing.T) {
			cfg := DefaultConfig()
			cfg.ObserveFirstSeriesBudget = 4
			store := NewBusObservabilityStore(cfg)
			now := store.now()
			record := func(secondary byte) {
				event := observabilityPassiveTransactionEvent(now, 0x10, 0x26, 0x12, secondary)
				switch path {
				case "active":
					if err := store.OnBusEvent(protocol.BusEvent{
						Kind: protocol.BusEventAttemptComplete, Request: event.Request, HasRequest: true,
						Response: event.Response, HasResponse: true,
					}); err != nil {
						t.Fatal(err)
					}
				case "abandoned":
					event.Kind = PassiveClassifiedEventAbandonedTransaction
					event.AbandonReason = PassiveAbandonReasonUnexpectedSYN
					store.OnPassiveClassifiedEvent(event)
				default:
					store.OnPassiveClassifiedEvent(event)
				}
			}
			timeout := protocol.BusEvent{Kind: protocol.BusEventTimeout}
			if err := store.OnBusEvent(timeout); err != nil {
				t.Fatal(err)
			}
			record(0x34)
			record(0x35)
			record(0x34)
			if err := store.OnBusEvent(protocol.BusEvent{Kind: protocol.BusEventEchoMismatch}); err != nil {
				t.Fatal(err)
			}
			if err := store.OnBusEvent(timeout); err != nil {
				t.Fatal(err)
			}

			summary := store.Snapshot().Summary
			if len(summary.Frames) != 2 ||
				summary.Frames[0].Family != "1234" || summary.Frames[0].Count != 2 ||
				summary.Frames[1].Family != "1235" || summary.Frames[1].Count != 1 {
				t.Errorf("frames = %+v, want family 1234 counted twice and family 1235 counted once", summary.Frames)
			}
			wantErrors := []BusErrorAggregate{
				{Scope: "active", Class: "echo_mismatch", Phase: "request", Count: 1},
				{Scope: "active", Class: "timeout", Phase: "terminal", Count: 2},
			}
			if !slices.Equal(summary.Errors, wantErrors) {
				t.Errorf("errors = %+v, want %+v", summary.Errors, wantErrors)
			}
			scope, frameType := path, "initiator_target"
			if path == "abandoned" {
				scope, frameType = "passive", "abandoned_partial"
			}
			wantBytes := map[frameBytesSeriesKey]uint64{
				{Scope: scope, Family: "1234", FrameType: frameType, Part: "request"}:  14,
				{Scope: scope, Family: "1234", FrameType: frameType, Part: "response"}: 6,
				{Scope: scope, Family: "1235", FrameType: frameType, Part: "request"}:  7,
				{Scope: scope, Family: "1235", FrameType: frameType, Part: "response"}: 3,
			}
			if !reflect.DeepEqual(store.frameBytes, wantBytes) {
				t.Errorf("frame bytes = %v, want %v", store.frameBytes, wantBytes)
			}
			if got := summary.Counters.SeriesBudgetOverflowTotal; got != 2 {
				t.Errorf("series overflow = %d, want 2 for the new frame and error series", got)
			}
		})
	}
}

func TestBusObservabilityStoreRetainsSeriesOverHardCaps(t *testing.T) {
	cfg := DefaultConfig()
	cfg.ObserveFirstSeriesBudget = observeFirstFramesHardCap + observeFirstErrorsHardCap + 10
	store := NewBusObservabilityStore(cfg)
	for i := 0; i <= observeFirstFramesHardCap; i++ {
		store.incrementFrameLocked(frameSeriesKey{Family: classifyFamily(protocol.Frame{Primary: byte(i >> 8), Secondary: byte(i)})})
	}
	for i := 0; i <= observeFirstErrorsHardCap; i++ {
		store.incrementErrorLocked(errorSeriesKey{Class: classifyFamily(protocol.Frame{Primary: byte(i >> 8), Secondary: byte(i)})})
	}
	frameKey, errorKey := frameSeriesKey{Family: "0000"}, errorSeriesKey{Class: "0000"}
	store.incrementFrameLocked(frameKey)
	store.incrementErrorLocked(errorKey)
	if got, want := len(store.frames), observeFirstFramesHardCap+1; got != want {
		t.Errorf("frame series = %d, want %d", got, want)
	}
	if got, want := len(store.errors), observeFirstErrorsHardCap+1; got != want {
		t.Errorf("error series = %d, want %d", got, want)
	}
	if store.frames[frameKey] != 2 || store.errors[errorKey] != 2 || store.seriesBudgetOverflowTotal != 2 {
		t.Errorf("frame count = %d, error count = %d, series overflow = %d, want 2 each",
			store.frames[frameKey], store.errors[errorKey], store.seriesBudgetOverflowTotal)
	}
}

func TestBusObservabilityStoreCountsActiveErrorFrames(t *testing.T) {
	request := protocol.Frame{Source: 0x10, Target: 0x26, Primary: 0x12, Secondary: 0x34}
	response := protocol.Frame{Source: 0x26, Target: 0x10, Primary: 0x12, Secondary: 0x34, Data: []byte{1}}
	commandNACK := protocol.BusEvent{
		Kind: protocol.BusEventNACK, Outcome: protocol.BusOutcomeNACK, Byte: protocol.SymbolNack,
		Request: request, HasRequest: true,
	}
	commandOutcome := commandNACK
	commandOutcome.Byte = 0
	responseNACK := commandNACK
	responseNACK.Outcome = protocol.BusOutcomeCRCMismatch
	responseNACK.Response, responseNACK.HasResponse = response, true
	responseCRC := responseNACK
	responseCRC.Kind, responseCRC.Byte = protocol.BusEventCRCMismatch, 0
	terminalCRC := responseCRC
	terminalCRC.Response, terminalCRC.HasResponse = protocol.Frame{}, false
	success := responseCRC
	success.Kind, success.Outcome = protocol.BusEventAttemptComplete, protocol.BusOutcomeSuccess

	for _, tc := range []struct {
		name          string
		events        []protocol.BusEvent
		outcomes      []string
		responseBytes uint64
		nackCount     uint64
		crcCount      uint64
	}{
		{"response retransmission succeeds", []protocol.BusEvent{responseNACK, responseCRC, success}, []string{"nack", "crc_mismatch", "success"}, 9, 1, 1},
		{"response retransmission fails", []protocol.BusEvent{responseNACK, responseCRC, responseNACK, terminalCRC}, []string{"nack", "crc_mismatch", "nack", "crc_mismatch"}, 9, 2, 2},
		{"command retransmission fails", []protocol.BusEvent{commandNACK, commandNACK, commandOutcome}, []string{"nack", "nack", "nack"}, 0, 3, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := NewBusObservabilityStore(DefaultConfig())
			for _, event := range tc.events {
				if err := store.OnBusEvent(event); err != nil {
					t.Fatal(err)
				}
			}
			snapshot := store.Snapshot()
			if frames := snapshot.Summary.Frames; len(frames) != 1 || frames[0].Count != uint64(len(tc.outcomes)) {
				t.Errorf("frames = %+v, want %d observed frames", frames, len(tc.outcomes))
			}
			var outcomes []string
			for _, message := range snapshot.Messages {
				outcomes = append(outcomes, message.Outcome)
			}
			if !slices.Equal(outcomes, tc.outcomes) {
				t.Errorf("recent message outcomes = %v, want %v", outcomes, tc.outcomes)
			}
			byteKey := frameBytesSeriesKey{Scope: "active", Family: "1234", FrameType: "initiator_target", Part: "request"}
			if got, want := store.frameBytes[byteKey], uint64(len(tc.outcomes))*6; got != want {
				t.Errorf("request bytes = %d, want %d", got, want)
			}
			byteKey.Part = "response"
			if got := store.frameBytes[byteKey]; got != tc.responseBytes {
				t.Errorf("response bytes = %d, want %d", got, tc.responseBytes)
			}
			if nack, crc := store.errors[errorSeriesKey{Scope: "active", Class: "nack", Phase: "ack"}],
				store.errors[errorSeriesKey{Scope: "active", Class: "crc_mismatch", Phase: "response"}]; nack != tc.nackCount || crc != tc.crcCount {
				t.Errorf("NACK and CRC error counts = %d and %d, want %d and %d", nack, crc, tc.nackCount, tc.crcCount)
			}
		})
	}
}

func TestBusObservabilityStoreContinuesPeriodicityUntilEviction(t *testing.T) {
	store := specimenPassiveStore()
	store.cfg.ObserveFirstPeriodicityStaleTTL = time.Second
	base := store.passive.processStartedAt
	now := base
	store.now = func() time.Time { return now }
	for _, elapsed := range []time.Duration{0, time.Second, 3 * time.Second, 3500 * time.Millisecond} {
		now = base.Add(elapsed)
		store.OnPassiveClassifiedEvent(observabilityPassiveTransactionEvent(now, 0x10, 0x26, 0x12, 0x34))
	}
	items := store.PeriodicitySnapshot()
	if len(items) != 1 {
		t.Fatalf("periodicity entries = %d, want 1", len(items))
	}
	item := items[0]
	if item.SampleCount != 3 || item.LastInterval != 500*time.Millisecond || item.MinInterval != 500*time.Millisecond ||
		item.MaxInterval != 2*time.Second || item.MeanInterval != 3500*time.Millisecond/3 {
		t.Errorf("periodicity = %+v, want intervals of 1s, 2s and 500ms", item)
	}
	now = base.Add(5 * time.Second)
	if entries := store.PeriodicitySnapshot(); len(entries) != 0 {
		t.Errorf("periodicity after eviction = %+v, want no entries", entries)
	}
	store.OnPassiveClassifiedEvent(observabilityPassiveTransactionEvent(now, 0x10, 0x26, 0x12, 0x34))
	if entries := store.PeriodicitySnapshot(); len(entries) != 1 || entries[0].SampleCount != 0 {
		t.Errorf("periodicity after new traffic = %+v, want one entry with zero samples", entries)
	}
}

func TestBusObservabilityStoreReportsEndpointReasonWithPreconfiguredPassiveTransport(t *testing.T) {
	cfg := Config{
		BroadcastListen:  true,
		PassiveTransport: &transport.ENHTransport{},
		TransportConfig:  TransportConfig{Protocol: TransportENH, Network: "tcp", Address: "192.0.2.1:9999"},
	}
	store := NewBusObservabilityStore(cfg)
	const wantReason = "unsupported_or_misconfigured"
	if got := store.passive.unavailableReason; got != wantReason {
		t.Errorf("initial passive unavailable reason = %q, want %q", got, wantReason)
	}
	now := store.now()
	store.now = func() time.Time { return now }
	store.reconstructor = newPassiveTransactionReconstructorCore(cfg)
	store.reconstructor.tap = &PassiveBusTap{status: PassiveTapStatus{
		Connected: true, EndpointState: PassiveEndpointStateConnected, ConnectCount: 1, LastConnectAt: now,
	}}
	store.OnPassiveClassifiedEvent(PassiveClassifiedEvent{
		Kind: PassiveClassifiedEventDiscontinuity, DiscontinuityReason: PassiveDiscontinuityConnected, ObservedAt: now,
	})
	capability := store.Snapshot().Summary.Status.Capability
	if !capability.PassiveSupported || !capability.TapConnected || capability.PassiveAvailable || capability.PassiveReason != wantReason {
		t.Errorf("passive capability = %+v, want supported, connected and unavailable with reason %q", capability, wantReason)
	}
}

func TestBusObservabilityStoreHonorsPreconfiguredPassiveTransport(t *testing.T) {
	cfg := Config{
		BroadcastListen:  true,
		PassiveTransport: &transport.ENHTransport{},
		TransportConfig:  TransportConfig{Protocol: TransportENH, Network: "tcp", Address: "127.0.0.1:9999"},
	}
	store := NewBusObservabilityStore(cfg)
	if got := store.passive.unavailableReason; got != "" {
		t.Errorf("initial passive unavailable reason = %q, want empty", got)
	}
	now := store.now()
	store.now = func() time.Time { return now }
	store.reconstructor = newPassiveTransactionReconstructorCore(cfg)
	store.reconstructor.tap = &PassiveBusTap{status: PassiveTapStatus{
		Connected: true, EndpointState: PassiveEndpointStateConnected, ConnectCount: 1, LastConnectAt: now,
	}}
	store.OnPassiveClassifiedEvent(PassiveClassifiedEvent{
		Kind: PassiveClassifiedEventDiscontinuity, DiscontinuityReason: PassiveDiscontinuityConnected, ObservedAt: now,
	})
	for i := 0; i <= observeFirstPeriodicitySamples; i++ {
		now = now.Add(time.Second)
		store.OnPassiveClassifiedEvent(observabilityPassiveTransactionEvent(now, 0x10, 0x26, 0x12, 0x34))
	}
	snapshot := store.Snapshot()
	if capability := snapshot.Summary.Status.Capability; !capability.PassiveSupported || !capability.TapConnected || !capability.PassiveAvailable || capability.PassiveReason != "" {
		t.Errorf("passive capability = %+v, want supported and available without a reason", capability)
	}
	if entries := snapshot.Periodicity; len(entries) != 1 || entries[0].State != "available" {
		t.Errorf("periodicity entries = %+v, want one available entry", entries)
	}
}

func TestBusObservabilityStorePeriodicitySnapshotOrdersSameTimestampByTuple(t *testing.T) {
	cfg := DefaultConfig()
	store := NewBusObservabilityStore(cfg)
	base := time.Now().UTC()
	store.now = func() time.Time { return base }

	store.mu.Lock()
	store.periodicity = map[periodicityKey]*BusPeriodicityEntry{
		{SourceBucket: "0x08", TargetBucket: "0x15", Primary: 0xB5, Secondary: 0x24}: {
			SourceBucket: "0x08",
			TargetBucket: "0x15",
			Primary:      0xB5,
			Secondary:    0x24,
			Family:       "B524",
			State:        "available",
			LastSeen:     base,
		},
		{SourceBucket: "0x08", TargetBucket: "0x15", Primary: 0xB5, Secondary: 0x09}: {
			SourceBucket: "0x08",
			TargetBucket: "0x15",
			Primary:      0xB5,
			Secondary:    0x09,
			Family:       "B509",
			State:        "available",
			LastSeen:     base,
		},
	}
	store.mu.Unlock()

	items := store.PeriodicitySnapshot()
	if len(items) != 2 {
		t.Fatalf("PeriodicitySnapshot length = %d; want 2", len(items))
	}
	if items[0].Secondary != 0x09 || items[1].Secondary != 0x24 {
		t.Fatalf("PeriodicitySnapshot ordering = %#v; want secondary 0x09 before 0x24", items)
	}
}

func TestBusObservabilityStoreSnapshotDoesNotAdvanceTimestampOnRepeatedCapabilityWithdrawnReads(t *testing.T) {
	cfg := DefaultConfig()
	base := time.Now().UTC().Truncate(time.Second)
	now := base
	store := NewBusObservabilityStore(cfg)
	store.now = func() time.Time { return now }

	first := store.Snapshot()
	if first.Summary.LastUpdatedAt == nil {
		t.Fatal("first Summary.LastUpdatedAt = nil; want unavailable mutation timestamp")
	}
	if first.Summary.Status.LastUpdatedAt == nil {
		t.Fatal("first Status.LastUpdatedAt = nil; want unavailable mutation timestamp")
	}
	firstSummary := *first.Summary.LastUpdatedAt
	firstStatus := *first.Summary.Status.LastUpdatedAt

	now = base.Add(2 * time.Minute)
	second := store.Snapshot()
	if second.Summary.LastUpdatedAt == nil {
		t.Fatal("second Summary.LastUpdatedAt = nil; want stable unavailable timestamp")
	}
	if second.Summary.Status.LastUpdatedAt == nil {
		t.Fatal("second Status.LastUpdatedAt = nil; want stable unavailable timestamp")
	}
	if !second.Summary.LastUpdatedAt.Equal(firstSummary) {
		t.Fatalf("second Summary.LastUpdatedAt = %s; want stable %s", second.Summary.LastUpdatedAt, firstSummary)
	}
	if !second.Summary.Status.LastUpdatedAt.Equal(firstStatus) {
		t.Fatalf("second Status.LastUpdatedAt = %s; want stable %s", second.Summary.Status.LastUpdatedAt, firstStatus)
	}
}

func TestBusObservabilityStoreKeepsFeatureFlagTimestampProcessLifetimeImmutableAcrossBusMutations(t *testing.T) {
	cfg := DefaultConfig()
	store := NewBusObservabilityStore(cfg)

	base := time.Now().UTC().Truncate(time.Second)
	mutated := base.Add(2 * time.Minute)
	store.now = func() time.Time { return mutated }

	store.mu.Lock()
	store.lastUpdatedAt = base
	store.featureFlagsUpdatedAt = base
	store.mu.Unlock()

	if err := store.OnBusEvent(protocol.BusEvent{
		Kind: protocol.BusEventAttemptComplete,
		Request: protocol.Frame{
			Source:    0x08,
			Target:    0x15,
			Primary:   0xB5,
			Secondary: 0x09,
			Data:      []byte{0x03},
		},
		HasRequest: true,
	}); err != nil {
		t.Fatalf("OnBusEvent error = %v", err)
	}

	snapshot := store.Snapshot()
	if snapshot.Summary.LastUpdatedAt == nil {
		t.Fatal("Summary.LastUpdatedAt = nil; want mutation timestamp")
	}
	if !snapshot.Summary.LastUpdatedAt.Equal(mutated) {
		t.Fatalf("Summary.LastUpdatedAt = %s; want %s", snapshot.Summary.LastUpdatedAt, mutated)
	}
	if snapshot.Summary.Status.LastUpdatedAt == nil {
		t.Fatal("Status.LastUpdatedAt = nil; want mutation timestamp")
	}
	if !snapshot.Summary.Status.LastUpdatedAt.Equal(mutated) {
		t.Fatalf("Status.LastUpdatedAt = %s; want %s", snapshot.Summary.Status.LastUpdatedAt, mutated)
	}
	if snapshot.Summary.Status.FeatureFlags.LastUpdatedAt == nil {
		t.Fatal("FeatureFlags.LastUpdatedAt = nil; want provider-owned timestamp")
	}
	if !snapshot.Summary.Status.FeatureFlags.LastUpdatedAt.Equal(base) {
		t.Fatalf("FeatureFlags.LastUpdatedAt = %s; want stable %s", snapshot.Summary.Status.FeatureFlags.LastUpdatedAt, base)
	}
}

func TestBusObservabilityStoreSnapshotDoesNotAdvanceTimestampOnRepeatedUnsupportedReads(t *testing.T) {
	cfg := DefaultConfig()
	cfg.BroadcastListen = true
	cfg.TransportConfig.Protocol = TransportEbusdTCP

	base := time.Now().UTC().Truncate(time.Second)
	now := base
	store := NewBusObservabilityStore(cfg)
	store.now = func() time.Time { return now }

	first := store.Snapshot()
	if first.Summary.LastUpdatedAt == nil {
		t.Fatal("first Summary.LastUpdatedAt = nil; want unavailable mutation timestamp")
	}
	if first.Summary.Status.LastUpdatedAt == nil {
		t.Fatal("first Status.LastUpdatedAt = nil; want unavailable mutation timestamp")
	}
	firstSummary := *first.Summary.LastUpdatedAt
	firstStatus := *first.Summary.Status.LastUpdatedAt

	now = base.Add(2 * time.Minute)
	second := store.Snapshot()
	if second.Summary.LastUpdatedAt == nil {
		t.Fatal("second Summary.LastUpdatedAt = nil; want stable unavailable timestamp")
	}
	if second.Summary.Status.LastUpdatedAt == nil {
		t.Fatal("second Status.LastUpdatedAt = nil; want stable unavailable timestamp")
	}
	if !second.Summary.LastUpdatedAt.Equal(firstSummary) {
		t.Fatalf("second Summary.LastUpdatedAt = %s; want stable %s", second.Summary.LastUpdatedAt, firstSummary)
	}
	if !second.Summary.Status.LastUpdatedAt.Equal(firstStatus) {
		t.Fatalf("second Status.LastUpdatedAt = %s; want stable %s", second.Summary.Status.LastUpdatedAt, firstStatus)
	}
}

func TestBusObservabilityStoreBootstrapsWarmupFromConnectedSnapshotAfterAttach(t *testing.T) {
	cfg := DefaultConfig()
	cfg.BroadcastListen = true
	cfg.TransportConfig.Protocol = TransportENH
	cfg.TransportConfig.Network = "tcp"
	cfg.TransportConfig.Address = "127.0.0.1:19001"

	reconstructor := newPassiveTransactionReconstructorCore(cfg)
	reconstructor.tap = &PassiveBusTap{
		status: PassiveTapStatus{
			Connected:     true,
			EndpointState: PassiveEndpointStateConnected,
			ConnectCount:  1,
			LastConnectAt: time.Unix(1700000000, 0).UTC(),
		},
	}

	store := NewBusObservabilityStore(cfg)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	defer func() {
		if err := store.Close(); err != nil {
			t.Fatalf("store.Close error = %v", err)
		}
	}()

	if err := store.AttachReconstructor(ctx, reconstructor); err != nil {
		t.Fatalf("AttachReconstructor error = %v", err)
	}

	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		store.mu.RLock()
		state := store.passive.state
		probeAttempts := store.passive.probeAttemptsTotal
		sessionStartedAt := store.passive.sessionStartedAt
		store.mu.RUnlock()
		if state == "warming_up" && probeAttempts == 1 && sessionStartedAt.Equal(reconstructor.tap.status.LastConnectAt) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}

	store.mu.RLock()
	defer store.mu.RUnlock()
	t.Fatalf("passive warmup state = %q, probeAttempts=%d, sessionStartedAt=%s; want warming_up bootstrap from connected snapshot",
		store.passive.state, store.passive.probeAttemptsTotal, store.passive.sessionStartedAt)
}

func TestBusObservabilityStoreCompletedTransactionsCounterTracksOnlyTransactions(t *testing.T) {
	cfg := DefaultConfig()
	store := NewBusObservabilityStore(cfg)
	base := time.Now().UTC()

	store.OnPassiveClassifiedEvent(observabilityPassiveBroadcastEvent(base, 0x15, 0xB5, 0x16))
	store.OnPassiveClassifiedEvent(observabilityPassiveMasterFrameEvent(base.Add(time.Second), 0x15, 0x26, 0xB5, 0x09))

	store.mu.RLock()
	completed := store.passive.completedTransactionsTotal
	store.mu.RUnlock()
	if completed != 0 {
		t.Fatalf("completedTransactionsTotal after broadcast/frame = %d; want 0", completed)
	}

	store.OnPassiveClassifiedEvent(observabilityPassiveTransactionEvent(base.Add(2*time.Second), 0x10, 0x08, 0xB5, 0x24))
	store.mu.RLock()
	completed = store.passive.completedTransactionsTotal
	store.mu.RUnlock()
	if completed != 1 {
		t.Fatalf("completedTransactionsTotal after transaction = %d; want 1", completed)
	}
}

func TestBusObservabilityStoreRebootsWarmupFromConnectedSnapshotAfterSocketLoss(t *testing.T) {
	cfg := DefaultConfig()
	cfg.BroadcastListen = true
	cfg.TransportConfig.Protocol = TransportENH
	cfg.TransportConfig.Network = "tcp"
	cfg.TransportConfig.Address = "127.0.0.1:19001"

	store := NewBusObservabilityStore(cfg)
	reconstructor := newPassiveTransactionReconstructorCore(cfg)
	connectedAt := time.Unix(1700000100, 0).UTC()
	reconstructor.tap = &PassiveBusTap{
		status: PassiveTapStatus{
			Connected:     true,
			EndpointState: PassiveEndpointStateConnected,
			ConnectCount:  2,
			LastConnectAt: connectedAt,
		},
	}

	store.mu.Lock()
	store.reconstructor = reconstructor
	store.passive.state = "unavailable"
	store.passive.unavailableReason = "socket_loss"
	store.passive.startupWindowClosed = true
	store.passive.probeAttemptsTotal = 1
	store.bootstrapPassiveWarmupFromSnapshotLocked(connectedAt, reconstructor.Snapshot())
	state := store.passive.state
	probeAttempts := store.passive.probeAttemptsTotal
	sessionStartedAt := store.passive.sessionStartedAt
	store.mu.Unlock()

	if state != "warming_up" {
		t.Fatalf("passive warmup state = %q; want warming_up", state)
	}
	if probeAttempts != 2 {
		t.Fatalf("probeAttemptsTotal = %d; want 2", probeAttempts)
	}
	if !sessionStartedAt.Equal(connectedAt) {
		t.Fatalf("sessionStartedAt = %s; want %s", sessionStartedAt, connectedAt)
	}
}

func TestBusObservabilityStoreRestartsWarmupOnTrafficAfterStartupTimeout(t *testing.T) {
	cfg := DefaultConfig()
	cfg.BroadcastListen = true
	cfg.TransportConfig.Protocol = TransportENH
	cfg.TransportConfig.Network = "tcp"
	cfg.TransportConfig.Address = "127.0.0.1:19001"

	store := NewBusObservabilityStore(cfg)
	base := time.Unix(1700000200, 0).UTC()
	store.now = func() time.Time { return base }

	reconstructor := newPassiveTransactionReconstructorCore(cfg)
	reconstructor.tap = &PassiveBusTap{
		status: PassiveTapStatus{
			Connected:     true,
			EndpointState: PassiveEndpointStateConnected,
			ConnectCount:  1,
			LastConnectAt: base.Add(-time.Minute),
		},
	}

	store.mu.Lock()
	store.reconstructor = reconstructor
	store.passive.state = "unavailable"
	store.passive.unavailableReason = "startup_timeout"
	store.passive.startupWindowClosed = true
	store.passive.probeAttemptsTotal = 1
	store.mu.Unlock()

	store.OnPassiveClassifiedEvent(observabilityPassiveTransactionEvent(base, 0x10, 0x08, 0xB5, 0x24))

	store.mu.RLock()
	defer store.mu.RUnlock()
	if store.passive.state != "warming_up" {
		t.Fatalf("passive warmup state = %q; want warming_up after passive traffic resumes", store.passive.state)
	}
	if store.passive.probeAttemptsTotal != 2 {
		t.Fatalf("probeAttemptsTotal = %d; want 2", store.passive.probeAttemptsTotal)
	}
	if store.passive.completedTransactions != 1 {
		t.Fatalf("completedTransactions = %d; want 1", store.passive.completedTransactions)
	}
	if store.passive.completedTransactionsTotal != 1 {
		t.Fatalf("completedTransactionsTotal = %d; want 1", store.passive.completedTransactionsTotal)
	}
	if store.passive.unavailableReason != "" {
		t.Fatalf("unavailableReason = %q; want cleared after traffic restart", store.passive.unavailableReason)
	}
}

func observabilityPassiveTransactionEvent(observedAt time.Time, source, target, primary, secondary byte) PassiveClassifiedEvent {
	return PassiveClassifiedEvent{
		Kind:      PassiveClassifiedEventTransaction,
		FrameType: protocol.FrameTypeInitiatorTarget,
		Request: protocol.Frame{
			Source:    source,
			Target:    target,
			Primary:   primary,
			Secondary: secondary,
			Data:      []byte{0x01},
		},
		Response: protocol.Frame{
			Source:    target,
			Target:    source,
			Primary:   primary,
			Secondary: secondary,
			Data:      []byte{0x02},
		},
		HasRequest:  true,
		HasResponse: true,
		Timing: PassiveTimingMarkers{
			RequestStart:  observedAt.Add(-50 * time.Millisecond),
			RequestEnd:    observedAt.Add(-25 * time.Millisecond),
			ResponseStart: observedAt.Add(-20 * time.Millisecond),
			ResponseEnd:   observedAt.Add(-5 * time.Millisecond),
			Terminal:      observedAt,
		},
		ObservedAt: observedAt,
	}
}

func observabilityPassiveBroadcastEvent(observedAt time.Time, source, primary, secondary byte) PassiveClassifiedEvent {
	return PassiveClassifiedEvent{
		Kind:      PassiveClassifiedEventBroadcastFrame,
		FrameType: protocol.FrameTypeBroadcast,
		Request: protocol.Frame{
			Source:    source,
			Target:    0xFF,
			Primary:   primary,
			Secondary: secondary,
			Data:      []byte{0x01},
		},
		HasRequest: true,
		ObservedAt: observedAt,
	}
}

func observabilityPassiveMasterFrameEvent(observedAt time.Time, source, target, primary, secondary byte) PassiveClassifiedEvent {
	return PassiveClassifiedEvent{
		Kind:      PassiveClassifiedEventMasterFrame,
		FrameType: protocol.FrameTypeInitiatorInitiator,
		Request: protocol.Frame{
			Source:    source,
			Target:    target,
			Primary:   primary,
			Secondary: secondary,
			Data:      []byte{0x01},
		},
		HasRequest: true,
		ObservedAt: observedAt,
	}
}

func specimenPassiveStore() *BusObservabilityStore {
	return specimenPassiveStoreWithCollaborator(nil)
}

func specimenPassiveStoreWithCollaborator(collaborator EngineCollaborator) *BusObservabilityStore {
	cfg := DefaultConfig()
	cfg.Collaborator = collaborator
	cfg.BroadcastListen = true
	cfg.TransportConfig.Protocol = TransportENH
	cfg.TransportConfig.Network = "tcp"
	cfg.TransportConfig.Address = "127.0.0.1:19001"
	store := NewBusObservabilityStore(cfg)
	store.mu.Lock()
	store.passive.state = "available"
	store.passive.startupWindowClosed = true
	store.mu.Unlock()
	return store
}

func TestSpecimenCaptureFromPassiveFrame(t *testing.T) {
	store := specimenPassiveStore()
	base := time.Now().UTC()
	store.now = func() time.Time { return base.Add(10 * time.Second) }

	// Primary=0x07, Secondary=0x04 => family "0704" (not implemented).
	store.OnPassiveClassifiedEvent(observabilityPassiveTransactionEvent(base.Add(10*time.Second), 0x10, 0x08, 0x07, 0x04))

	items := store.ProtocolSpecimens("")
	if len(items) != 1 {
		t.Fatalf("ProtocolSpecimens length = %d; want 1", len(items))
	}
	if items[0].Family != "0704" {
		t.Fatalf("ProtocolSpecimens[0].Family = %q; want %q", items[0].Family, "0704")
	}
	if items[0].Source != 0x10 {
		t.Fatalf("ProtocolSpecimens[0].Source = 0x%02x; want 0x10", items[0].Source)
	}
	if items[0].Target != 0x08 {
		t.Fatalf("ProtocolSpecimens[0].Target = 0x%02x; want 0x08", items[0].Target)
	}
	if items[0].Count != 1 {
		t.Fatalf("ProtocolSpecimens[0].Count = %d; want 1", items[0].Count)
	}
	if items[0].Outcome != "success" {
		t.Fatalf("ProtocolSpecimens[0].Outcome = %q; want %q", items[0].Outcome, "success")
	}
	if items[0].RequestHex != "01" {
		t.Fatalf("ProtocolSpecimens[0].RequestHex = %q; want %q", items[0].RequestHex, "01")
	}
	if items[0].ResponseHex != "02" {
		t.Fatalf("ProtocolSpecimens[0].ResponseHex = %q; want %q", items[0].ResponseHex, "02")
	}
}

func TestSpecimenDedupIncrements(t *testing.T) {
	store := specimenPassiveStore()
	base := time.Now().UTC()
	store.now = func() time.Time { return base.Add(30 * time.Second) }

	// Same frame twice.
	store.OnPassiveClassifiedEvent(observabilityPassiveTransactionEvent(base.Add(10*time.Second), 0x10, 0x08, 0x07, 0x04))
	store.OnPassiveClassifiedEvent(observabilityPassiveTransactionEvent(base.Add(20*time.Second), 0x10, 0x08, 0x07, 0x04))

	items := store.ProtocolSpecimens("")
	if len(items) != 1 {
		t.Fatalf("ProtocolSpecimens length = %d; want 1 (dedup)", len(items))
	}
	if items[0].Count != 2 {
		t.Fatalf("ProtocolSpecimens[0].Count = %d; want 2", items[0].Count)
	}
	if !items[0].LastSeenAt.Equal(base.Add(20 * time.Second)) {
		t.Fatalf("ProtocolSpecimens[0].LastSeenAt = %v; want %v", items[0].LastSeenAt, base.Add(20*time.Second))
	}
}

func TestSpecimenRejectsImplementedFamily(t *testing.T) {
	store := specimenPassiveStoreWithCollaborator(busObservabilityTestCollaborator{
		implemented: []string{"B509", "B516", "B524", "B555"},
	})
	base := time.Now().UTC()
	store.now = func() time.Time { return base.Add(10 * time.Second) }

	// B509 (0xB5, 0x09) is an implemented family.
	store.OnPassiveClassifiedEvent(observabilityPassiveTransactionEvent(base.Add(10*time.Second), 0x10, 0x08, 0xB5, 0x09))
	// B524 (0xB5, 0x24) is an implemented family.
	store.OnPassiveClassifiedEvent(observabilityPassiveTransactionEvent(base.Add(11*time.Second), 0x10, 0x08, 0xB5, 0x24))
	// B516 (0xB5, 0x16) is an implemented family.
	store.OnPassiveClassifiedEvent(observabilityPassiveTransactionEvent(base.Add(12*time.Second), 0x15, 0x26, 0xB5, 0x16))
	// B555 (0xB5, 0x55) is an implemented family.
	store.OnPassiveClassifiedEvent(observabilityPassiveTransactionEvent(base.Add(13*time.Second), 0x15, 0x26, 0xB5, 0x55))

	items := store.ProtocolSpecimens("")
	if len(items) != 0 {
		t.Fatalf("ProtocolSpecimens length = %d; want 0 (all implemented families rejected)", len(items))
	}
}

func TestSpecimenFamilyFilter(t *testing.T) {
	store := specimenPassiveStore()
	base := time.Now().UTC()
	store.now = func() time.Time { return base.Add(30 * time.Second) }

	// Two different non-implemented families.
	store.OnPassiveClassifiedEvent(observabilityPassiveTransactionEvent(base.Add(10*time.Second), 0x10, 0x08, 0x07, 0x04))
	store.OnPassiveClassifiedEvent(observabilityPassiveTransactionEvent(base.Add(20*time.Second), 0x15, 0x26, 0x08, 0x00))

	all := store.ProtocolSpecimens("")
	if len(all) != 2 {
		t.Fatalf("ProtocolSpecimens (all) length = %d; want 2", len(all))
	}

	filtered := store.ProtocolSpecimens("0704")
	if len(filtered) != 1 {
		t.Fatalf("ProtocolSpecimens (filtered 0704) length = %d; want 1", len(filtered))
	}
	if filtered[0].Family != "0704" {
		t.Fatalf("ProtocolSpecimens (filtered)[0].Family = %q; want %q", filtered[0].Family, "0704")
	}

	empty := store.ProtocolSpecimens("ZZZZ")
	if len(empty) != 0 {
		t.Fatalf("ProtocolSpecimens (no match) length = %d; want 0", len(empty))
	}
}

func TestSpecimenRingBufferEviction(t *testing.T) {
	store := specimenPassiveStore()
	base := time.Now().UTC()

	// Push specimenMaxPerFamily + 1 unique entries into one family.
	for i := 0; i <= specimenMaxPerFamily; i++ {
		now := base.Add(time.Duration(i) * time.Second)
		store.now = func() time.Time { return now }
		event := PassiveClassifiedEvent{
			Kind:      PassiveClassifiedEventTransaction,
			FrameType: protocol.FrameTypeInitiatorTarget,
			Request: protocol.Frame{
				Source:    0x10,
				Target:    0x08,
				Primary:   0x07,
				Secondary: 0x04,
				Data:      []byte{byte(i)}, // unique data per entry
			},
			Response: protocol.Frame{
				Source:    0x08,
				Target:    0x10,
				Primary:   0x07,
				Secondary: 0x04,
				Data:      []byte{0x02},
			},
			HasRequest:  true,
			HasResponse: true,
			ObservedAt:  now,
			Timing: PassiveTimingMarkers{
				RequestStart:  now.Add(-50 * time.Millisecond),
				RequestEnd:    now.Add(-25 * time.Millisecond),
				ResponseStart: now.Add(-20 * time.Millisecond),
				ResponseEnd:   now.Add(-5 * time.Millisecond),
				Terminal:      now,
			},
		}
		store.OnPassiveClassifiedEvent(event)
	}

	items := store.ProtocolSpecimens("0704")
	if len(items) != specimenMaxPerFamily {
		t.Fatalf("ProtocolSpecimens length = %d; want %d (ring buffer cap)", len(items), specimenMaxPerFamily)
	}

	// The oldest entry (Data=0x00) should have been evicted.
	for _, item := range items {
		if item.RequestHex == "00" {
			t.Fatalf("ProtocolSpecimens contains evicted entry with RequestHex=00")
		}
	}
}

func TestSpecimenSummaryFields(t *testing.T) {
	store := specimenPassiveStore()
	base := time.Now().UTC()
	store.now = func() time.Time { return base.Add(10 * time.Second) }

	store.OnPassiveClassifiedEvent(observabilityPassiveTransactionEvent(base.Add(10*time.Second), 0x10, 0x08, 0x07, 0x04))
	store.OnPassiveClassifiedEvent(observabilityPassiveTransactionEvent(base.Add(11*time.Second), 0x15, 0x26, 0x08, 0x00))

	snapshot := store.Snapshot()
	if snapshot.Summary.SpecimenFamilies != 2 {
		t.Fatalf("Summary.SpecimenFamilies = %d; want 2", snapshot.Summary.SpecimenFamilies)
	}
	if snapshot.Summary.SpecimenCount != 2 {
		t.Fatalf("Summary.SpecimenCount = %d; want 2", snapshot.Summary.SpecimenCount)
	}
}

func TestSpecimenMaxFamiliesCapDropsSilently(t *testing.T) {
	store := specimenPassiveStore()
	base := time.Now().UTC()
	store.now = func() time.Time { return base.Add(10 * time.Second) }

	// Fill to specimenMaxFamilies (64) by varying both primary and secondary.
	for i := 0; i < specimenMaxFamilies; i++ {
		primary := byte(0xA0 + i/256)
		secondary := byte(i % 256)
		store.OnPassiveClassifiedEvent(observabilityPassiveTransactionEvent(base.Add(time.Duration(i)*time.Second), 0x10, 0x08, primary, secondary))
	}
	if got := len(store.ProtocolSpecimens("")); got != specimenMaxFamilies {
		t.Fatalf("specimens after filling %d families = %d; want %d", specimenMaxFamilies, got, specimenMaxFamilies)
	}

	// 65th family should be silently dropped.
	store.OnPassiveClassifiedEvent(observabilityPassiveTransactionEvent(base.Add(100*time.Second), 0x10, 0x08, 0xFF, 0xFF))
	if got := len(store.ProtocolSpecimens("")); got != specimenMaxFamilies {
		t.Fatalf("specimens after 65th family = %d; want %d (cap enforced)", got, specimenMaxFamilies)
	}
}

func TestSpecimenConcurrentReadWrite(t *testing.T) {
	store := specimenPassiveStore()
	base := time.Now().UTC()
	store.now = func() time.Time { return base.Add(10 * time.Second) }

	done := make(chan struct{})
	// Writer goroutine.
	go func() {
		defer close(done)
		for i := 0; i < 200; i++ {
			store.OnPassiveClassifiedEvent(observabilityPassiveTransactionEvent(
				base.Add(time.Duration(i)*time.Millisecond), 0x10, 0x08, 0x07, 0x04,
			))
		}
	}()
	// Concurrent reader.
	for i := 0; i < 200; i++ {
		_ = store.ProtocolSpecimens("")
	}
	<-done
	items := store.ProtocolSpecimens("")
	if len(items) == 0 {
		t.Fatal("ProtocolSpecimens empty after concurrent writes")
	}
}

func observabilityCoherentB524TransactionEvent(observedAt time.Time, source, target byte) PassiveClassifiedEvent {
	const (
		opcode     = byte(0x06)
		op         = byte(0x00) // read
		group      = byte(0x03)
		instance   = byte(0x01)
		addrLo     = byte(0x22)
		addrHi     = byte(0x00)
		statusByte = byte(0x00)
	)
	requestData := []byte{opcode, op, group, instance, addrLo, addrHi}
	responseData := []byte{statusByte, group, addrLo, addrHi, 0x12, 0x34}
	return PassiveClassifiedEvent{
		Kind:      PassiveClassifiedEventTransaction,
		FrameType: protocol.FrameTypeInitiatorTarget,
		Request: protocol.Frame{
			Source:    source,
			Target:    target,
			Primary:   0xB5,
			Secondary: 0x24,
			Data:      requestData,
		},
		Response: protocol.Frame{
			Source: target,
			Target: source,
			Data:   responseData,
		},
		HasRequest:  true,
		HasResponse: true,
		ObservedAt:  observedAt,
	}
}

func TestEvidenceBuffer_StrongEvidenceUsesCanonicalRequestLayout(t *testing.T) {
	base := time.Now().UTC()

	// Source 0x10 is initiator-capable (filtered), so we use it for
	// source. Target 0x15 is the responder under test.
	event := observabilityCoherentB524TransactionEvent(base.Add(10*time.Second), 0x10, 0x15)
	store := specimenPassiveStoreWithCollaborator(busObservabilityTestCollaborator{
		evidence: []busObservabilityTestEvidence{{request: event.Request, response: event.Response, strong: true}},
	})
	store.now = func() time.Time { return base.Add(10 * time.Second) }
	store.OnPassiveClassifiedEvent(event)

	promoted := store.EvidenceBuffer().PromotedAddresses()
	hasResponder := false
	for _, addr := range promoted {
		if addr == 0x15 {
			hasResponder = true
		}
	}
	if !hasResponder {
		t.Fatalf("canonical-layout coherent B524 transaction targeting 0x15 did not promote on single observation; promoted=%v", promoted)
	}
}

func TestEvidenceBuffer_FiltersInitiatorCapableAddresses(t *testing.T) {
	store := specimenPassiveStore()
	base := time.Now().UTC()
	store.now = func() time.Time { return base.Add(10 * time.Second) }

	// Two non-coherent transactions sourced from 0x31 (initiator-
	// capable) targeting 0x08. Each event records 0x31 as
	// tx_request_source weak evidence. Without the filter, two
	// observations would promote 0x31.
	store.OnPassiveClassifiedEvent(observabilityPassiveTransactionEvent(base.Add(10*time.Second), 0x31, 0x08, 0xB5, 0x09))
	store.OnPassiveClassifiedEvent(observabilityPassiveTransactionEvent(base.Add(11*time.Second), 0x31, 0x08, 0xB5, 0x09))

	promoted := store.EvidenceBuffer().PromotedAddresses()
	for _, addr := range promoted {
		if addr == 0x31 {
			t.Fatalf("initiator-capable address 0x31 promoted from passive evidence; promoter would issue probes to a non-target-capable address. promoted=%v", promoted)
		}
	}
}

func TestEvidenceBuffer_RecordsB524ResponseAsStrongEvidence(t *testing.T) {
	base := time.Now().UTC()

	event := observabilityCoherentB524TransactionEvent(base.Add(10*time.Second), 0x10, 0x15)
	store := specimenPassiveStoreWithCollaborator(busObservabilityTestCollaborator{
		evidence: []busObservabilityTestEvidence{{request: event.Request, response: event.Response, strong: true}},
	})
	store.now = func() time.Time { return base.Add(10 * time.Second) }

	if store.EvidenceBuffer() == nil {
		t.Fatal("specimen store has no evidence buffer; runtime promotion pipeline disabled")
	}

	store.OnPassiveClassifiedEvent(event)

	promoted := store.EvidenceBuffer().PromotedAddresses()
	hasResponder := false
	for _, addr := range promoted {
		if addr == 0x15 {
			hasResponder = true
		}
	}
	if !hasResponder {
		t.Fatalf("coherent B524 transaction targeting 0x15 did not promote 0x15; promoted=%v", promoted)
	}
}

func TestEvidenceBuffer_DoesNotPromoteOnSingleWeakBroadcast(t *testing.T) {
	store := specimenPassiveStore()
	base := time.Now().UTC()
	store.now = func() time.Time { return base.Add(10 * time.Second) }

	store.OnPassiveClassifiedEvent(observabilityPassiveBroadcastEvent(base.Add(10*time.Second), 0x15, 0x07, 0xFF))

	promoted := store.EvidenceBuffer().PromotedAddresses()
	for _, addr := range promoted {
		if addr == 0x15 {
			t.Fatalf("single broadcast observation must not promote 0x15; promoted=%v", promoted)
		}
	}
}

func TestEvidenceBuffer_PromotesOnTwoWeakObservations(t *testing.T) {
	store := specimenPassiveStore()
	base := time.Now().UTC()
	store.now = func() time.Time { return base.Add(10 * time.Second) }

	// Two distinct initiator-class frames where 0x15 is the initiator.
	// Each contributes one weak observation.
	store.OnPassiveClassifiedEvent(observabilityPassiveMasterFrameEvent(base.Add(10*time.Second), 0x15, 0x08, 0xB5, 0x09))
	store.OnPassiveClassifiedEvent(observabilityPassiveMasterFrameEvent(base.Add(20*time.Second), 0x15, 0x08, 0xB5, 0x09))

	promoted := store.EvidenceBuffer().PromotedAddresses()
	hasResponder := false
	for _, addr := range promoted {
		if addr == 0x15 {
			hasResponder = true
		}
	}
	if !hasResponder {
		t.Fatalf("two weak observations on 0x15 did not promote; promoted=%v", promoted)
	}
}

func TestEvidenceBuffer_FiltersAdmittedSource(t *testing.T) {
	store := specimenPassiveStore()
	base := time.Now().UTC()
	store.now = func() time.Time { return base.Add(10 * time.Second) }

	store.SetAdmittedSourceProvider(func() byte { return 0x71 })

	store.OnPassiveClassifiedEvent(observabilityCoherentB524TransactionEvent(base.Add(10*time.Second), 0x71, 0x08))
	store.OnPassiveClassifiedEvent(observabilityCoherentB524TransactionEvent(base.Add(11*time.Second), 0x71, 0x08))

	promoted := store.EvidenceBuffer().PromotedAddresses()
	for _, addr := range promoted {
		if addr == 0x71 {
			t.Fatalf("admitted source 0x71 promoted from passive evidence; promoted=%v", promoted)
		}
	}
}

func TestEvidenceBuffer_FiltersBroadcastAndSyn(t *testing.T) {
	store := specimenPassiveStore()
	base := time.Now().UTC()
	store.now = func() time.Time { return base.Add(10 * time.Second) }

	// Initiator-class frames whose target is a protocol artifact — exercises
	// the target-side filter path. Source 0x10 is a real responder
	// address (not under test); the assertion is that the target
	// (0xFE/0xAA) never enters promotion.
	store.OnPassiveClassifiedEvent(observabilityPassiveMasterFrameEvent(base.Add(10*time.Second), 0x10, 0xFE, 0xB5, 0x09))
	store.OnPassiveClassifiedEvent(observabilityPassiveMasterFrameEvent(base.Add(11*time.Second), 0x10, 0xAA, 0xB5, 0x09))

	promoted := store.EvidenceBuffer().PromotedAddresses()
	for _, addr := range promoted {
		if addr == 0xFF || addr == 0xFE || addr == 0xAA || addr < 0x03 {
			t.Fatalf("protocol-artifact address 0x%02X promoted from passive evidence; promoted=%v", addr, promoted)
		}
	}
}

func TestEvidenceBuffer_BroadcastSourceIsPresenceOnlyDoesNotPromote(t *testing.T) {
	store := specimenPassiveStore()
	base := time.Now().UTC()
	store.now = func() time.Time { return base.Add(10 * time.Second) }

	// 5 sign-of-life broadcasts from 0x07 (PIC initiator class).
	// On a healthy bus these arrive every few seconds. With weak-
	// strength evidence, two of these would promote 0x07. With
	// presence-only strength, no number of broadcasts promote it.
	for i := 0; i < 5; i++ {
		store.OnPassiveClassifiedEvent(observabilityPassiveBroadcastEvent(
			base.Add(time.Duration(10+i)*time.Second), 0x07, 0x07, 0xFF))
	}

	promoted := store.EvidenceBuffer().PromotedAddresses()
	for _, addr := range promoted {
		if addr == 0x07 {
			t.Fatalf("broadcast source 0x07 promoted after %d sign-of-life observations; presence-only contract violated. promoted=%v", 5, promoted)
		}
	}
}

func TestEvidenceBuffer_StrongEvidenceRequiresCoherentB524Echo(t *testing.T) {
	base := time.Now().UTC()

	// This pair has a false strength decision.
	event := PassiveClassifiedEvent{
		Kind:      PassiveClassifiedEventTransaction,
		FrameType: protocol.FrameTypeInitiatorTarget,
		Request: protocol.Frame{
			Source:    0x10,
			Target:    0x42,
			Primary:   0xB5,
			Secondary: 0x24,
			Data:      []byte{0x06, 0x00, 0x03, 0x01, 0x22, 0x00},
		},
		Response: protocol.Frame{
			Source: 0x42,
			Target: 0x10,
			Data:   []byte{0x99, 0x99, 0x99, 0x99},
		},
		HasRequest:  true,
		HasResponse: true,
		ObservedAt:  base.Add(10 * time.Second),
	}
	store := specimenPassiveStoreWithCollaborator(busObservabilityTestCollaborator{
		evidence: []busObservabilityTestEvidence{{request: event.Request, response: event.Response, strong: false}},
	})
	store.now = func() time.Time { return base.Add(10 * time.Second) }
	store.OnPassiveClassifiedEvent(event)

	promoted := store.EvidenceBuffer().PromotedAddresses()
	for _, addr := range promoted {
		if addr == 0x42 {
			t.Fatalf("phantom address 0x42 promoted after single non-coherent B524 response; phantom-promotion guard violated. promoted=%v", promoted)
		}
	}
}

func TestEchoMismatchZeroByteClassifiedByByteKnown(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		outcome   protocol.BusOutcomeClass
		byteKnown bool
		want      string
		notWant   string
	}{
		{"marker_known", protocol.BusOutcomeEchoMismatch, true, "post_grant_ack", "byte_unknown"},
		{"marker_unknown", protocol.BusOutcomeEchoMismatch, false, "byte_unknown", "post_grant_ack"},
		{"no_marker_known", 0, true, "post_grant_ack", "byte_unknown"},
		{"no_marker_unknown", 0, false, "byte_unknown", "post_grant_ack"},
	}
	for _, c := range cases {
		c := c
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			store, _ := echoMismatchTestStore()
			if err := store.OnBusEvent(protocol.BusEvent{
				Kind:      protocol.BusEventEchoMismatch,
				Outcome:   c.outcome,
				Byte:      0x00,
				ByteKnown: c.byteKnown,
			}); err != nil {
				t.Fatal(err)
			}
			assertEchoMismatchCount(t, store, 1)
			assertEchoMismatchSubclass(t, store, c.want, 1)
			assertEchoMismatchSubclass(t, store, c.notWant, 0)
		})
	}
}

func TestEchoMismatchKnownZeroByteReemitCountedOnce(t *testing.T) {
	t.Parallel()
	store, _ := echoMismatchTestStore()
	_ = store.OnBusEvent(protocol.BusEvent{
		Kind: protocol.BusEventEchoMismatch, Outcome: protocol.BusOutcomeEchoMismatch,
		Byte: 0x00, ByteKnown: true,
	})
	_ = store.OnBusEvent(protocol.BusEvent{
		Kind: protocol.BusEventEchoMismatch, Outcome: protocol.BusOutcomeEchoMismatch,
	})
	assertEchoMismatchCount(t, store, 1)
	assertEchoMismatchSubclass(t, store, "post_grant_ack", 1)
	assertEchoMismatchSubclass(t, store, "byte_unknown", 0)
}

func TestEchoMismatchNonZeroKnownByteClassificationUnchanged(t *testing.T) {
	t.Parallel()
	cases := []struct {
		observed byte
		escaped  bool
		want     string
	}{
		{0xF1, false, "post_grant_collision_initiator"},
		{0x15, false, "post_grant_collision_target"},
		{protocol.SymbolSyn, false, "pre_echo_syn_raw"},
		{protocol.SymbolSyn, true, "pre_echo_syn_escaped_data"},
	}
	for _, c := range cases {
		c := c
		t.Run(c.want, func(t *testing.T) {
			t.Parallel()
			store, _ := echoMismatchTestStore()
			if err := store.OnBusEvent(protocol.BusEvent{
				Kind: protocol.BusEventEchoMismatch, Outcome: protocol.BusOutcomeEchoMismatch,
				Byte: c.observed, ByteKnown: true, EchoWasEscaped: c.escaped,
			}); err != nil {
				t.Fatal(err)
			}
			assertEchoMismatchCount(t, store, 1)
			assertEchoMismatchSubclass(t, store, c.want, 1)
			assertEchoMismatchSubclass(t, store, "byte_unknown", 0)
		})
	}
}

func echoMismatchTestStore() (*BusObservabilityStore, *time.Time) {
	store := NewBusObservabilityStore(DefaultConfig())
	now := time.Unix(1_700_000_000, 0)
	store.now = func() time.Time { return now }
	return store, &now
}

func echoMismatchEvent(observed byte, escaped bool) protocol.BusEvent {
	return protocol.BusEvent{
		Kind:           protocol.BusEventEchoMismatch,
		Outcome:        protocol.BusOutcomeEchoMismatch,
		Byte:           observed,
		ByteKnown:      observed != 0,
		EchoWasEscaped: escaped,
	}
}

func TestEchoMismatchGenericCountedOnceWithAndWithoutReemit(t *testing.T) {
	t.Parallel()
	want := classifyEchoMismatchSubclass(0x42, false)
	if !strings.HasPrefix(want, "post_grant_collision_") {
		t.Fatalf("classifier(0x42) = %q; want post_grant_collision_*", want)
	}
	for _, reemit := range []bool{true, false} {
		store, _ := echoMismatchTestStore()
		if err := store.OnBusEvent(echoMismatchEvent(0x42, false)); err != nil {
			t.Fatal(err)
		}
		if reemit {
			if err := store.OnBusEvent(protocol.BusEvent{Kind: protocol.BusEventEchoMismatch, Outcome: protocol.BusOutcomeEchoMismatch}); err != nil {
				t.Fatal(err)
			}
		}
		assertEchoMismatchCount(t, store, 1)
		assertEchoMismatchSubclass(t, store, want, 1)
		assertEchoMismatchSubclass(t, store, "post_grant_ack", 0)
		assertEchoMismatchSubclass(t, store, "byte_unknown", 0)
	}
}

func TestEchoMismatchByteLessOutsideReemitWindowIsByteUnknown(t *testing.T) {
	t.Parallel()
	store, now := echoMismatchTestStore()
	_ = store.OnBusEvent(echoMismatchEvent(0x42, false))
	*now = now.Add(echoMismatchReemitWindow + time.Millisecond)
	_ = store.OnBusEvent(echoMismatchEvent(0, false))
	assertEchoMismatchCount(t, store, 2)
	assertEchoMismatchSubclass(t, store, "byte_unknown", 1)

	_ = store.OnBusEvent(echoMismatchEvent(0x42, true))
	_ = store.OnBusEvent(echoMismatchEvent(0, false))
	*now = now.Add(echoMismatchReemitWindow + time.Millisecond)
	_ = store.OnBusEvent(echoMismatchEvent(0, false))
	assertEchoMismatchCount(t, store, 4)
	assertEchoMismatchSubclass(t, store, "byte_unknown", 2)
}

func TestEchoMismatchZeroByteAndReemitCountedOnce(t *testing.T) {
	t.Parallel()
	store, _ := echoMismatchTestStore()
	_ = store.OnBusEvent(echoMismatchEvent(0, false))
	_ = store.OnBusEvent(echoMismatchEvent(0, false))
	assertEchoMismatchCount(t, store, 1)
	assertEchoMismatchSubclass(t, store, "byte_unknown", 1)
}

func TestEchoMismatchDifferentRequestIsNotReemit(t *testing.T) {
	t.Parallel()
	store, _ := echoMismatchTestStore()
	first := echoMismatchEvent(0x42, false)
	first.HasRequest = true
	first.Request = protocol.Frame{Source: 0x10, Target: 0x15, Primary: 0xB5, Secondary: 0x09, Data: []byte{1}}
	other := echoMismatchEvent(0, false)
	other.HasRequest = true
	other.Request = protocol.Frame{Source: 0x10, Target: 0x15, Primary: 0xB5, Secondary: 0x09, Data: []byte{2}}
	_ = store.OnBusEvent(first)
	_ = store.OnBusEvent(other)
	assertEchoMismatchCount(t, store, 2)
	assertEchoMismatchSubclass(t, store, "byte_unknown", 1)
}

func TestEchoMismatchEscapePairCounterResetIsAttributed(t *testing.T) {
	t.Parallel()
	store, now := echoMismatchTestStore()
	var lead uint64 = 5
	store.SetEscapePairFailureProvider(func() (uint64, uint64) { return lead, 0 })
	for i := 0; i < 5; i++ {
		_ = store.OnBusEvent(echoMismatchEvent(0, false))
	}
	lead = 1
	*now = now.Add(time.Second)
	_ = store.OnBusEvent(echoMismatchEvent(0, false))
	assertEchoMismatchSubclass(t, store, "escape_pair_verify", 6)
}

func TestEchoMismatchReemitWindowClearedByOtherEvent(t *testing.T) {
	t.Parallel()
	store, _ := echoMismatchTestStore()
	_ = store.OnBusEvent(echoMismatchEvent(0x42, false))
	_ = store.OnBusEvent(protocol.BusEvent{Kind: protocol.BusEventTimeout, Outcome: protocol.BusOutcomeTimeout})
	_ = store.OnBusEvent(echoMismatchEvent(0, false))
	assertEchoMismatchSubclass(t, store, "byte_unknown", 1)
}

func TestEchoMismatchByteLessIsByteUnknown(t *testing.T) {
	t.Parallel()
	store, _ := echoMismatchTestStore()
	store.SetEscapePairFailureProvider(func() (uint64, uint64) { return 0, 0 })
	_ = store.OnBusEvent(echoMismatchEvent(0, false))
	assertEchoMismatchCount(t, store, 1)
	assertEchoMismatchSubclass(t, store, "byte_unknown", 1)
	assertEchoMismatchSubclass(t, store, "post_grant_ack", 0)
	assertEchoMismatchSubclass(t, store, "escape_pair_verify", 0)
}

func TestEchoMismatchEscapePairFailureGetsOwnSubclass(t *testing.T) {
	t.Parallel()
	store, _ := echoMismatchTestStore()
	var lead, suffix uint64
	store.SetEscapePairFailureProvider(func() (uint64, uint64) { return lead, suffix })

	lead = 1
	_ = store.OnBusEvent(echoMismatchEvent(0, false))
	assertEchoMismatchSubclass(t, store, "escape_pair_verify", 1)
	_ = store.OnBusEvent(echoMismatchEvent(0, false))
	assertEchoMismatchSubclass(t, store, "escape_pair_verify", 1)
	assertEchoMismatchSubclass(t, store, "byte_unknown", 1)

	suffix = 1
	_ = store.OnBusEvent(echoMismatchEvent(0, false))
	assertEchoMismatchSubclass(t, store, "escape_pair_verify", 2)
	assertEchoMismatchCount(t, store, 3)
	assertEchoMismatchSubclass(t, store, "post_grant_ack", 0)
}

func TestEchoMismatchMixedSequenceAfterEscapePairCountsOnce(t *testing.T) {
	t.Parallel()
	store, _ := echoMismatchTestStore()
	var lead uint64 = 1
	store.SetEscapePairFailureProvider(func() (uint64, uint64) { return lead, 0 })
	_ = store.OnBusEvent(echoMismatchEvent(0, false))
	_ = store.OnBusEvent(echoMismatchEvent(0x42, false))
	_ = store.OnBusEvent(echoMismatchEvent(0, false))
	assertEchoMismatchCount(t, store, 2)
	assertEchoMismatchSubclass(t, store, "escape_pair_verify", 1)
}

func TestEchoMismatchTimeoutSettlesEscapePairFailure(t *testing.T) {
	t.Parallel()
	store, now := echoMismatchTestStore()
	var lead uint64
	store.SetEscapePairFailureProvider(func() (uint64, uint64) { return lead, 0 })
	lead = 1
	_ = store.OnBusEvent(protocol.BusEvent{Kind: protocol.BusEventTimeout, Outcome: protocol.BusOutcomeTimeout})
	*now = now.Add(time.Second)
	_ = store.OnBusEvent(echoMismatchEvent(0, false))
	assertEchoMismatchCount(t, store, 1)
	assertEchoMismatchSubclass(t, store, "byte_unknown", 1)
	assertEchoMismatchSubclass(t, store, "escape_pair_verify", 0)
}

func TestEchoMismatchEqualTotalsAcrossGenerationAreClassifiedByGeneration(t *testing.T) {
	t.Parallel()
	store, now := echoMismatchTestStore()
	var lead, generation uint64 = 1, 1
	store.SetEscapePairFailureGenerationProvider(func() (uint64, uint64, uint64) { return lead, 0, generation })
	_ = store.OnBusEvent(echoMismatchEvent(0, false))
	// The replacement's first failure reports the same total.
	generation = 2
	*now = now.Add(time.Second)
	_ = store.OnBusEvent(echoMismatchEvent(0, false))
	assertEchoMismatchSubclass(t, store, "escape_pair_verify", 2)
	assertEchoMismatchSubclass(t, store, "byte_unknown", 0)
}

func TestClassify_PreEchoSyn_Raw(t *testing.T) {
	t.Parallel()

	if got := classifyEchoMismatchSubclass(protocol.SymbolSyn, false); got != "pre_echo_syn_raw" {
		t.Errorf("classifyEchoMismatchSubclass(0xAA, wasEscaped=false) = %q; want pre_echo_syn_raw (real wire SYN intrusion — Attack 1/3 class; mux SYN-suppression leak)", got)
	}
}

func TestClassify_PreEchoSyn_EscapedData(t *testing.T) {
	t.Parallel()

	if got := classifyEchoMismatchSubclass(protocol.SymbolSyn, true); got != "pre_echo_syn_escaped_data" {
		t.Errorf("classifyEchoMismatchSubclass(0xAA, wasEscaped=true) = %q; want pre_echo_syn_escaped_data (Attack 10: escape-decoded data byte from third-party frame's payload; wire-contention class)", got)
	}
}

func TestClassify_OtherSubclassesUnchanged_WithWasEscaped(t *testing.T) {
	t.Parallel()

	cases := []struct {
		readByte byte
		want     string
	}{
		{protocol.SymbolEscape, "post_grant_reserved"},
		{protocol.SymbolAck, "post_grant_ack"},
		{protocol.SymbolNack, "post_grant_nack"},
		{0xF1, "post_grant_collision_initiator"},
		{0x71, "post_grant_collision_initiator"},
		{0x15, "post_grant_collision_target"},
		{protocol.AddressBroadcast, "post_grant_collision_target"},
	}
	for _, tc := range cases {
		got1 := classifyEchoMismatchSubclass(tc.readByte, false)
		got2 := classifyEchoMismatchSubclass(tc.readByte, true)
		if got1 != tc.want {
			t.Errorf("classifyEchoMismatchSubclass(0x%02X, false) = %q; want %q", tc.readByte, got1, tc.want)
		}
		if got2 != tc.want {
			t.Errorf("classifyEchoMismatchSubclass(0x%02X, true) = %q; want %q (WasEscaped must not affect non-0xAA classification)", tc.readByte, got2, tc.want)
		}
	}
}

func TestClassifyEchoMismatchSubclass_AckByte(t *testing.T) {
	t.Parallel()

	if got := classifyEchoMismatchSubclass(protocol.SymbolAck, false); got != "post_grant_ack" {
		t.Errorf("classifyEchoMismatchSubclass(0x00=ACK) = %q; want post_grant_ack", got)
	}
}

func TestClassifyEchoMismatchSubclass_NackByte(t *testing.T) {
	t.Parallel()

	if got := classifyEchoMismatchSubclass(protocol.SymbolNack, false); got != "post_grant_nack" {
		t.Errorf("classifyEchoMismatchSubclass(0xFF=NACK) = %q; want post_grant_nack", got)
	}
}

func TestClassifyEchoMismatchSubclass_EscapeByte(t *testing.T) {
	t.Parallel()

	if got := classifyEchoMismatchSubclass(protocol.SymbolEscape, false); got != "post_grant_reserved" {
		t.Errorf("classifyEchoMismatchSubclass(0xA9=ESCAPE) = %q; want post_grant_reserved", got)
	}
}

func TestClassifyEchoMismatchSubclass_InitiatorAddresses(t *testing.T) {
	t.Parallel()

	// Sample of P0/P1 initiator-class addresses from sourceAddressTableV1.
	cases := []byte{0x10, 0x30, 0xF1, 0x71, 0x03, 0x13}
	for _, addr := range cases {
		if got := classifyEchoMismatchSubclass(addr, false); got != "post_grant_collision_initiator" {
			t.Errorf("classifyEchoMismatchSubclass(0x%02X) = %q; want post_grant_collision_initiator", addr, got)
		}
	}
}

func TestClassifyEchoMismatchSubclass_TargetAddresses(t *testing.T) {
	t.Parallel()

	// Sample target-class targets: companion bytes from the table
	// AND non-canonical addresses default to target.
	cases := []byte{0x15, 0x35, 0x08, 0x26, 0x42}
	for _, addr := range cases {
		if got := classifyEchoMismatchSubclass(addr, false); got != "post_grant_collision_target" {
			t.Errorf("classifyEchoMismatchSubclass(0x%02X) = %q; want post_grant_collision_target", addr, got)
		}
	}
}

func TestClassifyEchoMismatchSubclass_BroadcastByte(t *testing.T) {
	t.Parallel()

	if got := classifyEchoMismatchSubclass(protocol.AddressBroadcast, false); got != "post_grant_collision_target" {
		t.Errorf("classifyEchoMismatchSubclass(0xFE=broadcast) = %q; want post_grant_collision_target", got)
	}
}

func assertEchoMismatchCount(t *testing.T, store *BusObservabilityStore, want uint64) {
	t.Helper()
	for _, entry := range store.Snapshot().Summary.Errors {
		if entry.Scope == "active" && entry.Class == "echo_mismatch" && entry.Phase == "request" {
			if entry.Count != want {
				t.Errorf("active request echo mismatches = %d, want %d", entry.Count, want)
			}
			return
		}
	}
	t.Errorf("active request echo mismatch count is missing, want %d", want)
}

func assertEchoMismatchSubclass(t *testing.T, store *BusObservabilityStore, subclass string, want uint64) {
	t.Helper()
	if got := store.echoMismatchSubclasses[echoMismatchSubclassKey{Subclass: subclass}]; got != want {
		t.Errorf("echo mismatch subclass %q = %d, want %d", subclass, got, want)
	}
}

func TestBusObservabilityNilCollaboratorKeepsSpecimensAndWeakEvidence(t *testing.T) {
	store := specimenPassiveStore()
	base := time.Unix(1, 0).UTC()
	store.now = func() time.Time { return base }
	strongLooking := observabilityCoherentB524TransactionEvent(base, 0x10, 0x15)
	store.OnPassiveClassifiedEvent(strongLooking)
	if got := store.EvidenceBuffer().PromotedAddresses(); len(got) != 0 {
		t.Fatalf("single reply promoted with no collaborator: %v", got)
	}
	for i, secondary := range []byte{0x09, 0x16, 0x55} {
		store.OnPassiveClassifiedEvent(observabilityPassiveTransactionEvent(
			base, 0x10, byte(0x20+i), 0xB5, secondary,
		))
	}
	store.OnPassiveClassifiedEvent(observabilityPassiveTransactionEvent(base, 0x10, 0x26, 0x12, 0x34))

	var families []string
	for _, specimen := range store.ProtocolSpecimens("") {
		families = append(families, specimen.Family)
	}
	if want := []string{"1234", "B509", "B516", "B524", "B555"}; !slices.Equal(families, want) {
		t.Fatalf("specimen families = %v, want %v", families, want)
	}
}

func TestBusObservabilityProtectsOnlyConfiguredEvidenceSeed(t *testing.T) {
	addresses := []byte{0x06, 0x08, 0x12, 0x15, 0x26, 0x42}
	for _, tc := range []struct {
		name string
		seed []byte
	}{
		{name: "configured", seed: addresses},
		{name: "unset"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := DefaultConfig()
			cfg.EvidenceBaselineTopologySeed = tc.seed
			store := NewBusObservabilityStore(cfg)
			buf := store.EvidenceBuffer()
			if buf == nil {
				t.Fatal("evidence buffer was not constructed")
			}
			now := time.Unix(1, 0).UTC()
			store.now = func() time.Time { return now }
			for _, addr := range addresses {
				store.OnPassiveClassifiedEvent(observabilityPassiveBroadcastEvent(now, addr, 0x12, 0x34))
				if !discovery.Contains(buf, addr) {
					t.Fatalf("initial address 0x%02X was not recorded", addr)
				}
			}
			for addr := byte(3); addr < 0xFE; addr++ {
				if !slices.Contains(addresses, addr) {
					store.OnPassiveClassifiedEvent(observabilityPassiveBroadcastEvent(now, addr, 0x12, 0x34))
				}
			}
			if got := buf.Len(); got != 128 {
				t.Fatalf("retained %d addresses, want 128 after flooding", got)
			}
			for _, addr := range addresses {
				want := slices.Contains(tc.seed, addr)
				if got := discovery.Contains(buf, addr); got != want {
					t.Errorf("initial address 0x%02X retained = %t, want %t", addr, got, want)
				}
			}
		})
	}
}

func TestClassifyFamilyUsesBothCommandBytes(t *testing.T) {
	const hexDigits = "0123456789ABCDEF"
	for primary := 0; primary < 256; primary++ {
		for secondary := 0; secondary < 256; secondary++ {
			want := string([]byte{
				hexDigits[primary>>4], hexDigits[primary&15],
				hexDigits[secondary>>4], hexDigits[secondary&15],
			})
			if got := classifyFamily(protocol.Frame{Primary: byte(primary), Secondary: byte(secondary)}); got != want {
				t.Fatalf("classifyFamily(%02X, %02X) = %q, want %q", primary, secondary, got, want)
			}
		}
	}
}

func TestBusObservabilityConfigDefaultsAndPreSetPassiveThresholds(t *testing.T) {
	type thresholds struct {
		outer, connected, postReset                  time.Duration
		completedTransactions, postResetTransactions int
	}
	defaults := thresholds{5 * time.Minute, 30 * time.Second, 5 * time.Second, 20, 10}
	for _, tc := range []struct {
		name string
		cfg  Config
		want thresholds
	}{
		{name: "default config", cfg: DefaultConfig(), want: defaults},
		{name: "zero config fallback", cfg: applyDefaults(Config{}), want: defaults},
		{name: "pre-set passive transport", cfg: applyDefaults(Config{PassiveTransport: &transport.ENHTransport{}}), want: thresholds{outer: 5 * time.Minute}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := tc.cfg
			got := thresholds{
				cfg.ObserveFirstWarmupOuterWindow, cfg.ObserveFirstWarmupConnectedWindow,
				cfg.ObserveFirstWarmupPostResetWindow, cfg.ObserveFirstWarmupCompletedTransactions,
				cfg.ObserveFirstWarmupPostResetTransactions,
			}
			if got != tc.want {
				t.Errorf("warmup thresholds = %+v, want %+v", got, tc.want)
			}
			gotBudgets := []int{cfg.ObserveFirstSeriesBudget, cfg.ObserveFirstRecentMessageCapacity, cfg.ObserveFirstPeriodicityCapacity}
			if want := []int{1024, 1024, 256}; !slices.Equal(gotBudgets, want) {
				t.Errorf("series, message and periodicity budgets = %v, want %v", gotBudgets, want)
			}
			if cfg.ObserveFirstPeriodicityStaleTTL != time.Hour || cfg.BroadcastListen || cfg.EvidenceBaselineTopologySeed != nil {
				t.Errorf("TTL = %v, broadcast = %t, seed = %v", cfg.ObserveFirstPeriodicityStaleTTL, cfg.BroadcastListen, cfg.EvidenceBaselineTopologySeed)
			}
		})
	}
}

func TestBusObservabilityBufferedWarmupAfterTwoTransactions(t *testing.T) {
	base := time.Unix(1, 0).UTC()
	cfg := DefaultConfig()
	cfg.BroadcastListen = true
	cfg.TransportConfig = TransportConfig{Protocol: TransportENS, Network: "tcp", Address: "127.0.0.1:19183"}
	cfg.ObserveFirstWarmupConnectedWindow = time.Millisecond
	cfg.ObserveFirstWarmupCompletedTransactions = 2
	store := NewBusObservabilityStore(cfg)
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Fatalf("store.Close error = %v", err)
		}
	})
	now := base
	store.now = func() time.Time { return now }
	store.passive.processStartedAt = base
	store.passiveStartWarmupLocked(base, false)
	first := observabilityPassiveTransactionEvent(base, 0xF7, 0x15, 0xB5, 0x24)
	first.Request.Data, first.Response.Data = []byte{0x08, 0x10}, []byte{0x01, 0x42}
	store.OnPassiveClassifiedEvent(first)
	if store.passive.completedTransactions == 0 {
		t.Fatal("completedTransactions after first normalized transaction = 0; want > 0")
	}
	if got := store.passive.state; got != "warming_up" {
		t.Fatalf("passive state after first normalized transaction = %q; want warming_up", got)
	}

	now = base.Add(20 * time.Millisecond)
	second := observabilityPassiveTransactionEvent(now, 0xF7, 0x15, 0xB5, 0x24)
	second.Request.Data, second.Response.Data = []byte{0x08, 0x10}, []byte{0x02, 0x24}
	store.OnPassiveClassifiedEvent(second)
	if got := store.passive.state; got != "available" {
		t.Fatalf("passive state after second normalized transaction = %q; want available", got)
	}
	if store.passive.probeOutcomes["confirmed"] == 0 {
		t.Fatal("confirmed probe outcomes = 0; want > 0 after second normalized transaction")
	}
}

func TestBusObservabilitySyntheticReplay(t *testing.T) {
	// Other engine tests exercise both states of the process-wide dedup metric.
	previousDedupState := observeFirstDedupState.Value()
	observeFirstDedupState.Set("healthy")
	t.Cleanup(func() { observeFirstDedupState.Set(previousDedupState) })

	clock := time.Unix(1, 0).UTC()
	transactions := busObservabilityReplayTransactions(clock)
	strong := transactions[2]
	cfg := busObservabilityReplayConfig()
	cfg.Collaborator = busObservabilityTestCollaborator{
		implemented: []string{"B509", "B516", "B524", "B555"},
		evidence:    []busObservabilityTestEvidence{{request: strong.Request, response: strong.Response, strong: true}},
	}
	store := NewBusObservabilityStore(cfg)
	identification := NewIdentificationEvidenceStore(func() time.Time { return clock })
	replayBusObservability(t, store, identification, transactions, &clock)

	for _, view := range []struct {
		name string
		got  any
		want string
	}{
		{"recent messages", store.RecentMessages(0), `[
  {"Scope":"active","Family":"0704","FrameType":"initiator_target","Outcome":"success","ObservedAt":"1970-01-01T00:00:02Z","Source":113,"Target":21,"RequestLen":6,"ResponseLen":4},
  {"Scope":"passive","Family":"1234","FrameType":"initiator_target","Outcome":"success","ObservedAt":"1970-01-01T00:00:03Z","Source":16,"Target":38,"RequestLen":7,"ResponseLen":3},
  {"Scope":"passive","Family":"1234","FrameType":"initiator_target","Outcome":"success","ObservedAt":"1970-01-01T00:00:04Z","Source":16,"Target":38,"RequestLen":7,"ResponseLen":3},
  {"Scope":"passive","Family":"B524","FrameType":"initiator_target","Outcome":"success","ObservedAt":"1970-01-01T00:00:05Z","Source":16,"Target":21,"RequestLen":12,"ResponseLen":8}
]`},
		{"periodicity", store.PeriodicitySnapshot(), `[
  {"SourceBucket":"0x10","TargetBucket":"0x26","Primary":18,"Secondary":52,"Family":"1234","State":"warming_up","LastSeen":"1970-01-01T00:00:04Z","SampleCount":1,"LastInterval":1000000000,"MeanInterval":1000000000,"MinInterval":1000000000,"MaxInterval":1000000000},
  {"SourceBucket":"0x10","TargetBucket":"0x15","Primary":181,"Secondary":36,"Family":"B524","State":"warming_up","LastSeen":"1970-01-01T00:00:05Z","SampleCount":0,"LastInterval":0,"MeanInterval":0,"MinInterval":0,"MaxInterval":0}
]`},
		{"specimens", store.ProtocolSpecimens(""), `[
  {"family":"1234","source":16,"target":38,"frame_type":"initiator_target","request_hex":"01","response_hex":"02","request_len":7,"response_len":3,"outcome":"success","first_seen_at":"1970-01-01T00:00:03Z","last_seen_at":"1970-01-01T00:00:04Z","count":2}
]`},
		{"promoted addresses", store.EvidenceBuffer().PromotedAddresses(), `"FSY="`},
		{"summary", store.Snapshot().Summary, `{
  "busy": {"total_seconds":0.1,"windows":[{"window":"1m","ratio":0.0016666666666666668},{"window":"5m","ratio":0.0003333333333333334},{"window":"15m","ratio":0.00011111111111111112},{"window":"1h","ratio":2.777777777777778e-05}]},
  "counters": {"series_budget_overflow_total":0,"periodicity_budget_overflow_total":0},
  "errors": [{"scope":"passive","class":"decode_fault","phase":"terminal","count":1}],
  "frames": [{"scope":"active","source":"0x71","target":"0x15","family":"0704","frame_type":"initiator_target","count":1},{"scope":"passive","source":"0x10","target":"0x15","family":"B524","frame_type":"initiator_target","count":1},{"scope":"passive","source":"0x10","target":"0x26","family":"1234","frame_type":"initiator_target","count":2}],
  "last_updated_at": "1970-01-01T00:00:07Z",
  "messages": {"count":4,"capacity":1024},
  "periodicity": {"count":2,"capacity":256},
  "reconstructor": {"recoveries":[{"reason":"unexpected_syn","count":0},{"reason":"transport_reset","count":0},{"reason":"decode_fault","count":0}],"prefix_resync_skipped_total":0,"invalid_src_class_skipped_total":0},
  "specimen_count": 1,
  "specimen_families": 1,
  "status": {"capability":{"active_supported":true,"passive_supported":true,"broadcast_supported":true,"passive_available":false,"passive_state":"warming_up","endpoint_state":"unknown","tap_connected":false},"degraded":{"active":true,"reasons":["adapter_out_of_step"]},"feature_flags":{"observe_first_enabled":false,"passive_state_direct_apply":false,"passive_config_direct_apply":false,"external_write_policy":"record_only","last_updated_at":"1970-01-01T00:00:01Z","normalizations":["master_off_clamp"]},"last_updated_at":"1970-01-01T00:00:07Z","timing_quality":{"active":"estimated","passive":"estimated","busy":"estimated","periodicity":"estimated"},"transport_class":"enh","warmup":{"state":"warming_up","blocker":"post_reset_settling","completed_transactions":0,"required_transactions":10,"completion_mode":"thresholds_met"}}
}`},
	} {
		t.Run(view.name, func(t *testing.T) {
			assertBusObservabilityReplayJSON(t, view.got, view.want)
		})
	}
	t.Run("identification", func(t *testing.T) {
		assertBusObservabilityReplayJSON(t, identification.Snapshot(), `{
  "SessionID": "observer-19700101T000002.000000000Z",
  "Exchanges": [{"Address":21,"Sequence":1,"SessionID":"observer-19700101T000002.000000000Z","CapturedAt":"1970-01-01T00:00:02Z","Request":"cRUHBAA=","Response":"AgEC"}]
}`)
	})
}

func assertBusObservabilityReplayJSON(t *testing.T, value any, wantJSON string) {
	t.Helper()
	gotJSON, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	var got, want any
	if err := json.Unmarshal(gotJSON, &got); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(wantJSON), &want); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("replay mismatch:\ngot  %s\nwant %s", gotJSON, wantJSON)
	}
}

func replayBusObservability(t *testing.T, store *BusObservabilityStore, identification *IdentificationEvidenceStore, transactions []PassiveClassifiedEvent, clock *time.Time) {
	t.Helper()
	base := *clock
	store.now = func() time.Time { return *clock }
	store.lastUpdatedAt = base
	store.featureFlagsUpdatedAt = base
	store.passive.processStartedAt = base
	store.SetActiveArbitrationHoldProvider(func() string { return "adapter_out_of_step" })
	store.OnPassiveClassifiedEvent(PassiveClassifiedEvent{
		Kind: PassiveClassifiedEventDiscontinuity, DiscontinuityReason: PassiveDiscontinuityConnected, ObservedAt: base,
	})

	*clock = base.Add(time.Second)
	active := protocol.BusEvent{
		Kind: protocol.BusEventAttemptComplete, Outcome: protocol.BusOutcomeSuccess,
		HasRequest: true, HasResponse: true,
		Request:  protocol.Frame{Source: 0x71, Target: 0x15, Primary: 0x07, Secondary: 0x04},
		Response: protocol.Frame{Data: []byte{1, 2}},
	}
	if err := store.OnBusEvent(active); err != nil {
		t.Fatal(err)
	}
	if err := identification.OnBusEvent(active); err != nil {
		t.Fatal(err)
	}
	for _, event := range transactions {
		*clock = event.ObservedAt
		store.OnPassiveClassifiedEvent(event)
	}
	*clock = base.Add(6 * time.Second)
	store.OnPassiveClassifiedEvent(PassiveClassifiedEvent{
		Kind: PassiveClassifiedEventDiscontinuity, DiscontinuityReason: PassiveDiscontinuityDecodeFault, ObservedAt: *clock,
	})
}

func busObservabilityReplayTransactions(base time.Time) []PassiveClassifiedEvent {
	return []PassiveClassifiedEvent{
		observabilityPassiveTransactionEvent(base.Add(2*time.Second), 0x10, 0x26, 0x12, 0x34),
		observabilityPassiveTransactionEvent(base.Add(3*time.Second), 0x10, 0x26, 0x12, 0x34),
		observabilityCoherentB524TransactionEvent(base.Add(4*time.Second), 0x10, 0x15),
	}
}

func busObservabilityReplayConfig() Config {
	cfg := DefaultConfig()
	cfg.BroadcastListen = true
	cfg.TransportConfig = TransportConfig{Protocol: TransportENH, Network: "tcp", Address: "127.0.0.1:19001"}
	cfg.ObserveFirstWarmupConnectedWindow = time.Second
	cfg.ObserveFirstWarmupCompletedTransactions = 2
	return cfg
}
