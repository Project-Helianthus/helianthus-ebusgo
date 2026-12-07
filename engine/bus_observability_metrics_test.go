package engine

import (
	"expvar"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
)

func TestBusObservabilityStoreRecentRingEvictsOldestButCountersAdvance(t *testing.T) {
	cfg := DefaultConfig()
	cfg.ObserveFirstRecentMessageCapacity = 2
	store := NewBusObservabilityStore(cfg)
	base := time.Now().UTC()

	request := protocol.Frame{
		Source:    0x10,
		Target:    0x08,
		Primary:   0xB5,
		Secondary: 0x24,
		Data:      []byte{0x01},
	}
	response := protocol.Frame{
		Source:    0x08,
		Target:    0x10,
		Primary:   0xB5,
		Secondary: 0x24,
		Data:      []byte{0x02},
	}

	for index, observedAt := range []time.Time{
		base.Add(10 * time.Second),
		base.Add(20 * time.Second),
		base.Add(30 * time.Second),
	} {
		now := observedAt
		store.now = func() time.Time { return now }
		if err := store.OnBusEvent(protocol.BusEvent{
			Kind:        protocol.BusEventAttemptComplete,
			Request:     request,
			HasRequest:  true,
			Response:    response,
			HasResponse: true,
		}); err != nil {
			t.Fatalf("OnBusEvent[%d] error = %v", index, err)
		}
	}

	messages := store.RecentMessages(10)
	if len(messages) != 2 {
		t.Fatalf("RecentMessages length = %d; want 2", len(messages))
	}
	if !messages[0].ObservedAt.Equal(base.Add(20 * time.Second)) {
		t.Fatalf("RecentMessages[0].ObservedAt = %s; want 20s entry", messages[0].ObservedAt)
	}
	if !messages[1].ObservedAt.Equal(base.Add(30 * time.Second)) {
		t.Fatalf("RecentMessages[1].ObservedAt = %s; want 30s entry", messages[1].ObservedAt)
	}

	metrics := store.RenderPrometheus()
	if !strings.Contains(metrics, `ebus_frames_observed_total{dst="0x08",family="B524",frame_type="initiator_target",scope="active",src="0x10"} 3`) {
		t.Fatalf("RenderPrometheus missing cumulative frame counter:\n%s", metrics)
	}
	if !strings.Contains(metrics, "ebus_observability_recent_messages 2") {
		t.Fatalf("RenderPrometheus missing recent-message occupancy:\n%s", metrics)
	}
}

func TestBusObservabilityStorePeriodicityBudgetEvictsLRU(t *testing.T) {
	cfg := DefaultConfig()
	cfg.BroadcastListen = true
	cfg.TransportConfig.Protocol = TransportENH
	cfg.TransportConfig.Network = "tcp"
	cfg.TransportConfig.Address = "127.0.0.1:19001"
	cfg.ObserveFirstPeriodicityCapacity = 1
	store := NewBusObservabilityStore(cfg)
	base := time.Now().UTC()
	store.now = func() time.Time { return base.Add(30 * time.Second) }

	store.mu.Lock()
	store.passive.state = "available"
	store.passive.startupWindowClosed = true
	store.mu.Unlock()

	store.OnPassiveClassifiedEvent(observabilityPassiveTransactionEvent(base.Add(10*time.Second), 0x10, 0x08, 0xB5, 0x24))
	store.OnPassiveClassifiedEvent(observabilityPassiveTransactionEvent(base.Add(20*time.Second), 0x10, 0x08, 0xB5, 0x24))
	store.OnPassiveClassifiedEvent(observabilityPassiveTransactionEvent(base.Add(30*time.Second), 0x15, 0x26, 0xB5, 0x16))

	items := store.PeriodicitySnapshot()
	if len(items) != 1 {
		t.Fatalf("PeriodicitySnapshot length = %d; want 1", len(items))
	}
	if items[0].SourceBucket != "0x15" || items[0].TargetBucket != "0x26" {
		t.Fatalf("PeriodicitySnapshot[0] = %+v; want surviving tuple 0x15->0x26", items[0])
	}

	metrics := store.RenderPrometheus()
	if !strings.Contains(metrics, "ebus_periodicity_tuple_budget_overflow_total 1") {
		t.Fatalf("RenderPrometheus missing periodicity overflow counter:\n%s", metrics)
	}
}

func TestBusObservabilityStoreSuppressesBusyMetricsOnEbusdTCP(t *testing.T) {
	cfg := DefaultConfig()
	cfg.TransportConfig.Protocol = TransportEbusdTCP
	store := NewBusObservabilityStore(cfg)

	metrics := store.RenderPrometheus()
	if strings.Contains(metrics, "ebus_bus_busy_seconds_total") {
		t.Fatalf("RenderPrometheus unexpectedly exposed busy metrics for ebusd-tcp:\n%s", metrics)
	}
	if !strings.Contains(metrics, `ebus_observability_transport_info{scope="passive",timing_quality="unavailable",transport_class="ebusd-tcp"} 1`) {
		t.Fatalf("RenderPrometheus missing passive transport metadata:\n%s", metrics)
	}
	if !strings.Contains(metrics, `ebus_passive_warmup_state{state="unavailable"} 1`) {
		t.Fatalf("RenderPrometheus missing unavailable passive warmup state:\n%s", metrics)
	}
}

