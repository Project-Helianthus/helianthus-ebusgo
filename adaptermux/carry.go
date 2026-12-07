package adaptermux

import (
	"maps"
	"sync"

	"github.com/Project-Helianthus/helianthus-ebusgo/adaptermux/v8classifier"
)

// Carry keeps adapter-direct lifetime diagnostics and step memory across
// transport generations. Its zero value is ready to use. Share it by pointer
// across generations of one driver and retire each generation once, after it
// closes and before its replacement is admitted.
type Carry struct {
	mu          sync.Mutex
	generation  uint64
	v8Retired   uint64
	v8Floor     uint64
	diagRetired muxDiagTotals
	diagFloor   muxDiagTotals
	stepMemory  *AdapterStepMemory
}

// StepMemory returns the shared step memory, creating it on first use.
func (c *Carry) StepMemory() *AdapterStepMemory {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.stepMemory == nil {
		c.stepMemory = NewAdapterStepMemory()
	}
	return c.stepMemory
}

// Retire folds the final classifier and transaction totals into the carry and
// advances its generation. OpenAdapterDirect's returned closer does this for
// a successfully opened transport when a Carry is supplied.
func (c *Carry) Retire(classifier interface {
	ActiveTxnSnapshot() ActiveTxnSnapshot
	V8Classifier() *v8classifier.Classifier
}) {
	if c == nil {
		return
	}
	var snapshot ActiveTxnSnapshot
	var shadowTotal uint64
	if classifier != nil {
		snapshot = classifier.ActiveTxnSnapshot()
		shadowTotal = classifier.V8Classifier().ShadowWouldHaveDroppedTotal()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.v8Retired += shadowTotal
	c.v8Floor = max(c.v8Floor, c.v8Retired)
	c.diagRetired = c.diagRetired.plus(muxDiagTotalsOf(snapshot))
	c.diagFloor = c.diagRetired.raiseTo(c.diagFloor)
	c.generation++
}

// Generation returns the number of generations retired by the carry.
func (c *Carry) Generation() uint64 {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.generation
}

// DiagSnapshot replaces the lifetime total fields of an admitted snapshot
// with cumulative values and returns the carry's generation. Pass a zero
// snapshot when no generation is admitted to get the last floor. Use
// DiagSnapshotAt if retirement can occur between taking and folding the snapshot.
func (c *Carry) DiagSnapshot(current ActiveTxnSnapshot) (ActiveTxnSnapshot, uint64) {
	return c.DiagSnapshotAt(current, c.Generation())
}

// DiagSnapshotAt folds a snapshot with the identifier from Generation taken
// before the live read. If retirement advanced the identifier, it discards
// the live snapshot because retirement has already folded that generation.
func (c *Carry) DiagSnapshotAt(current ActiveTxnSnapshot, readAt uint64) (ActiveTxnSnapshot, uint64) {
	if c == nil {
		return current, 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.generation != readAt {
		current = ActiveTxnSnapshot{}
	}
	total := c.diagRetired.plus(muxDiagTotalsOf(current)).raiseTo(c.diagFloor)
	c.diagFloor = total
	current.InactiveReasonCounts = maps.Clone(total.endings)
	current.StaleActiveBytesDiscarded = total.staleBytes
	current.InterWriteDrainTotal = total.interWriteDrains
	current.ForeignInitiatorReleases = total.foreignReleases
	current.EscapePairLeadFailures = total.escapePairLeadFailures
	current.EscapePairSuffixFailures = total.escapePairSuffixFailures
	return current, c.generation
}

// V8ShadowTotal folds the shadow total of the currently admitted classifier.
// Resolve and read the classifier under driver admission. A nil classifier
// returns the last floor.
func (c *Carry) V8ShadowTotal(current *v8classifier.Classifier) uint64 {
	if c == nil {
		return current.ShadowWouldHaveDroppedTotal()
	}
	readAt := c.Generation()
	return c.v8ShadowTotalAt(current.ShadowWouldHaveDroppedTotal(), readAt)
}

func (c *Carry) v8ShadowTotalAt(current, readAt uint64) uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.generation != readAt {
		current = 0
	}
	c.v8Floor = max(c.v8Floor, c.v8Retired+current)
	return c.v8Floor
}

// LiveEscapePairFailures reads the admitted generation's raw escape-pair
// failures and returns its identifier. The read should return a zero snapshot
// when no generation is admitted. After three reads that cross retirements,
// the counts are zero and the identifier is the carry's current generation.
func (c *Carry) LiveEscapePairFailures(read func() ActiveTxnSnapshot) (lead, suffix, generation uint64) {
	for attempt := 0; attempt < 3; attempt++ {
		before := c.Generation()
		snapshot := read()
		after := c.Generation()
		if before == after {
			return snapshot.EscapePairLeadFailures, snapshot.EscapePairSuffixFailures, after
		}
	}
	return 0, 0, c.Generation()
}

type muxDiagTotals struct {
	endings                  map[ActiveTxnInactiveReason]uint64
	staleBytes               uint64
	interWriteDrains         uint64
	foreignReleases          uint64
	escapePairLeadFailures   uint64
	escapePairSuffixFailures uint64
}

func muxDiagTotalsOf(snapshot ActiveTxnSnapshot) muxDiagTotals {
	return muxDiagTotals{
		endings:                  snapshot.InactiveReasonCounts,
		staleBytes:               snapshot.StaleActiveBytesDiscarded,
		interWriteDrains:         snapshot.InterWriteDrainTotal,
		foreignReleases:          snapshot.ForeignInitiatorReleases,
		escapePairLeadFailures:   snapshot.EscapePairLeadFailures,
		escapePairSuffixFailures: snapshot.EscapePairSuffixFailures,
	}
}

func (totals muxDiagTotals) plus(other muxDiagTotals) muxDiagTotals {
	sum := muxDiagTotals{
		endings:                  make(map[ActiveTxnInactiveReason]uint64, len(totals.endings)+len(other.endings)),
		staleBytes:               totals.staleBytes + other.staleBytes,
		interWriteDrains:         totals.interWriteDrains + other.interWriteDrains,
		foreignReleases:          totals.foreignReleases + other.foreignReleases,
		escapePairLeadFailures:   totals.escapePairLeadFailures + other.escapePairLeadFailures,
		escapePairSuffixFailures: totals.escapePairSuffixFailures + other.escapePairSuffixFailures,
	}
	for reason, count := range totals.endings {
		sum.endings[reason] += count
	}
	for reason, count := range other.endings {
		sum.endings[reason] += count
	}
	return sum
}

func (totals muxDiagTotals) raiseTo(floor muxDiagTotals) muxDiagTotals {
	out := muxDiagTotals{
		endings:                  maps.Clone(totals.endings),
		staleBytes:               max(totals.staleBytes, floor.staleBytes),
		interWriteDrains:         max(totals.interWriteDrains, floor.interWriteDrains),
		foreignReleases:          max(totals.foreignReleases, floor.foreignReleases),
		escapePairLeadFailures:   max(totals.escapePairLeadFailures, floor.escapePairLeadFailures),
		escapePairSuffixFailures: max(totals.escapePairSuffixFailures, floor.escapePairSuffixFailures),
	}
	for reason, count := range floor.endings {
		if count > out.endings[reason] {
			out.endings[reason] = count
		}
	}
	return out
}
