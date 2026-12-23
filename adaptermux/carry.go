package adaptermux

import (
	"maps"
	"sync"
	"sync/atomic"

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

	// upstreamLosses counts the generations that handed a connection loss to
	// their owner; healedLosses is how many of them a replacement has
	// answered.
	upstreamLosses uint64
	healedLosses   uint64
	// sessionSeq numbers the external sessions of every generation.
	sessionSeq atomic.Uint64
}

func (c *Carry) noteUpstreamLost() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.upstreamLosses++
}

func (c *Carry) upstreamLossCount() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.upstreamLosses
}

// noteUpstreamConnected records that a generation opened after lossesBefore
// losses is connected. It completes one reconnect if one of those losses has
// none yet; a failed open never gets here.
func (c *Carry) noteUpstreamConnected(lossesBefore uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if lossesBefore <= c.healedLosses {
		return
	}
	c.healedLosses = lossesBefore
	c.diagRetired.upstreamReconnects++
	c.diagFloor = c.diagRetired.raiseTo(c.diagFloor)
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
	current.SessionDiscontinuities = withCounts(current.SessionDiscontinuities, total.discontinuities)
	current.UpstreamReconnects = total.upstreamReconnects
	current.ContendedSelectionsGatewayWon = total.contendedGatewayWon
	current.ContendedSelectionsExternalWon = total.contendedExternalWon
	current.RetainedBidsGranted = total.retainedGranted
	current.RetainedBidsNotGranted = total.retainedNotGranted
	current.StartHandoffs = maps.Clone(total.startHandoffs)
	current.Responder = total.responder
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
	// discontinuities holds the fixed session labels only: an external
	// session's entry goes away with its session.
	discontinuities      map[string]uint64
	upstreamReconnects   uint64
	contendedGatewayWon  uint64
	contendedExternalWon uint64
	retainedGranted      uint64
	retainedNotGranted   uint64
	startHandoffs        map[byte]uint64
	responder            ResponderDiag
}

func muxDiagTotalsOf(snapshot ActiveTxnSnapshot) muxDiagTotals {
	var fixed map[string]uint64
	for _, label := range [...]string{SessionLabelGateway, SessionLabelPassive} {
		if count, ok := snapshot.SessionDiscontinuities[label]; ok {
			fixed = withCounts(fixed, map[string]uint64{label: count})
		}
	}
	return muxDiagTotals{
		endings:                  snapshot.InactiveReasonCounts,
		staleBytes:               snapshot.StaleActiveBytesDiscarded,
		interWriteDrains:         snapshot.InterWriteDrainTotal,
		foreignReleases:          snapshot.ForeignInitiatorReleases,
		escapePairLeadFailures:   snapshot.EscapePairLeadFailures,
		escapePairSuffixFailures: snapshot.EscapePairSuffixFailures,
		discontinuities:          fixed,
		upstreamReconnects:       snapshot.UpstreamReconnects,
		contendedGatewayWon:      snapshot.ContendedSelectionsGatewayWon,
		contendedExternalWon:     snapshot.ContendedSelectionsExternalWon,
		retainedGranted:          snapshot.RetainedBidsGranted,
		retainedNotGranted:       snapshot.RetainedBidsNotGranted,
		startHandoffs:            snapshot.StartHandoffs,
		responder:                snapshot.Responder,
	}
}

// withCounts sets the entries of from in a copy of into. Two empty maps give
// nil.
func withCounts[K comparable](into, from map[K]uint64) map[K]uint64 {
	if len(into)+len(from) == 0 {
		return nil
	}
	out := make(map[K]uint64, len(into)+len(from))
	maps.Copy(out, into)
	maps.Copy(out, from)
	return out
}

// addCounts sums two keyed totals. Two empty maps give nil.
func addCounts[K comparable](a, b map[K]uint64) map[K]uint64 {
	out := withCounts(a, nil)
	for key, count := range b {
		if out == nil {
			out = make(map[K]uint64, len(b))
		}
		out[key] += count
	}
	return out
}

// maxCounts lifts every keyed total to at least the floor's.
func maxCounts[K comparable](totals, floor map[K]uint64) map[K]uint64 {
	out := withCounts(totals, nil)
	for key, count := range floor {
		if out == nil {
			out = make(map[K]uint64, len(floor))
		}
		out[key] = max(out[key], count)
	}
	return out
}

func (totals muxDiagTotals) plus(other muxDiagTotals) muxDiagTotals {
	sum := muxDiagTotals{
		endings:                  make(map[ActiveTxnInactiveReason]uint64, len(totals.endings)+len(other.endings)),
		staleBytes:               totals.staleBytes + other.staleBytes,
		interWriteDrains:         totals.interWriteDrains + other.interWriteDrains,
		foreignReleases:          totals.foreignReleases + other.foreignReleases,
		escapePairLeadFailures:   totals.escapePairLeadFailures + other.escapePairLeadFailures,
		escapePairSuffixFailures: totals.escapePairSuffixFailures + other.escapePairSuffixFailures,
		discontinuities:          addCounts(totals.discontinuities, other.discontinuities),
		upstreamReconnects:       totals.upstreamReconnects + other.upstreamReconnects,
		contendedGatewayWon:      totals.contendedGatewayWon + other.contendedGatewayWon,
		contendedExternalWon:     totals.contendedExternalWon + other.contendedExternalWon,
		retainedGranted:          totals.retainedGranted + other.retainedGranted,
		retainedNotGranted:       totals.retainedNotGranted + other.retainedNotGranted,
		startHandoffs:            addCounts(totals.startHandoffs, other.startHandoffs),
		responder: ResponderDiag{
			Late:         totals.responder.Late + other.responder.Late,
			StageDiscard: totals.responder.StageDiscard + other.responder.StageDiscard,
			Stale:        totals.responder.Stale + other.responder.Stale,
			WindowSend:   totals.responder.WindowSend + other.responder.WindowSend,
			Nack:         totals.responder.Nack + other.responder.Nack,
			Retransmit:   totals.responder.Retransmit + other.responder.Retransmit,
			Competing:    totals.responder.Competing + other.responder.Competing,
		},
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
		discontinuities:          maxCounts(totals.discontinuities, floor.discontinuities),
		upstreamReconnects:       max(totals.upstreamReconnects, floor.upstreamReconnects),
		contendedGatewayWon:      max(totals.contendedGatewayWon, floor.contendedGatewayWon),
		contendedExternalWon:     max(totals.contendedExternalWon, floor.contendedExternalWon),
		retainedGranted:          max(totals.retainedGranted, floor.retainedGranted),
		retainedNotGranted:       max(totals.retainedNotGranted, floor.retainedNotGranted),
		startHandoffs:            maxCounts(totals.startHandoffs, floor.startHandoffs),
		responder: ResponderDiag{
			Late:         max(totals.responder.Late, floor.responder.Late),
			StageDiscard: max(totals.responder.StageDiscard, floor.responder.StageDiscard),
			Stale:        max(totals.responder.Stale, floor.responder.Stale),
			WindowSend:   max(totals.responder.WindowSend, floor.responder.WindowSend),
			Nack:         max(totals.responder.Nack, floor.responder.Nack),
			Retransmit:   max(totals.responder.Retransmit, floor.responder.Retransmit),
			Competing:    max(totals.responder.Competing, floor.responder.Competing),
		},
	}
	for reason, count := range floor.endings {
		if count > out.endings[reason] {
			out.endings[reason] = count
		}
	}
	return out
}