func TestBusObservabilityStoreMarksPassiveDisabledAsCapabilityWithdrawn(t *testing.T) {
	cfg := DefaultConfig()
	base := time.Now().UTC()
	store := NewBusObservabilityStore(cfg)
	store.now = func() time.Time {
		return base.Add(cfg.ObserveFirstWarmupOuterWindow + time.Second)
	}

	metrics := store.RenderPrometheus()
	if !strings.Contains(metrics, `ebus_passive_capability_unavailable_reason{reason="capability_withdrawn"} 1`) {
		t.Fatalf("RenderPrometheus missing capability_withdrawn reason for disabled passive mode:\n%s", metrics)
	}
	if !strings.Contains(metrics, `ebus_passive_capability_probe_outcomes_total{outcome="timed_out"} 0`) {
		t.Fatalf("RenderPrometheus unexpectedly counted timeout probes for disabled passive mode:\n%s", metrics)
	}
	if strings.Contains(metrics, `ebus_passive_capability_unavailable_reason{reason="startup_timeout"} 1`) {
		t.Fatalf("RenderPrometheus reported startup_timeout for disabled passive mode:\n%s", metrics)
	}
}

func TestBusObservabilityStoreExportsNormalizedFeatureFlags(t *testing.T) {
	cfg := DefaultConfig()
	cfg.ObserveFirstEnabled = true
	cfg.PassiveStateDirectApply = false
	cfg.PassiveConfigDirectApply = true
	cfg.ExternalWritePolicy = ObserveFirstExternalWritePolicyInvalidateOnly

	store := NewBusObservabilityStore(cfg)
	snapshot := store.Snapshot()
	state := snapshot.Summary.Status.FeatureFlags

	if !state.ObserveFirstEnabled {
		t.Fatal("FeatureFlags.ObserveFirstEnabled = false; want true")
	}
	if state.PassiveStateDirectApply {
		t.Fatal("FeatureFlags.PassiveStateDirectApply = true; want false")
	}
	if state.PassiveConfigDirectApply {
		t.Fatal("FeatureFlags.PassiveConfigDirectApply = true; want false")
	}
	if state.ExternalWritePolicy != ObserveFirstExternalWritePolicyInvalidateOnly {
		t.Fatalf("FeatureFlags.ExternalWritePolicy = %q; want invalidate_only", state.ExternalWritePolicy)
	}
	if len(state.Normalizations) != 1 {
		t.Fatalf("FeatureFlags.Normalizations = %v; want 1 entry", state.Normalizations)
	}

	metrics := store.RenderPrometheus()
	if !strings.Contains(metrics, `feature_flag_enabled{flag="observe_first_enabled"} 1`) {
		t.Fatalf("RenderPrometheus missing observe_first_enabled gauge:\n%s", metrics)
	}
	if !strings.Contains(metrics, `feature_flag_enabled{flag="passive_state_direct_apply"} 0`) {
		t.Fatalf("RenderPrometheus missing passive_state_direct_apply gauge:\n%s", metrics)
	}
	if !strings.Contains(metrics, `external_write_policy_state{policy="invalidate_only"} 1`) {
		t.Fatalf("RenderPrometheus missing normalized invalidate_only policy:\n%s", metrics)
	}
	if !strings.Contains(metrics, `feature_flag_normalizations_total{reason="config_requires_state"} 1`) {
		t.Fatalf("RenderPrometheus missing config_requires_state normalization:\n%s", metrics)
	}
}

func TestBusObservabilityStoreKeepsUnsupportedPassiveTransportOutOfStartupTimeout(t *testing.T) {
	cfg := DefaultConfig()
	cfg.BroadcastListen = true
	cfg.TransportConfig.Protocol = TransportEbusdTCP

	base := time.Now().UTC()
	store := NewBusObservabilityStore(cfg)
	store.now = func() time.Time {
		return base.Add(cfg.ObserveFirstWarmupOuterWindow + time.Second)
	}

	metrics := store.RenderPrometheus()
	if !strings.Contains(metrics, `ebus_passive_capability_unavailable_reason{reason="unsupported_or_misconfigured"} 1`) {
		t.Fatalf("RenderPrometheus missing unsupported_or_misconfigured reason for ebusd-tcp passive mode:\n%s", metrics)
	}
	if !strings.Contains(metrics, `ebus_passive_capability_probe_outcomes_total{outcome="timed_out"} 0`) {
		t.Fatalf("RenderPrometheus unexpectedly counted timeout probes for ebusd-tcp passive mode:\n%s", metrics)
	}
	if strings.Contains(metrics, `ebus_passive_capability_unavailable_reason{reason="startup_timeout"} 1`) {
		t.Fatalf("RenderPrometheus reported startup_timeout for ebusd-tcp passive mode:\n%s", metrics)
	}
}

func TestBusObservabilityStoreKeepsDirectRemotePassiveOutOfStartupTimeout(t *testing.T) {
	cfg := DefaultConfig()
	cfg.BroadcastListen = true
	cfg.TransportConfig.Protocol = TransportENH
	cfg.TransportConfig.Network = "tcp"
	cfg.TransportConfig.Address = "192.0.2.2:9999"

	base := time.Now().UTC()
	store := NewBusObservabilityStore(cfg)
	store.now = func() time.Time {
		return base.Add(cfg.ObserveFirstWarmupOuterWindow + time.Second)
	}

	metrics := store.RenderPrometheus()
	if !strings.Contains(metrics, `ebus_passive_capability_unavailable_reason{reason="unsupported_or_misconfigured"} 1`) {
		t.Fatalf("RenderPrometheus missing unsupported_or_misconfigured reason for direct remote passive mode:\n%s", metrics)
	}
	if !strings.Contains(metrics, `ebus_passive_capability_probe_outcomes_total{outcome="timed_out"} 0`) {
		t.Fatalf("RenderPrometheus unexpectedly counted timeout probes for direct remote passive mode:\n%s", metrics)
	}
	if strings.Contains(metrics, `ebus_passive_capability_unavailable_reason{reason="startup_timeout"} 1`) {
		t.Fatalf("RenderPrometheus reported startup_timeout for direct remote passive mode:\n%s", metrics)
	}
}

