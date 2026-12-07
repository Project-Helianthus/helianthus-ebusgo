package engine

import (
	"encoding/json"
	"reflect"
	"testing"
	"time"
)

func activeArbitrationHoldTestStore() *BusObservabilityStore {
	store := NewBusObservabilityStore(DefaultConfig())
	now := time.Unix(1_700_000_000, 0)
	store.now = func() time.Time { return now }
	return store
}

func TestBusObservabilityActiveArbitrationHoldEmptyReasonLeavesSummaryUnchanged(t *testing.T) {
	store := activeArbitrationHoldTestStore()
	want, err := json.Marshal(store.Snapshot().Summary)
	if err != nil {
		t.Fatal(err)
	}
	store.SetActiveArbitrationHoldProvider(func() string { return "" })
	got, err := json.Marshal(store.Snapshot().Summary)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(want) {
		t.Fatalf("summary changed by an empty hold reason:\n got %s\nwant %s", got, want)
	}

}

func TestBusObservabilityActiveArbitrationHoldReasonDegradesSummary(t *testing.T) {
	store := activeArbitrationHoldTestStore()
	before := store.Snapshot().Summary.Status.Degraded.Reasons
	store.SetActiveArbitrationHoldProvider(func() string { return "adapter_out_of_step" })
	degraded := store.Snapshot().Summary.Status.Degraded
	want := append(append([]string(nil), before...), "adapter_out_of_step")
	if !degraded.Active || !reflect.DeepEqual(degraded.Reasons, want) {
		t.Fatalf("degraded = %+v, want active with reasons %v", degraded, want)
	}
}
