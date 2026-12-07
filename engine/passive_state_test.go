package engine

import (
	"context"
	"maps"
	"net/http/httptest"
	"testing"
	"time"
)

type passiveStateChange struct {
	at    time.Time
	state string
}

func newPassiveStateTestStore(now *time.Time) *BusObservabilityStore {
	cfg := DefaultConfig()
	cfg.BroadcastListen = true
	cfg.TransportConfig = TransportConfig{Protocol: TransportENH, Network: "tcp", Address: "127.0.0.1:19001"}
	store := NewBusObservabilityStore(cfg)
	store.now = func() time.Time { return *now }
	store.passive.processStartedAt = *now
	return store
}

func passiveStateChanges(store *BusObservabilityStore) <-chan passiveStateChange {
	changes := make(chan passiveStateChange, 16)
	store.SetPassiveStateCallback(func(at time.Time, state string) {
		changes <- passiveStateChange{at: at, state: state}
	})
	return changes
}

func requirePassiveStateChange(t *testing.T, changes <-chan passiveStateChange, at time.Time, state string) {
	t.Helper()
	select {
	case got := <-changes:
		if !got.at.Equal(at) || got.state != state {
			t.Fatalf("callback = (%s, %q), want (%s, %q)", got.at, got.state, at, state)
		}
	case <-time.After(time.Second):
		t.Fatalf("timed out waiting for callback (%s, %q)", at, state)
	}
}

func requirePassiveStateStatus(t *testing.T, store *BusObservabilityStore, state, reason string) {
	t.Helper()
	capability := store.Snapshot().Summary.Status.Capability
	if capability.PassiveState != state || capability.PassiveReason != reason {
		t.Fatalf("state and reason = (%q, %q), want (%q, %q)", capability.PassiveState, capability.PassiveReason, state, reason)
	}
}

func requirePassiveStateCounters(t *testing.T, store *BusObservabilityStore, want map[string]uint64) {
	t.Helper()
	store.mu.RLock()
	defer store.mu.RUnlock()
	if !maps.Equal(store.passive.transitions, want) {
		t.Fatalf("transition counters = %v, want %v", store.passive.transitions, want)
	}
}

func passiveStateDiscontinuity(store *BusObservabilityStore, at time.Time, reason PassiveDiscontinuityReason) {
	store.OnPassiveClassifiedEvent(PassiveClassifiedEvent{
		Kind:                PassiveClassifiedEventDiscontinuity,
		ObservedAt:          at,
		DiscontinuityReason: reason,
	})
}

func TestPassiveStateRefreshesExpiredWarmup(t *testing.T) {
	for _, tc := range []struct {
		name, state, reason, mode string
		healthy, reconnect        bool
	}{
		{name: "startup timeout", state: "unavailable", reason: "startup_timeout"},
		{name: "startup fallback", state: "available", mode: "fallback_path", healthy: true},
		{name: "reconnect timeout", state: "unavailable", reason: "reconnect_timeout", reconnect: true},
		{name: "reconnect fallback", state: "available", mode: "fallback_path", healthy: true, reconnect: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := time.Unix(1, 0).UTC()
			now := base
			store := newPassiveStateTestStore(&now)
			store.passive.startupWindowClosed = tc.reconnect
			changes := passiveStateChanges(store)

			now = base.Add(time.Second)
			passiveStateDiscontinuity(store, now, PassiveDiscontinuityConnected)
			requirePassiveStateChange(t, changes, now, "warming_up")
			if tc.healthy {
				store.OnPassiveClassifiedEvent(observabilityPassiveTransactionEvent(now, 0x10, 0x08, 0x01, 0x02))
			}
			requirePassiveStateStatus(t, store, "warming_up", "")
			requirePassiveStateCounters(t, store, map[string]uint64{"unavailable->warming_up": 1})

			now = store.passive.sessionDeadline.Add(time.Second)
			if state := store.PassiveState(); state != tc.state {
				t.Fatalf("first read after deadline = %q, want %q", state, tc.state)
			}
			requirePassiveStateChange(t, changes, now, tc.state)
			requirePassiveStateStatus(t, store, tc.state, tc.reason)
			if mode := store.Snapshot().Summary.Status.Warmup.CompletionMode; mode != tc.mode {
				t.Fatalf("completion mode = %q, want %q", mode, tc.mode)
			}
			requirePassiveStateCounters(t, store, map[string]uint64{
				"unavailable->warming_up": 1,
				"warming_up->" + tc.state: 1,
			})
		})
	}
}