func TestBusObservabilityStoreKeepsDirectRemoteHostnamePassiveOutOfStartupTimeout(t *testing.T) {
	cfg := DefaultConfig()
	cfg.BroadcastListen = true
	cfg.TransportConfig.Protocol = TransportENS
	cfg.TransportConfig.Network = "tcp"
	cfg.TransportConfig.Address = "adapter.example:9999"

	base := time.Now().UTC()
	store := NewBusObservabilityStore(cfg)
	store.now = func() time.Time {
		return base.Add(cfg.ObserveFirstWarmupOuterWindow + time.Second)
	}

	metrics := store.RenderPrometheus()
	if !strings.Contains(metrics, `ebus_passive_capability_unavailable_reason{reason="unsupported_or_misconfigured"} 1`) {
		t.Fatalf("RenderPrometheus missing unsupported_or_misconfigured reason for hostname direct remote passive mode:\n%s", metrics)
	}
	if !strings.Contains(metrics, `ebus_passive_capability_probe_outcomes_total{outcome="timed_out"} 0`) {
		t.Fatalf("RenderPrometheus unexpectedly counted timeout probes for hostname direct remote passive mode:\n%s", metrics)
	}
	if strings.Contains(metrics, `ebus_passive_capability_unavailable_reason{reason="startup_timeout"} 1`) {
		t.Fatalf("RenderPrometheus reported startup_timeout for hostname direct remote passive mode:\n%s", metrics)
	}
}

func TestBusObservabilityStoreDoesNotDowngradeRemoteProxyLikeEndpoint(t *testing.T) {
	cfg := DefaultConfig()
	cfg.BroadcastListen = true
	cfg.TransportConfig.Protocol = TransportENS
	cfg.TransportConfig.Network = "tcp"
	cfg.TransportConfig.Address = "192.0.2.4:19001"

	base := time.Now().UTC()
	store := NewBusObservabilityStore(cfg)
	store.now = func() time.Time {
		return base.Add(cfg.ObserveFirstWarmupOuterWindow + time.Second)
	}

	metrics := store.RenderPrometheus()
	if strings.Contains(metrics, `ebus_passive_capability_unavailable_reason{reason="unsupported_or_misconfigured"} 1`) {
		t.Fatalf("RenderPrometheus incorrectly marked remote proxy-like endpoint unsupported:\n%s", metrics)
	}
	if !strings.Contains(metrics, `ebus_passive_capability_unavailable_reason{reason="startup_timeout"} 1`) {
		t.Fatalf("RenderPrometheus missing startup_timeout for remote proxy-like endpoint without passive ingress:\n%s", metrics)
	}
}

func TestBusObservabilityStoreDoesNotDowngradeRemoteProxyLikeHostnameEndpoint(t *testing.T) {
	cfg := DefaultConfig()
	cfg.BroadcastListen = true
	cfg.TransportConfig.Protocol = TransportENS
	cfg.TransportConfig.Network = "tcp"
	cfg.TransportConfig.Address = "proxy.example:19001"

	base := time.Now().UTC()
	store := NewBusObservabilityStore(cfg)
	store.now = func() time.Time {
		return base.Add(cfg.ObserveFirstWarmupOuterWindow + time.Second)
	}

	metrics := store.RenderPrometheus()
	if strings.Contains(metrics, `ebus_passive_capability_unavailable_reason{reason="unsupported_or_misconfigured"} 1`) {
		t.Fatalf("RenderPrometheus incorrectly marked hostname remote proxy-like endpoint unsupported:\n%s", metrics)
	}
	if !strings.Contains(metrics, `ebus_passive_capability_unavailable_reason{reason="startup_timeout"} 1`) {
		t.Fatalf("RenderPrometheus missing startup_timeout for hostname remote proxy-like endpoint without passive ingress:\n%s", metrics)
	}
}

func TestBusObservabilityStoreExportsBusyMetricsWhenPassiveAvailable(t *testing.T) {
	cfg := DefaultConfig()
	cfg.BroadcastListen = true
	cfg.TransportConfig.Protocol = TransportENH
	cfg.TransportConfig.Network = "tcp"
	cfg.TransportConfig.Address = "127.0.0.1:19001"
	store := NewBusObservabilityStore(cfg)
	base := time.Now().UTC()
	store.now = func() time.Time { return base }

	store.mu.Lock()
	store.passive.state = "available"
	store.passive.startupWindowClosed = true
	store.mu.Unlock()

	store.OnPassiveClassifiedEvent(observabilityPassiveTransactionEvent(base, 0x10, 0x08, 0xB5, 0x24))

	metrics := store.RenderPrometheus()
	if !strings.Contains(metrics, "ebus_bus_busy_seconds_total 0.05") {
		t.Fatalf("RenderPrometheus missing busy total for available passive state:\n%s", metrics)
	}
	if !strings.Contains(metrics, `ebus_bus_busy_ratio{window="1m"} 0.0008333333333333334`) {
		t.Fatalf("RenderPrometheus missing 1m busy ratio:\n%s", metrics)
	}
	if !strings.Contains(metrics, "ebus_passive_completed_transactions_total 1") {
		t.Fatalf("RenderPrometheus missing cumulative passive completed transaction counter:\n%s", metrics)
	}
}

