package adaptermux

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/adaptermux/v8classifier"
	"github.com/Project-Helianthus/helianthus-ebusgo/transport"
)

type carryTestClassifier struct {
	snapshot ActiveTxnSnapshot
	v8       *v8classifier.Classifier
}

func (c carryTestClassifier) ActiveTxnSnapshot() ActiveTxnSnapshot { return c.snapshot }

func (c carryTestClassifier) V8Classifier() *v8classifier.Classifier { return c.v8 }

func TestCarryV8ShadowTotalMonotone(t *testing.T) {
	var carry Carry
	first := newCarryShadowClassifier(1)
	if got := carry.V8ShadowTotal(first); got != 1 {
		t.Fatalf("first live total = %d, want 1", got)
	}
	if got := carry.V8ShadowTotal(nil); got != 1 {
		t.Fatalf("total without an admitted classifier before retirement = %d, want 1", got)
	}
	carry.Retire(carryTestClassifier{v8: first})
	if got := carry.V8ShadowTotal(nil); got != 1 {
		t.Fatalf("replacement gap total = %d, want 1", got)
	}
	second := newCarryShadowClassifier(2)
	carry.Retire(carryTestClassifier{v8: second})
	if got := carry.V8ShadowTotal(nil); got != 3 {
		t.Fatalf("final total = %d, want 3 including the unscraped second generation", got)
	}
}

func TestCarryV8RetirementBetweenReadAndFoldCountsOnce(t *testing.T) {
	var carry Carry
	first := newCarryShadowClassifier(5)
	readAt := carry.Generation()
	live := first.ShadowWouldHaveDroppedTotal()
	carry.Retire(carryTestClassifier{v8: first})
	if got := carry.v8ShadowTotalAt(live, readAt); got != 5 {
		t.Fatalf("stale live total folded after retirement = %d, want 5", got)
	}
	if got := carry.V8ShadowTotal(newCarryShadowClassifier(2)); got != 7 {
		t.Fatalf("replacement live total = %d, want 7", got)
	}
}

func newCarryShadowClassifier(drops int) *v8classifier.Classifier {
	classifier := v8classifier.New(v8classifier.ModeShadow)
	for i := 0; i < drops; i++ {
		now := time.Unix(int64(i), 0)
		classifier.Observe(transport.StreamEvent{Kind: transport.StreamEventStarted, Data: 0x71}, now)
		classifier.Observe(transport.StreamEvent{Kind: transport.StreamEventByte, Byte: 0xAA}, now)
		classifier.Observe(transport.StreamEvent{Kind: transport.StreamEventReset}, now)
	}
	return classifier
}

func TestCarryDiagTotalsStayMonotoneAcrossReplacement(t *testing.T) {
	var carry Carry
	first := carryDiagSnapshot(3, 1, 7, 11, 13, 2, 0)
	first.ID, first.GrantsTotal = 23, 24
	got, generation := carry.DiagSnapshot(first)
	assertCarrySnapshot(t, got, first, generation, 0)
	got.InactiveReasonCounts[ReasonMaxOwnership] = 100
	if first.InactiveReasonCounts[ReasonMaxOwnership] != 2 {
		t.Fatal("returned reason totals alias the live snapshot")
	}

	// Admission can withdraw before retirement has collected the final counts.
	// An unseen zero reason does not get added from the floor alone.
	want := carryDiagSnapshot(3, 1, 7, 11, 13, 2, 0)
	delete(want.InactiveReasonCounts, ReasonContextCancel)
	got, generation = carry.DiagSnapshot(ActiveTxnSnapshot{})
	assertCarrySnapshot(t, got, want, generation, 0)

	last := carryDiagSnapshot(4, 3, 8, 15, 17, 4, 0)
	carry.Retire(carryTestClassifier{snapshot: last})
	got, generation = carry.DiagSnapshot(ActiveTxnSnapshot{})
	assertCarrySnapshot(t, got, last, generation, 1)
	last.InactiveReasonCounts[ReasonMaxOwnership] = 101

	second := carryDiagSnapshot(2, 4, 1, 5, 6, 1, 9)
	second.ID, second.GrantsTotal = 1, 2
	want = carryDiagSnapshot(6, 7, 9, 20, 23, 5, 9)
	want.ID, want.GrantsTotal = second.ID, second.GrantsTotal
	got, generation = carry.DiagSnapshot(second)
	assertCarrySnapshot(t, got, want, generation, 1)
}

func TestCarryDiagRetirementBetweenReadAndFoldCountsOnce(t *testing.T) {
	var carry Carry
	first := carryTestClassifier{snapshot: carryDiagSnapshot(3, 1, 7, 11, 13, 2, 3)}
	first.snapshot.ID = 23
	readAt := carry.Generation()
	live := first.ActiveTxnSnapshot()
	carry.Retire(first)
	got, generation := carry.DiagSnapshotAt(live, readAt)
	assertCarrySnapshot(t, got, carryDiagSnapshot(3, 1, 7, 11, 13, 2, 3), generation, 1)
	got, generation = carry.DiagSnapshot(carryDiagSnapshot(1, 2, 3, 4, 5, 1, 2))
	assertCarrySnapshot(t, got, carryDiagSnapshot(4, 3, 10, 15, 18, 3, 5), generation, 1)
}