func TestPassiveStateWarmupAndReconnectSequence(t *testing.T) {
	base := time.Unix(1, 0).UTC()
	now := base
	store := newPassiveStateTestStore(&now)
	store.cfg.ObserveFirstWarmupConnectedWindow = time.Second
	store.cfg.ObserveFirstWarmupCompletedTransactions = 2
	store.reconstructor = newPassiveTransactionReconstructorCore(store.cfg)
	store.reconstructor.tap = &PassiveBusTap{status: PassiveTapStatus{
		Connected: true, EndpointState: PassiveEndpointStateConnected, ConnectCount: 1,
	}}
	changes := passiveStateChanges(store)

	now = base.Add(store.cfg.ObserveFirstWarmupOuterWindow)
	requirePassiveStateStatus(t, store, "unavailable", "startup_timeout")
	store.OnPassiveClassifiedEvent(observabilityPassiveTransactionEvent(now, 0x10, 0x08, 0x01, 0x02))
	requirePassiveStateStatus(t, store, "warming_up", "")
	requirePassiveStateChange(t, changes, now, "warming_up")

	now = now.Add(time.Second)
	store.OnPassiveClassifiedEvent(observabilityPassiveTransactionEvent(now, 0x10, 0x08, 0x01, 0x02))
	requirePassiveStateStatus(t, store, "available", "")
	requirePassiveStateChange(t, changes, now, "available")

	now = now.Add(time.Second)
	disconnectedAt := now.Add(-time.Millisecond)
	passiveStateDiscontinuity(store, disconnectedAt, PassiveDiscontinuityDisconnected)
	requirePassiveStateStatus(t, store, "unavailable", "socket_loss")
	requirePassiveStateChange(t, changes, disconnectedAt, "unavailable")

	now = now.Add(time.Second)
	passiveStateDiscontinuity(store, now, PassiveDiscontinuityConnected)
	requirePassiveStateStatus(t, store, "warming_up", "")
	requirePassiveStateChange(t, changes, now, "warming_up")
	requirePassiveStateCounters(t, store, map[string]uint64{
		"unavailable->warming_up": 2,
		"warming_up->available":   1,
		"available->unavailable":  1,
	})
}

func TestPassiveStateCallbackFromObservabilityReads(t *testing.T) {
	for _, reader := range []struct {
		name string
		read func(*BusObservabilityStore)
	}{
		{name: "snapshot", read: func(store *BusObservabilityStore) { store.Snapshot() }},
		{name: "prometheus", read: func(store *BusObservabilityStore) { store.RenderPrometheus() }},
		{name: "metrics handler", read: func(store *BusObservabilityStore) {
			store.MetricsHandler().ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/metrics", nil))
		}},
	} {
		t.Run(reader.name, func(t *testing.T) {
			base := time.Unix(1, 0).UTC()
			now := base
			store := newPassiveStateTestStore(&now)
			store.reconstructor = newPassiveTransactionReconstructorCore(store.cfg)
			store.reconstructor.tap = &PassiveBusTap{}
			changes := passiveStateChanges(store)
			passiveStateDiscontinuity(store, base, PassiveDiscontinuityConnected)
			store.OnPassiveClassifiedEvent(observabilityPassiveTransactionEvent(base, 0x10, 0x08, 0x01, 0x02))
			requirePassiveStateChange(t, changes, base, "warming_up")

			// One refresh takes the fallback path and then applies the tap's
			// unsupported status. Both transitions must reach the callback.
			store.reconstructor.tap.status.EndpointState = PassiveEndpointStateUnsupportedOrMisconfigured
			now = base.Add(store.cfg.ObserveFirstWarmupOuterWindow)
			reader.read(store)
			requirePassiveStateChange(t, changes, now, "available")
			requirePassiveStateChange(t, changes, now, "unavailable")
			requirePassiveStateStatus(t, store, "unavailable", "unsupported_or_misconfigured")
			requirePassiveStateCounters(t, store, map[string]uint64{
				"unavailable->warming_up": 1,
				"warming_up->available":   1,
				"available->unavailable":  1,
			})
		})
	}
}

func TestPassiveStateCallbackFromSubscriptionLifecycle(t *testing.T) {
	base := time.Unix(1, 0).UTC()
	store := newPassiveStateTestStore(&base)
	reconstructor := newPassiveTransactionReconstructorCore(store.cfg)
	reconstructor.tap = &PassiveBusTap{status: PassiveTapStatus{
		Connected: true, EndpointState: PassiveEndpointStateConnected, ConnectCount: 1, LastConnectAt: base,
	}}
	changes := passiveStateChanges(store)
	if err := store.AttachReconstructor(context.Background(), reconstructor); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	requirePassiveStateChange(t, changes, base, "warming_up")
	requirePassiveStateStatus(t, store, "warming_up", "")
	reconstructor.closeAllSubscribers()
	requirePassiveStateChange(t, changes, base, "unavailable")
	requirePassiveStateStatus(t, store, "unavailable", "socket_loss")
	requirePassiveStateCounters(t, store, map[string]uint64{
		"unavailable->warming_up": 1,
		"warming_up->unavailable": 1,
	})
}

func TestPassiveStateCallbackCanReadStoreAndPreservesOrder(t *testing.T) {
	base := time.Unix(1, 0).UTC()
	now := base
	store := newPassiveStateTestStore(&now)
	changes := make(chan passiveStateChange, 4)
	store.SetPassiveStateCallback(func(at time.Time, state string) {
		if state == "warming_up" {
			// The callback's own read can trigger another transition.
			now = base.Add(store.cfg.ObserveFirstWarmupOuterWindow)
			store.Snapshot()
			store.PassiveState()
			store.RecentMessages(1)
		}
		changes <- passiveStateChange{at: at, state: state}
	})
	passiveStateDiscontinuity(store, base, PassiveDiscontinuityConnected)
	requirePassiveStateChange(t, changes, base, "warming_up")
	requirePassiveStateChange(t, changes, now, "unavailable")
	requirePassiveStateCounters(t, store, map[string]uint64{
		"unavailable->warming_up": 1,
		"warming_up->unavailable": 1,
	})
}