func TestScanCollisionClassifiedThroughReconstructor(t *testing.T) {
	store := specimenPassiveStoreWithCollaborator(nil)
	base := time.Now().UTC()
	store.now = func() time.Time { return base.Add(10 * time.Second) }

	// Simulate a scan collision: a 0704 probe whose raw bytes fail parseFrame.
	// OnPassiveClassifiedEvent receives already-classified events, so we inject
	// an abandoned event with ScanCollision reason directly.
	store.OnPassiveClassifiedEvent(PassiveClassifiedEvent{
		Kind:      PassiveClassifiedEventAbandonedTransaction,
		FrameType: protocol.FrameTypeInitiatorTarget,
		Request: protocol.Frame{
			Source:    0x71,
			Target:    0x42,
			Primary:   0x07,
			Secondary: 0x04,
			Data:      []byte{0xDE, 0xAD}, // garbled payload
		},
		HasRequest:    true,
		AbandonReason: PassiveAbandonReasonScanCollision,
		ObservedAt:    base.Add(10 * time.Second),
	})

	metrics := store.RenderPrometheus()
	// scan_collision is a non-error — should NOT appear in ebus_errors_total.
	if strings.Contains(metrics, `class="corrupted_request"`) {
		t.Fatalf("scan_collision misclassified as corrupted_request:\n%s", metrics)
	}
	if strings.Contains(metrics, `class="scan_collision"`) {
		t.Fatalf("scan_collision should not appear as error class:\n%s", metrics)
	}
}

func TestScanRelatedAbandonUsesAggregateTargetBucket(t *testing.T) {
	store := specimenPassiveStoreWithCollaborator(nil)
	base := time.Now().UTC()
	store.now = func() time.Time { return base.Add(10 * time.Second) }

	// Inject scan_timeout abandoned events to different targets.
	for _, target := range []byte{0x05, 0x06, 0x42} {
		store.OnPassiveClassifiedEvent(PassiveClassifiedEvent{
			Kind:      PassiveClassifiedEventAbandonedTransaction,
			FrameType: protocol.FrameTypeInitiatorTarget,
			Request: protocol.Frame{
				Source:    0x71,
				Target:    target,
				Primary:   0x07,
				Secondary: 0x04,
			},
			HasRequest:    true,
			AbandonReason: PassiveAbandonReasonScanTimeout,
			ObservedAt:    base.Add(10 * time.Second),
		})
	}

	metrics := store.RenderPrometheus()
	// All three should aggregate under dst="scan", not per-address.
	if !strings.Contains(metrics, `dst="scan"`) {
		t.Fatalf("scan-related abandoned frames not aggregated under dst=\"scan\":\n%s", metrics)
	}
	// Individual addresses should NOT appear for scan events.
	if strings.Contains(metrics, `dst="0x05"`) || strings.Contains(metrics, `dst="0x42"`) {
		t.Fatalf("scan-related abandoned frames leaked per-address labels:\n%s", metrics)
	}
}

func TestSelfEchoClassifiedAsNonError(t *testing.T) {
	store := specimenPassiveStoreWithCollaborator(nil)
	base := time.Now().UTC()
	store.now = func() time.Time { return base.Add(10 * time.Second) }

	store.OnPassiveClassifiedEvent(PassiveClassifiedEvent{
		Kind:          PassiveClassifiedEventAbandonedTransaction,
		AbandonReason: PassiveAbandonReasonSelfEcho,
		ObservedAt:    base.Add(10 * time.Second),
	})

	metrics := store.RenderPrometheus()
	if strings.Contains(metrics, `class="corrupted_request"`) {
		t.Fatalf("self_echo misclassified as corrupted_request:\n%s", metrics)
	}
	if strings.Contains(metrics, `class="self_echo"`) {
		t.Fatalf("self_echo should not appear as error class:\n%s", metrics)
	}
}

func TestPassiveCorruptedRequestIsNonError(t *testing.T) {
	store := specimenPassiveStoreWithCollaborator(nil)
	base := time.Now().UTC()
	store.now = func() time.Time { return base.Add(10 * time.Second) }

	store.OnPassiveClassifiedEvent(PassiveClassifiedEvent{
		Kind:          PassiveClassifiedEventAbandonedTransaction,
		AbandonReason: PassiveAbandonReasonCorruptedRequest,
		ObservedAt:    base.Add(10 * time.Second),
	})

	metrics := store.RenderPrometheus()
	// CRC failure on passive observation is normal bus contention, not a
	// software error.  The error counter must NOT be incremented.
	if strings.Contains(metrics, `class="corrupted_request"`) {
		t.Fatalf("passive corrupted_request should not be counted as error:\n%s", metrics)
	}
}

func TestBusObservabilityPrometheusReplay(t *testing.T) {
	store := replayBusMetrics(t)
	response := httptest.NewRecorder()
	store.MetricsHandler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("metrics status = %d; want %d", response.Code, http.StatusOK)
	}
	if got, want := response.Header().Get("Content-Type"), "text/plain; version=0.0.4; charset=utf-8"; got != want {
		t.Fatalf("metrics content type = %q; want %q", got, want)
	}
	body := response.Body.String()
	if got := store.RenderPrometheus(); got != body {
		t.Fatal("metrics handler and store rendered different text")
	}

	gotLines := strings.Split(body, "\n")
	wantLines := strings.Split(wantBusPrometheusReplay, "\n")
	if len(gotLines) != len(wantLines) {
		t.Fatalf("metrics line count = %d; want %d", len(gotLines), len(wantLines))
	}
	for i, want := range wantLines {
		if gotLines[i] != want {
			t.Fatalf("metrics line %d:\n got %q\nwant %q", i+1, gotLines[i], want)
		}
	}
}