func TestCarryDiagFloorSurvivesLowerRetirementRead(t *testing.T) {
	var carry Carry
	floor := carryDiagSnapshot(4, 6, 8, 10, 12, 14, 16)
	carry.DiagSnapshot(floor)
	carry.Retire(carryTestClassifier{snapshot: carryDiagSnapshot(1, 2, 3, 4, 5, 6, 7)})
	got, generation := carry.DiagSnapshot(ActiveTxnSnapshot{})
	assertCarrySnapshot(t, got, floor, generation, 1)
	got, generation = carry.DiagSnapshot(carryDiagSnapshot(4, 5, 6, 7, 8, 9, 10))
	assertCarrySnapshot(t, got, carryDiagSnapshot(5, 7, 9, 11, 13, 15, 17), generation, 1)
}

func carryDiagSnapshot(lead, suffix, stale, drains, foreign, ownership, cancel uint64) ActiveTxnSnapshot {
	return ActiveTxnSnapshot{
		EscapePairLeadFailures:    lead,
		EscapePairSuffixFailures:  suffix,
		StaleActiveBytesDiscarded: stale,
		InterWriteDrainTotal:      drains,
		ForeignInitiatorReleases:  foreign,
		InactiveReasonCounts:      map[ActiveTxnInactiveReason]uint64{ReasonMaxOwnership: ownership, ReasonContextCancel: cancel},
	}
}

func assertCarrySnapshot(t *testing.T, got, want ActiveTxnSnapshot, generation, wantGeneration uint64) {
	t.Helper()
	if generation != wantGeneration || !reflect.DeepEqual(got, want) {
		t.Fatalf("snapshot (generation %d) = %+v, want (generation %d) %+v", generation, got, wantGeneration, want)
	}
}

func TestCarryLiveEscapePairFailuresReadsOneGeneration(t *testing.T) {
	var carry Carry
	first := carryTestClassifier{snapshot: carryDiagSnapshot(3, 7, 0, 0, 0, 0, 0)}
	second := carryDiagSnapshot(2, 5, 0, 0, 0, 0, 0)
	reads := 0
	lead, suffix, generation := carry.LiveEscapePairFailures(func() ActiveTxnSnapshot {
		reads++
		if reads == 1 {
			carry.Retire(first)
			return first.snapshot
		}
		return second
	})
	if reads != 2 || lead != 2 || suffix != 5 || generation != 1 {
		t.Fatalf("after replacement got %d/%d in generation %d after %d reads, want 2/5 in generation 1 after two reads", lead, suffix, generation, reads)
	}
	lead, suffix, generation = carry.LiveEscapePairFailures(func() ActiveTxnSnapshot { return ActiveTxnSnapshot{} })
	if lead != 0 || suffix != 0 || generation != 1 {
		t.Fatalf("admission gap got %d/%d in generation %d, want 0/0 in generation 1", lead, suffix, generation)
	}
	reads = 0
	lead, suffix, generation = carry.LiveEscapePairFailures(func() ActiveTxnSnapshot {
		reads++
		carry.Retire(first)
		return first.snapshot
	})
	if reads != 3 || lead != 0 || suffix != 0 || generation != 4 {
		t.Fatalf("unstable reads got %d/%d in generation %d after %d reads, want 0/0 in generation 4 after three reads", lead, suffix, generation, reads)
	}
}

func TestOpenAdapterDirectCarryAcrossReplacement(t *testing.T) {
	var carry Carry
	addr, _ := serveGenerationAdapter(t)
	settings := AdapterDirectSettings{
		Protocol: "adapter-direct", Address: addr,
		Carry: &carry, AdapterStepMemory: NewAdapterStepMemory(),
	}
	first, closeFirst := openGenerationForTest(t, &settings)
	memory := carry.StepMemory()
	if memory == nil || first.AdapterStepMemory() != memory || !memory.spendReset() {
		t.Fatal("first generation did not get the carry's available reset budget")
	}
	first.activeTxn.staleActiveDiscarded.Add(7)
	for range 2 {
		if err := closeFirst(); err != nil {
			t.Fatal(err)
		}
	}
	got, generation := carry.DiagSnapshot(ActiveTxnSnapshot{})
	if got.StaleActiveBytesDiscarded != 7 || generation != 1 {
		t.Fatalf("first close totals = %d in generation %d, want 7 in generation 1", got.StaleActiveBytesDiscarded, generation)
	}

	settings.Address, _ = serveGenerationAdapter(t)
	second, closeSecond := openGenerationForTest(t, &settings)
	if second.AdapterStepMemory() != memory || second.AdapterStepMemory().spendReset() {
		t.Fatal("replacement lost the carry's spent reset budget")
	}
	second.activeTxn.staleActiveDiscarded.Add(2)
	if err := closeSecond(); err != nil {
		t.Fatal(err)
	}
	got, generation = carry.DiagSnapshot(ActiveTxnSnapshot{})
	if got.StaleActiveBytesDiscarded != 9 || generation != 2 {
		t.Fatalf("replacement close totals = %d in generation %d, want 9 in generation 2", got.StaleActiveBytesDiscarded, generation)
	}
}

func TestOpenAdapterDirectCarryFailedOpenDoesNotRetire(t *testing.T) {
	t.Setenv(v8classifier.EnvVarName, "")
	var carry Carry
	addr, _ := serveGenerationAdapter(t)
	occupied := listenForGenerationTest(t)
	settings := AdapterDirectSettings{
		Protocol: "adapter-direct", Address: addr,
		ProxyListenAddr: occupied.Addr().String(), Carry: &carry,
	}
	_, _, closer, err := OpenAdapterDirect(context.Background(), &settings)
	if closer != nil {
		_ = closer()
	}
	if err == nil || !strings.HasPrefix(err.Error(), "proxy listener: ") || closer != nil {
		t.Fatalf("open with occupied proxy listener = %v, want proxy listener error and no closer", err)
	}
	if got := carry.Generation(); got != 0 {
		t.Fatalf("failed open advanced generation to %d, want 0", got)
	}
}