func replayBusMetrics(t *testing.T) *BusObservabilityStore {
	t.Helper()

	cfg := DefaultConfig()
	cfg.BroadcastListen = true
	cfg.TransportConfig.Protocol = TransportENH
	cfg.TransportConfig.Network = "tcp"
	cfg.TransportConfig.Address = "127.0.0.1:19001"
	cfg.ObserveFirstEnabled = true
	cfg.PassiveConfigDirectApply = true
	cfg.ExternalWritePolicy = ObserveFirstExternalWritePolicyInvalidateOnly
	cfg.ObserveFirstPeriodicityCapacity = 1
	cfg.ObserveFirstRecentMessageCapacity = 3
	cfg.ObserveFirstSeriesBudget = 2
	store := NewBusObservabilityStore(cfg)
	base := time.Unix(0, 0)
	store.now = func() time.Time { return base.Add(6 * time.Second) }
	store.passive.state = "available"
	store.passive.startupWindowClosed = true
	store.passive.sessionStartedAt = base.Add(time.Second)
	store.passive.requiredTransactions = 3
	store.passive.completedTransactions = 2
	store.passive.lastCompletionMode = "thresholds_met"
	store.passive.probeAttemptsTotal = 1
	store.passive.probeOutcomes["confirmed"] = 1
	store.passive.transitions["unavailable->warming_up"] = 1
	store.passive.transitions["warming_up->available"] = 2
	store.reconstructor = &PassiveTransactionReconstructor{
		tap: &PassiveBusTap{status: PassiveTapStatus{
			Connected: true, ConnectAttemptCount: 6, ConnectCount: 4, ConnectFailureCount: 2,
		}},
		metrics: passiveReconstructorMetrics{
			fanoutOverflowTotal:         map[string]uint64{"broadcast_listener": 1, "dedup": 2, "observability_store": 3, "debug_summary": 4},
			recoveryTotal:               map[string]uint64{"decode_fault": 5, "unexpected_syn": 6, "transport_reset": 7},
			abandonsByReason:            map[string]uint64{"nack": 8, "no_response": 9},
			prefixResyncSkippedTotal:    10,
			invalidSrcClassSkippedTotal: 11,
		},
	}

	send := func(event protocol.BusEvent) {
		t.Helper()
		if err := store.OnBusEvent(event); err != nil {
			t.Fatal(err)
		}
	}
	for _, request := range []protocol.Frame{
		{Source: 0x10, Target: 0x08, Primary: 0x21, Secondary: 0x32, Data: []byte{1}},
		{Source: 0x31, Target: 0x08, Primary: 0x21, Secondary: 0x32, Data: []byte{1, 2}},
		{Source: 0x10, Target: 0x09, Primary: 0x21, Secondary: 0x32, Data: []byte{1, 2, 3}},
		{Source: 0x10, Target: 0x08, Primary: 0x21, Secondary: 0x33, Data: []byte{1, 2, 3, 4}},
		{Source: 0x10, Target: protocol.AddressBroadcast, Primary: 0x21, Secondary: 0x32},
	} {
		send(protocol.BusEvent{Kind: protocol.BusEventAttemptComplete, HasRequest: true, Request: request})
	}
	send(protocol.BusEvent{Kind: protocol.BusEventTimeout})
	send(protocol.BusEvent{Kind: protocol.BusEventEchoMismatch, ByteKnown: true, Byte: protocol.SymbolSyn})
	send(protocol.BusEvent{Kind: protocol.BusEventEchoMismatch, ByteKnown: true, Byte: protocol.SymbolSyn, EchoWasEscaped: true})
	store.OnPassiveClassifiedEvent(observabilityPassiveTransactionEvent(base.Add(2*time.Second), 0x10, 0x08, 0x21, 0x32))
	store.OnPassiveClassifiedEvent(observabilityPassiveTransactionEvent(base.Add(3*time.Second), 0x10, 0x09, 0x21, 0x33))
	store.OnPassiveClassifiedEvent(PassiveClassifiedEvent{
		Kind: PassiveClassifiedEventAbandonedTransaction, AbandonReason: PassiveAbandonReasonNoResponse,
		Request:    protocol.Frame{Source: 0x10, Target: 0x08, Primary: 0x21, Secondary: 0x32},
		HasRequest: true, ObservedAt: base.Add(4 * time.Second),
	})

	// The deduplication families read process-wide counters. Substitute
	// isolated counters for this serial test and restore the original pointers.
	state, epoch, inbound := observeFirstDedupState, observeFirstDedupEpochResetTotal, observeFirstDedupLocalParticipantInboundTotal
	degraded, flush := observeFirstDedupDegradedTransitionsTotal, observeFirstDedupPendingFlushTotal
	t.Cleanup(func() {
		observeFirstDedupState, observeFirstDedupEpochResetTotal, observeFirstDedupLocalParticipantInboundTotal = state, epoch, inbound
		observeFirstDedupDegradedTransitionsTotal, observeFirstDedupPendingFlushTotal = degraded, flush
	})
	observeFirstDedupState = new(expvar.String)
	observeFirstDedupState.Set("degraded")
	observeFirstDedupEpochResetTotal = new(expvar.Int)
	observeFirstDedupEpochResetTotal.Set(12)
	observeFirstDedupLocalParticipantInboundTotal = new(expvar.Int)
	observeFirstDedupLocalParticipantInboundTotal.Set(13)
	observeFirstDedupDegradedTransitionsTotal = new(expvar.Map).Init()
	observeFirstDedupDegradedTransitionsTotal.Add("explicit_discontinuity", 14)
	observeFirstDedupDegradedTransitionsTotal.Add("observer_panic", 15)
	observeFirstDedupPendingFlushTotal = new(expvar.Map).Init()
	observeFirstDedupPendingFlushTotal.Add("capacity", 16)
	observeFirstDedupPendingFlushTotal.Add("epoch_reset", 17)
	return store
}

// Complete Prometheus exposition for the synthetic bus replay.
const wantBusPrometheusReplay = `# HELP ebus_observability_transport_info Observe-first transport metadata.
# TYPE ebus_observability_transport_info gauge
ebus_observability_transport_info{scope="active",timing_quality="estimated",transport_class="enh"} 1
ebus_observability_transport_info{scope="passive",timing_quality="estimated",transport_class="enh"} 1
# HELP feature_flag_normalizations_total Observe-first feature-flag normalization events.
# TYPE feature_flag_normalizations_total counter
feature_flag_normalizations_total{reason="master_off_clamp"} 0
feature_flag_normalizations_total{reason="config_requires_state"} 0
feature_flag_normalizations_total{reason="config_requires_invalidation"} 0
# HELP feature_flag_enabled Observe-first normalized feature-flag state.
# TYPE feature_flag_enabled gauge
feature_flag_enabled{flag="observe_first_enabled"} 1
feature_flag_enabled{flag="passive_state_direct_apply"} 1
feature_flag_enabled{flag="passive_config_direct_apply"} 1
# HELP external_write_policy_state Observe-first normalized external write policy state.
# TYPE external_write_policy_state gauge
external_write_policy_state{policy="invalidate_only"} 1
external_write_policy_state{policy="record_only"} 0
external_write_policy_state{policy="record_and_invalidate"} 0
# HELP ebus_frames_observed_total Bounded observe-first frame counters.
# TYPE ebus_frames_observed_total counter
ebus_frames_observed_total{dst="0x08",family="2132",frame_type="initiator_target",scope="active",src="0x10"} 1
ebus_frames_observed_total{dst="0x08",family="2133",frame_type="initiator_target",scope="active",src="0x10"} 1
ebus_frames_observed_total{dst="0x09",family="2132",frame_type="initiator_target",scope="active",src="0x10"} 1
ebus_frames_observed_total{dst="0xfe",family="2132",frame_type="broadcast",scope="active",src="0x10"} 1
ebus_frames_observed_total{dst="0x08",family="2132",frame_type="initiator_target",scope="active",src="0x31"} 1
ebus_frames_observed_total{dst="0x08",family="2132",frame_type="abandoned_partial",scope="passive",src="0x10"} 1
ebus_frames_observed_total{dst="0x08",family="2132",frame_type="initiator_target",scope="passive",src="0x10"} 1
ebus_frames_observed_total{dst="0x09",family="2133",frame_type="initiator_target",scope="passive",src="0x10"} 1
# HELP ebus_errors_total Bounded observe-first error counters.
# TYPE ebus_errors_total counter
ebus_errors_total{class="echo_mismatch",phase="request",scope="active"} 2
ebus_errors_total{class="timeout",phase="terminal",scope="active"} 1
ebus_errors_total{class="timeout",phase="terminal",scope="passive"} 1
# HELP ebus_active_echo_mismatch_subclass_total Active-scope echo_mismatch event count broken down by inferred subclass (byte-value-based + EchoWasEscaped discriminator for 0xAA; approximate for non-0xAA bytes): pre_echo_syn_raw (read 0xAA with WasEscaped=false — REAL wire SYN intrusion; mux SYN-suppression leak class) [batch-23 round-4 2026-05-17], pre_echo_syn_escaped_data (read 0xAA with WasEscaped=true — escape-decoded 0xAA payload from a third-party frame; wire-level contention class, Attack 10) [batch-23 round-4 2026-05-17], post_grant_collision_initiator (third-party initiator's SOF on the wire), post_grant_collision_target (third-party mid-frame target/broadcast byte), post_grant_ack (stale 0x00 from previous txn buffer), post_grant_nack (stale 0xFF), post_grant_reserved (mid-escape sequence), bit_flip (fallback; EMI/wire corruption), escape_pair_verify (a gateway escape-pair echo verification failed in the adapter mux; no byte is attributed), byte_unknown (the event carries no observed byte; never labelled post_grant_ack). NOTE: the pre-batch-23 ` + "`" + `pre_echo_syn` + "`" + ` label is RETIRED — operators querying that legacy label after deploy see no data; sum ` + "`" + `pre_echo_syn_raw` + "`" + ` + ` + "`" + `pre_echo_syn_escaped_data` + "`" + ` to recover pre-batch-23 semantics.
# TYPE ebus_active_echo_mismatch_subclass_total counter
ebus_active_echo_mismatch_subclass_total{subclass="pre_echo_syn_escaped_data"} 1
ebus_active_echo_mismatch_subclass_total{subclass="pre_echo_syn_raw"} 1
# HELP ebus_frame_bytes_total Aggregate retained frame byte counts.
# TYPE ebus_frame_bytes_total counter
ebus_frame_bytes_total{family="2132",frame_type="broadcast",part="request",scope="active"} 6
ebus_frame_bytes_total{family="2132",frame_type="initiator_target",part="request",scope="active"} 24
ebus_frame_bytes_total{family="2133",frame_type="initiator_target",part="request",scope="active"} 10
ebus_frame_bytes_total{family="2132",frame_type="abandoned_partial",part="request",scope="passive"} 6
ebus_frame_bytes_total{family="2132",frame_type="initiator_target",part="request",scope="passive"} 7
ebus_frame_bytes_total{family="2132",frame_type="initiator_target",part="response",scope="passive"} 3
ebus_frame_bytes_total{family="2133",frame_type="initiator_target",part="request",scope="passive"} 7
ebus_frame_bytes_total{family="2133",frame_type="initiator_target",part="response",scope="passive"} 3
# HELP ebus_observability_recent_messages Current bounded recent-message occupancy.
# TYPE ebus_observability_recent_messages gauge
ebus_observability_recent_messages 3
# HELP ebus_observability_series_budget_overflow_total Observe-first series-budget overflow events.
# TYPE ebus_observability_series_budget_overflow_total counter
ebus_observability_series_budget_overflow_total 10
# HELP ebus_bus_busy_seconds_total Cumulative passive busy time.
# TYPE ebus_bus_busy_seconds_total counter
ebus_bus_busy_seconds_total 0.1
# HELP ebus_bus_busy_ratio Recent passive busy ratio by window.
# TYPE ebus_bus_busy_ratio gauge
ebus_bus_busy_ratio{window="1m"} 0.0016666666666666668
ebus_bus_busy_ratio{window="5m"} 0.0003333333333333334
ebus_bus_busy_ratio{window="15m"} 0.00011111111111111112
ebus_bus_busy_ratio{window="1h"} 0.00002777777777777778
# HELP ebus_passive_tap_reconnect_attempts_total Passive tap connect attempts.
# TYPE ebus_passive_tap_reconnect_attempts_total counter
ebus_passive_tap_reconnect_attempts_total 6
# HELP ebus_passive_tap_reconnect_successes_total Passive tap connect successes.
# TYPE ebus_passive_tap_reconnect_successes_total counter
ebus_passive_tap_reconnect_successes_total 4
# HELP ebus_passive_tap_reconnect_failures_total Passive tap connect failures.
# TYPE ebus_passive_tap_reconnect_failures_total counter
ebus_passive_tap_reconnect_failures_total 2
# HELP ebus_passive_tap_connected Passive tap connected state.
# TYPE ebus_passive_tap_connected gauge
ebus_passive_tap_connected 1
# HELP ebus_passive_capability_probe_attempts_total Passive capability probe attempts.
# TYPE ebus_passive_capability_probe_attempts_total counter
ebus_passive_capability_probe_attempts_total 1
# HELP ebus_passive_capability_probe_outcomes_total Passive capability probe outcomes.
# TYPE ebus_passive_capability_probe_outcomes_total counter
ebus_passive_capability_probe_outcomes_total{outcome="confirmed"} 1
ebus_passive_capability_probe_outcomes_total{outcome="withdrawn"} 0
ebus_passive_capability_probe_outcomes_total{outcome="timed_out"} 0
# HELP ebus_passive_warmup_state Global passive warmup state.
# TYPE ebus_passive_warmup_state gauge
ebus_passive_warmup_state{state="unavailable"} 0
ebus_passive_warmup_state{state="warming_up"} 0
ebus_passive_warmup_state{state="available"} 1
# HELP ebus_passive_capability_unavailable_reason Current passive unavailability reason.
# TYPE ebus_passive_capability_unavailable_reason gauge
ebus_passive_capability_unavailable_reason{reason="startup_timeout"} 0
ebus_passive_capability_unavailable_reason{reason="reconnect_timeout"} 0
ebus_passive_capability_unavailable_reason{reason="socket_loss"} 0
ebus_passive_capability_unavailable_reason{reason="flap_dampened"} 0
ebus_passive_capability_unavailable_reason{reason="unsupported_or_misconfigured"} 0
ebus_passive_capability_unavailable_reason{reason="capability_withdrawn"} 0
# HELP ebus_passive_warmup_elapsed_seconds Current passive warmup elapsed time.
# TYPE ebus_passive_warmup_elapsed_seconds gauge
ebus_passive_warmup_elapsed_seconds 0
# HELP ebus_passive_warmup_completed_transactions Current passive warmup progress.
# TYPE ebus_passive_warmup_completed_transactions gauge
ebus_passive_warmup_completed_transactions 2
# HELP ebus_passive_completed_transactions_total Cumulative completed passive transactions observed by the passive reconstructor.
# TYPE ebus_passive_completed_transactions_total counter
ebus_passive_completed_transactions_total 2
# HELP ebus_passive_warmup_required_transactions Current passive warmup threshold.
# TYPE ebus_passive_warmup_required_transactions gauge
ebus_passive_warmup_required_transactions 3
# HELP ebus_passive_warmup_completion_mode Passive warmup completion mode.
# TYPE ebus_passive_warmup_completion_mode gauge
ebus_passive_warmup_completion_mode{mode="thresholds_met"} 1
ebus_passive_warmup_completion_mode{mode="fallback_path"} 0
ebus_passive_warmup_completion_mode{mode="warmup_disabled"} 0
# HELP ebus_passive_warmup_blocker_reason Dominant passive warmup blocker.
# TYPE ebus_passive_warmup_blocker_reason gauge
ebus_passive_warmup_blocker_reason{reason="connected_observation_window"} 0
ebus_passive_warmup_blocker_reason{reason="completed_transactions"} 0
ebus_passive_warmup_blocker_reason{reason="healthy_symbol_ingress"} 0
ebus_passive_warmup_blocker_reason{reason="post_reset_settling"} 0
ebus_passive_warmup_blocker_reason{reason="startup_outer_window"} 0
# HELP ebus_passive_capability_transitions_total Passive capability transitions.
# TYPE ebus_passive_capability_transitions_total counter
ebus_passive_capability_transitions_total{from="unavailable",to="warming_up"} 1
ebus_passive_capability_transitions_total{from="warming_up",to="available"} 2
# HELP ebus_periodicity_tuple_budget_overflow_total Periodicity tuple budget evictions.
# TYPE ebus_periodicity_tuple_budget_overflow_total counter
ebus_periodicity_tuple_budget_overflow_total 1
# HELP ebus_dedup_degraded_state Current dedup degraded state.
# TYPE ebus_dedup_degraded_state gauge
ebus_dedup_degraded_state 1
# HELP ebus_dedup_degraded_total Dedup degraded transitions by reason.
# TYPE ebus_dedup_degraded_total counter
ebus_dedup_degraded_total{reason="fingerprint_emission_failure"} 0
ebus_dedup_degraded_total{reason="observer_panic"} 15
ebus_dedup_degraded_total{reason="epoch_reset"} 0
ebus_dedup_degraded_total{reason="critical_overflow"} 0
ebus_dedup_degraded_total{reason="explicit_discontinuity"} 14
ebus_dedup_degraded_total{reason="dedup_output_overflow"} 0
# HELP ebus_dedup_epoch_resets_total Dedup epoch resets.
# TYPE ebus_dedup_epoch_resets_total counter
ebus_dedup_epoch_resets_total 12
# HELP ebus_dedup_pending_flush_total Dedup pending flushes by reason.
# TYPE ebus_dedup_pending_flush_total counter
ebus_dedup_pending_flush_total{reason="capacity"} 16
ebus_dedup_pending_flush_total{reason="grace_expiry"} 0
ebus_dedup_pending_flush_total{reason="epoch_reset"} 17
ebus_dedup_pending_flush_total{reason="critical_overflow"} 0
# HELP ebus_dedup_local_participant_inbound_total Dedup local-participant inbound traffic.
# TYPE ebus_dedup_local_participant_inbound_total counter
ebus_dedup_local_participant_inbound_total 13
# HELP ebus_passive_fanout_overflow_total Passive classified fan-out overflow counts.
# TYPE ebus_passive_fanout_overflow_total counter
ebus_passive_fanout_overflow_total{consumer="broadcast_listener",criticality="critical"} 1
ebus_passive_fanout_overflow_total{consumer="broadcast_listener",criticality="noncritical"} 0
ebus_passive_fanout_overflow_total{consumer="dedup",criticality="critical"} 2
ebus_passive_fanout_overflow_total{consumer="dedup",criticality="noncritical"} 0
ebus_passive_fanout_overflow_total{consumer="observability_store",criticality="critical"} 3
ebus_passive_fanout_overflow_total{consumer="observability_store",criticality="noncritical"} 0
ebus_passive_fanout_overflow_total{consumer="debug_summary",criticality="critical"} 4
ebus_passive_fanout_overflow_total{consumer="debug_summary",criticality="noncritical"} 0
# HELP ebus_passive_reconstructor_recoveries_total Passive reconstructor recovery counts.
# TYPE ebus_passive_reconstructor_recoveries_total counter
ebus_passive_reconstructor_recoveries_total{reason="unexpected_syn"} 6
ebus_passive_reconstructor_recoveries_total{reason="transport_reset"} 7
ebus_passive_reconstructor_recoveries_total{reason="decode_fault"} 5
# HELP ebus_passive_reconstructor_abandons_total Passive reconstructor abandon counts per reason.
# TYPE ebus_passive_reconstructor_abandons_total counter
ebus_passive_reconstructor_abandons_total{reason="nack"} 8
ebus_passive_reconstructor_abandons_total{reason="no_response"} 9
# HELP ebus_passive_reconstructor_prefix_resync_skipped_total Passive reconstructor bytes dropped because no SymbolSyn was observed since the previous frame boundary (P6 inter-frame SYN gate).
# TYPE ebus_passive_reconstructor_prefix_resync_skipped_total counter
ebus_passive_reconstructor_prefix_resync_skipped_total 10
# HELP ebus_passive_reconstructor_invalid_src_class_skipped_total Passive reconstructor bytes rejected as non-initiator-class in source position (P6 SRC AddressClass validation; direct measure of upstream byte loss).
# TYPE ebus_passive_reconstructor_invalid_src_class_skipped_total counter
ebus_passive_reconstructor_invalid_src_class_skipped_total 11
# HELP passive_hits_total Observe-first scheduler reads served from passive shadow.
# TYPE passive_hits_total counter
# HELP direct_apply_total Observe-first passive direct-apply writes accepted by shadow runtime descriptor bucket.
# TYPE direct_apply_total counter
# HELP ebus_passive_direct_apply_candidates_evaluated_total Observe-first passive direct-apply candidates evaluated, including rejected shadow writes.
# TYPE ebus_passive_direct_apply_candidates_evaluated_total counter
ebus_passive_direct_apply_candidates_evaluated_total 0
# HELP active_reads_avoided_total Observe-first active reads avoided by passive shadow hits or direct-apply.
# TYPE active_reads_avoided_total counter
# HELP active_read_saved_seconds Bucket-level estimate from recent active logical request-complete durations; not a per-key guarantee.
# TYPE active_read_saved_seconds gauge
# HELP ambiguous_total Observe-first watch-efficiency events that could not be bucketed.
# TYPE ambiguous_total counter
# HELP missed_due_to_transport_limitations_total Observe-first-eligible reads that fell back to active due to passive capability limitations.
# TYPE missed_due_to_transport_limitations_total counter
`
