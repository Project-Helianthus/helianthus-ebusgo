package engine

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/engine/evidence/specimens"
	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
)

const (
	observeFirstFramesHardCap      = 2048
	observeFirstErrorsHardCap      = 512
	observeFirstPeriodicitySamples = 3
	observeFirstBusyWindowHorizon  = time.Hour

	specimenMaxPerFamily = specimens.MaxPerFamily
	specimenMaxFamilies  = specimens.MaxFamilies
)

var (
	busyWindows               = []string{"1m", "5m", "15m", "1h"}
	reconstructorRecoveryKeys = []string{"unexpected_syn", "transport_reset", "decode_fault"}
)

type BusObservabilityStore struct {
	cfg Config

	now func() time.Time

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	reconstructor *PassiveTransactionReconstructor

	mu sync.RWMutex

	transportClass       string
	activeTimingQuality  string
	passiveTimingQuality string
	lastUpdatedAt        time.Time
	// Effective observe-first flags are config-derived and process-lifetime immutable.
	// This clock records when that normalized process configuration was captured.
	featureFlagsUpdatedAt time.Time

	frames     map[frameSeriesKey]uint64
	errors     map[errorSeriesKey]uint64
	frameBytes map[frameBytesSeriesKey]uint64
	// echoMismatchSubclasses records the detailed cause of each echo mismatch.
	echoMismatchSubclasses map[echoMismatchSubclassKey]uint64
	// escapePairAttributed is how many mux escape-pair verification
	// failures were already matched to an echo_mismatch event.
	escapePairAttributed uint64
	// escapePairGeneration identifies the driver generation whose counts
	// escapePairAttributed refers to.
	escapePairGeneration uint64
	// lastByteEchoMismatchAt is when the latest echo_mismatch event
	// carrying an observed byte was recorded; zero when none is
	// pending. A byte-less event right after it is the protocol
	// layer's outcome re-emit of the same observation.
	lastByteEchoMismatchAt time.Time
	// lastEchoMismatchRequest is the request carried by that event, when
	// it had one; a re-emit carrying a different request is not a repeat.
	lastEchoMismatchRequest    protocol.Frame
	lastEchoMismatchHasRequest bool

	recent      []BusMessageRecord
	recentStart int
	recentLen   int

	addressBuckets map[byte]string
	addressOrder   []byte

	busySegments []busySegment
	totalBusy    time.Duration

	periodicity               map[periodicityKey]*BusPeriodicityEntry
	periodicityOverflowTotal  uint64
	seriesBudgetOverflowTotal uint64

	passive passiveWarmupRuntime

	specimens specimens.Store

	// activeArbitrationHoldProvider returns the adapter multiplexer's
	// active arbitration hold reason, "" when not held. Set via
	// SetActiveArbitrationHoldProvider; nil when no adaptermux is wired.
	activeArbitrationHoldProvider func() string
	// escapePairFailureProvider returns the mux escape-pair failure counts.
	escapePairFailureProvider func() (lead, suffix, generation uint64)

	// evidence buffers passive observations for the runtime discovery
	// promotion pipeline. Addresses accumulate evidence as their traffic
	// is observed. The host can probe addresses that cross the threshold.
	//
	// The buffer is read by an external promoter goroutine via
	// EvidenceBuffer(); writes happen on the passive-event path under
	// the buffer's own mutex.
	evidence *EvidenceBuffer
	// evidenceSourceProvider returns the host's admitted source
	// address. The store filters self-source traffic out of evidence
	// recording so the host never promotes its own admitted source.
	// Nil-safe: when unset the store records all non-self-evident
	// traffic (which is the historical / test default).
	evidenceSourceProvider func() byte
}

type BusMessageRecord struct {
	Scope       string
	Family      string
	FrameType   string
	Outcome     string
	ObservedAt  time.Time
	Source      byte
	Target      byte
	RequestLen  int
	ResponseLen int
}

type BusPeriodicityEntry struct {
	SourceBucket   string
	TargetBucket   string
	Primary        byte
	Secondary      byte
	Family         string
	State          string
	LastSeen       time.Time
	SampleCount    int
	LastInterval   time.Duration
	MeanInterval   time.Duration
	MinInterval    time.Duration
	MaxInterval    time.Duration
	lastObservedAt time.Time
	totalInterval  time.Duration
}

type frameSeriesKey struct {
	Scope     string
	Source    string
	Target    string
	Family    string
	FrameType string
}

type errorSeriesKey struct {
	Scope string
	Class string
	Phase string
}

type echoMismatchSubclassKey struct {
	Subclass string
}

type frameBytesSeriesKey struct {
	Scope     string
	Family    string
	FrameType string
	Part      string
}

type periodicityKey struct {
	SourceBucket string
	TargetBucket string
	Primary      byte
	Secondary    byte
}

type busySegment struct {
	Start time.Time
	End   time.Time
}

type passiveWarmupRuntime struct {
	processStartedAt           time.Time
	startupWindowClosed        bool
	state                      string
	unavailableReason          string
	sessionStartedAt           time.Time
	sessionDeadline            time.Time
	settlingDeadline           time.Time
	connectedWindow            time.Duration
	requiredTransactions       int
	completedTransactions      int
	terminalEvents             int
	symbolBaseline             uint64
	fallbackHealthy            bool
	probeAttemptsTotal         uint64
	probeOutcomes              map[string]uint64
	transitions                map[string]uint64
	lastCompletionMode         string
	completedTransactionsTotal uint64
}

func NewBusObservabilityStore(cfg Config) *BusObservabilityStore {
	cfg = applyDefaults(cfg)
	now := time.Now()
	store := &BusObservabilityStore{
		cfg:                    cfg,
		now:                    time.Now,
		transportClass:         string(canonicalTransportProtocol(cfg.TransportConfig.Protocol)),
		activeTimingQuality:    timingQualityForActive(cfg),
		passiveTimingQuality:   timingQualityForPassive(cfg),
		lastUpdatedAt:          now,
		featureFlagsUpdatedAt:  now,
		frames:                 make(map[frameSeriesKey]uint64),
		errors:                 make(map[errorSeriesKey]uint64),
		frameBytes:             make(map[frameBytesSeriesKey]uint64),
		echoMismatchSubclasses: make(map[echoMismatchSubclassKey]uint64),
		recent:                 make([]BusMessageRecord, cfg.ObserveFirstRecentMessageCapacity),
		addressBuckets:         make(map[byte]string),
		periodicity:            make(map[periodicityKey]*BusPeriodicityEntry),
		passive: passiveWarmupRuntime{
			processStartedAt: now,
			state:            "unavailable",
			probeOutcomes:    make(map[string]uint64),
			transitions:      make(map[string]uint64),
		},
	}
	if buf, err := NewEvidenceBuffer(128, cfg.EvidenceBaselineTopologySeed); err == nil {
		store.evidence = buf
	}
	if reason := PassiveTransportUnavailableReason(cfg); reason != "" {
		store.passive.unavailableReason = reason
	}
	return store
}

// EvidenceBuffer returns the runtime passive-evidence buffer used by the
// discovery promoter. Returns nil if the buffer was not constructed
// (e.g. invalid seed at startup); callers must nil-check.
func (store *BusObservabilityStore) EvidenceBuffer() *EvidenceBuffer {
	if store == nil {
		return nil
	}
	return store.evidence
}

// SetAdmittedSourceProvider installs the function the store uses to
// learn which address has been admitted as the host's source. This
// must be set after the source-address selection completes; the store
// uses it to filter self-source traffic out of evidence recording so
// the host never feeds its own probes back into the promotion
// pipeline. Nil-safe: when unset, all non-self-evident traffic flows
// to the buffer (legacy / test default).
func (store *BusObservabilityStore) SetAdmittedSourceProvider(provider func() byte) {
	if store == nil {
		return
	}
	store.mu.Lock()
	store.evidenceSourceProvider = provider
	store.mu.Unlock()
}

func (store *BusObservabilityStore) OnBusEvent(event protocol.BusEvent) error {
	if store == nil {
		return nil
	}

	var escapePairTotal, escapePairGeneration uint64
	escapePairKnown := false
	if event.Kind == protocol.BusEventTimeout ||
		(event.Kind == protocol.BusEventEchoMismatch && !echoMismatchByteObserved(event)) {
		store.mu.Lock()
		provider := store.escapePairFailureProvider
		store.mu.Unlock()
		if provider != nil {
			lead, suffix, generation := provider()
			escapePairTotal = lead + suffix
			escapePairGeneration = generation
			escapePairKnown = true
		}
	}

	store.mu.Lock()
	defer store.mu.Unlock()

	if event.Kind != protocol.BusEventEchoMismatch {
		store.lastByteEchoMismatchAt = time.Time{}
	}

	if escapePairKnown {
		store.syncEscapePairGenerationLocked(escapePairTotal, escapePairGeneration)
	}

	// A no-echo escape-pair failure surfaces as a timeout event, never as
	// an echo mismatch; settle it here so a later unrelated byte-less
	// mismatch does not consume it.
	if event.Kind == protocol.BusEventTimeout && escapePairKnown {
		store.escapePairAttributed = escapePairTotal
	}

	mutated := false
	switch event.Kind {
	case protocol.BusEventAttemptComplete:
		store.recordActiveFrameLocked(event)
		mutated = true
	case protocol.BusEventTimeout, protocol.BusEventNACK, protocol.BusEventCRCMismatch, protocol.BusEventEchoMismatch:
		store.recordActiveErrorLocked(event, escapePairTotal, escapePairKnown)
		mutated = true
	case protocol.BusEventRetry:
		if event.Outcome == protocol.BusOutcomeCollision {
			store.incrementErrorLocked(errorSeriesKey{
				Scope: "active",
				Class: "collision",
				Phase: "request",
			})
			mutated = true
		}
	}
	if mutated {
		store.touchLocked(store.now())
	}
	return nil
}

func (store *BusObservabilityStore) AttachReconstructor(ctx context.Context, reconstructor *PassiveTransactionReconstructor) error {
	if store == nil || reconstructor == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}

	if store.cfg.LocalAddressSnapshotter != nil {
		reconstructor.SetLocalAddressSnapshotter(store.cfg.LocalAddressSnapshotter)
	}

	store.mu.Lock()
	if store.ctx != nil {
		store.mu.Unlock()
		return fmt.Errorf("observability store already attached")
	}
	store.ctx, store.cancel = context.WithCancel(ctx)
	store.reconstructor = reconstructor
	store.wg.Add(1)
	store.mu.Unlock()

	go store.runPassiveLoop()
	return nil
}

func (store *BusObservabilityStore) Close() error {
	if store == nil {
		return nil
	}
	store.mu.Lock()
	cancel := store.cancel
	store.cancel = nil
	store.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	store.wg.Wait()
	return nil
}

func (store *BusObservabilityStore) runPassiveLoop() {
	defer store.wg.Done()

	for {
		store.mu.RLock()
		ctx := store.ctx
		reconstructor := store.reconstructor
		store.mu.RUnlock()
		if ctx == nil || reconstructor == nil {
			return
		}
		if err := ctx.Err(); err != nil {
			return
		}

		subscription, err := reconstructor.Subscribe("observability-store", PassiveSubscriberCritical, 0)
		if err != nil {
			timer := time.NewTimer(100 * time.Millisecond)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
				continue
			}
		}

		snapshot := reconstructor.Snapshot()
		now := store.now()
		store.mu.Lock()
		store.refreshPassiveStateLocked(now, snapshot.TapStatus)
		store.bootstrapPassiveWarmupFromSnapshotLocked(now, snapshot)
		store.mu.Unlock()

		closedUnexpectedly := false
		for {
			select {
			case <-ctx.Done():
				subscription.Close()
				return
			case event, ok := <-subscription.Events():
				if !ok {
					closedUnexpectedly = ctx.Err() == nil
					goto nextSubscription
				}
				store.OnPassiveClassifiedEvent(event)
			}
		}

	nextSubscription:
		if closedUnexpectedly {
			store.mu.Lock()
			store.passiveNoteTimeoutLocked(store.now(), "socket_loss")
			store.mu.Unlock()
		}
	}
}

func (store *BusObservabilityStore) bootstrapPassiveWarmupFromSnapshotLocked(now time.Time, snapshot PassiveReconstructorSnapshot) {
	if store.passive.state == "warming_up" || store.passive.state == "available" {
		return
	}
	if !snapshot.TapStatus.Connected {
		return
	}

	observedAt := snapshot.TapStatus.LastConnectAt
	if observedAt.IsZero() {
		observedAt = now
	}
	store.passiveStartWarmupLocked(observedAt, false)
}

func (store *BusObservabilityStore) OnPassiveClassifiedEvent(event PassiveClassifiedEvent) {
	if store == nil {
		return
	}
	store.mu.Lock()
	defer store.mu.Unlock()

	store.refreshPassiveStateLocked(store.now(), store.reconstructorSnapshotLocked().TapStatus)

	switch event.Kind {
	case PassiveClassifiedEventBroadcastFrame, PassiveClassifiedEventMasterFrame, PassiveClassifiedEventTransaction:
		store.recordPassiveFrameLocked(event)
		store.recordEvidenceFromEventLocked(event)
	case PassiveClassifiedEventAbandonedTransaction:
		store.recordPassiveAbandonedLocked(event)
	case PassiveClassifiedEventDiscontinuity:
		store.recordPassiveDiscontinuityLocked(event)
	}
	if !event.ObservedAt.IsZero() {
		store.touchLocked(event.ObservedAt)
	} else {
		store.touchLocked(store.now())
	}
}

// recordEvidenceFromEventLocked records one observation per candidate address.
// The collaborator can recognize strong response evidence. Broadcasts
// contribute presence, and all other candidate traffic is weak evidence.
func (store *BusObservabilityStore) recordEvidenceFromEventLocked(event PassiveClassifiedEvent) {
	if store == nil || store.evidence == nil {
		return
	}
	now := event.ObservedAt
	if now.IsZero() {
		now = store.now()
	}
	admittedSource := byte(0)
	if store.evidenceSourceProvider != nil {
		admittedSource = store.evidenceSourceProvider()
	}

	strongResponseEvidence := false
	if event.Kind == PassiveClassifiedEventTransaction && event.HasResponse {
		strongResponseEvidence = strongDiscoveryEvidence(store.cfg.Collaborator, event.Request, event.Response)
	}

	// Per-event dedupe: a single transaction has both
	// request.Target and response.Source pointing at the same
	// responder; recording both would double-count and let a single
	// (non-coherent) frame cross the weak-evidence promotion
	// threshold. Track the highest-strength record per address
	// within this event.
	perEvent := make(map[byte]EvidenceStrength, 4)
	upgradeCandidate := func(addr byte, strength EvidenceStrength) {
		if !isPassiveEvidenceCandidate(addr, admittedSource) {
			return
		}
		if existing, ok := perEvent[addr]; !ok || strength > existing {
			perEvent[addr] = strength
		}
	}
	candidateKind := make(map[byte]string, 4)
	upgradeKind := func(addr byte, kind string) {
		if !isPassiveEvidenceCandidate(addr, admittedSource) {
			return
		}
		if _, ok := candidateKind[addr]; !ok {
			candidateKind[addr] = kind
		}
	}

	switch event.Kind {
	case PassiveClassifiedEventBroadcastFrame:
		// Sign-of-life broadcasts contribute only presence.
		// PresenceOnly keeps the address fresh in the buffer (so LRU
		// eviction does not lose long-lived presence) but does NOT
		// contribute to the promotion threshold — broadcast traffic
		// alone never promotes.
		upgradeCandidate(event.Request.Source, EvidencePresenceOnly)
		upgradeKind(event.Request.Source, "broadcast_source")
	case PassiveClassifiedEventMasterFrame:
		upgradeCandidate(event.Request.Source, EvidenceWeak)
		upgradeKind(event.Request.Source, "master_source")
		upgradeCandidate(event.Request.Target, EvidenceWeak)
		upgradeKind(event.Request.Target, "master_target")
	case PassiveClassifiedEventTransaction:
		responderStrength := EvidenceWeak
		if strongResponseEvidence {
			responderStrength = EvidenceStrong
		}
		upgradeCandidate(event.Request.Source, EvidenceWeak)
		upgradeKind(event.Request.Source, "tx_request_source")
		upgradeCandidate(event.Request.Target, responderStrength)
		upgradeKind(event.Request.Target, "tx_responder")
		if event.HasResponse {
			// Identical to request.Target in normal transactions —
			// dedupe via perEvent map, but still record the address
			// when the reconstructor surfaces an aliased response
			// source distinct from request.Target.
			upgradeCandidate(event.Response.Source, responderStrength)
			upgradeKind(event.Response.Source, "tx_responder")
		}
	}

	for addr, strength := range perEvent {
		store.evidence.Record(EvidenceRecord{
			Address:  addr,
			Strength: strength,
			Observed: now,
			Kind:     candidateKind[addr],
		})
	}
}

// isPassiveEvidenceCandidate excludes reserved addresses, initiators and the local source.
func isPassiveEvidenceCandidate(addr, admittedSource byte) bool {
	if addr == 0x00 || addr == 0xAA || addr == 0xFE || addr == 0xFF {
		return false
	}
	if addr < 0x03 {
		return false
	}
	if admittedSource != 0 && addr == admittedSource {
		return false
	}
	if protocol.IsInitiatorCapableAddress(addr) {
		return false
	}
	return true
}

func (store *BusObservabilityStore) RecentMessages(limit int) []BusMessageRecord {
	if store == nil {
		return nil
	}
	store.mu.RLock()
	defer store.mu.RUnlock()
	return store.recentMessagesLocked(limit)
}

func (store *BusObservabilityStore) PeriodicitySnapshot() []BusPeriodicityEntry {
	if store == nil {
		return nil
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	store.evictStalePeriodicityLocked(store.now())
	return store.periodicitySnapshotLocked()
}

// SetActiveArbitrationHoldProvider registers the source of the active
// arbitration hold reason ("" when not held). A non-empty reason is listed in
// the bus summary's degraded reasons. nil-store and nil-provider are no-ops for
// the summary.
func (store *BusObservabilityStore) SetActiveArbitrationHoldProvider(provider func() string) {
	if store == nil {
		return
	}
	store.mu.Lock()
	store.activeArbitrationHoldProvider = provider
	store.mu.Unlock()
}

// activeArbitrationHoldReason reads the provider outside store.mu.
func (store *BusObservabilityStore) activeArbitrationHoldReason() string {
	if store == nil {
		return ""
	}
	store.mu.RLock()
	provider := store.activeArbitrationHoldProvider
	store.mu.RUnlock()
	if provider == nil {
		return ""
	}
	return provider()
}

func (store *BusObservabilityStore) recordActiveFrameLocked(event protocol.BusEvent) {
	if !event.HasRequest {
		return
	}
	local := store.localAddressSnapshotLocked()
	frameType := classifyActiveFrameType(event.Request, local)
	family := classifyFamily(event.Request)
	sourceBucket := store.normalizeAddressLocked(event.Request.Source)
	targetBucket := store.normalizeAddressLocked(event.Request.Target)

	store.incrementFrameLocked(frameSeriesKey{
		Scope:     "active",
		Source:    sourceBucket,
		Target:    targetBucket,
		Family:    family,
		FrameType: frameType,
	})
	store.frameBytes[frameBytesSeriesKey{Scope: "active", Family: family, FrameType: frameType, Part: "request"}] += float64Frame(frameWireLen(event.Request))
	if event.HasResponse {
		store.frameBytes[frameBytesSeriesKey{Scope: "active", Family: family, FrameType: frameType, Part: "response"}] += float64Frame(responseWireLen(event.Response))
	}
	store.pushRecentLocked(BusMessageRecord{
		Scope:       "active",
		Family:      family,
		FrameType:   frameType,
		Outcome:     "success",
		ObservedAt:  store.now(),
		Source:      event.Request.Source,
		Target:      event.Request.Target,
		RequestLen:  frameWireLen(event.Request),
		ResponseLen: responseLen(event),
	})
}

func (store *BusObservabilityStore) recordActiveErrorLocked(event protocol.BusEvent, escapePairTotal uint64, escapePairKnown bool) {
	class, phase := classifyActiveError(event)
	if class == "" {
		return
	}
	counted := true
	subclass := ""
	if event.Kind == protocol.BusEventEchoMismatch {
		counted, subclass = store.attributeEchoMismatchLocked(event, escapePairTotal, escapePairKnown)
	}
	if counted {
		store.incrementErrorLocked(errorSeriesKey{
			Scope: "active",
			Class: class,
			Phase: phase,
		})
		if subclass != "" {
			store.echoMismatchSubclasses[echoMismatchSubclassKey{Subclass: subclass}]++
		}
	}
	if !counted || !event.HasRequest {
		// A suppressed re-emit is the same attempt already booked.
		return
	}
	family := classifyFamily(event.Request)
	frameType := classifyActiveFrameType(event.Request, store.localAddressSnapshotLocked())
	// Count a failed attempt alongside successful attempts because it reached the wire.
	store.incrementFrameLocked(frameSeriesKey{
		Scope:     "active",
		Source:    store.normalizeAddressLocked(event.Request.Source),
		Target:    store.normalizeAddressLocked(event.Request.Target),
		Family:    family,
		FrameType: frameType,
	})
	store.frameBytes[frameBytesSeriesKey{Scope: "active", Family: family, FrameType: frameType, Part: "request"}] += float64Frame(frameWireLen(event.Request))
	if event.HasResponse {
		// Partial-response failures (e.g. CRC mismatch on the
		// response) still carry response bytes that were on the
		// wire; book them so request+response bytes sum on
		// active-scope failure rows just as they do on the
		// passive abandoned-event row.
		store.frameBytes[frameBytesSeriesKey{Scope: "active", Family: family, FrameType: frameType, Part: "response"}] += float64Frame(responseWireLen(event.Response))
	}
	store.pushRecentLocked(BusMessageRecord{
		Scope:       "active",
		Family:      family,
		FrameType:   frameType,
		Outcome:     class,
		ObservedAt:  store.now(),
		Source:      event.Request.Source,
		Target:      event.Request.Target,
		RequestLen:  frameWireLen(event.Request),
		ResponseLen: responseLen(event),
	})
}

func (store *BusObservabilityStore) recordPassiveFrameLocked(event PassiveClassifiedEvent) {
	if !event.HasRequest {
		return
	}
	if event.Kind == PassiveClassifiedEventTransaction {
		store.passive.completedTransactionsTotal++
	}
	store.bootstrapPassiveWarmupFromTrafficLocked(event)
	now := event.ObservedAt
	local := store.localAddressSnapshotLocked()
	frameType := classifyPassiveFrameType(event, local)
	family := classifyFamily(event.Request)
	sourceBucket := store.normalizeAddressLocked(event.Request.Source)
	targetBucket := store.normalizeAddressLocked(event.Request.Target)

	store.incrementFrameLocked(frameSeriesKey{
		Scope:     "passive",
		Source:    sourceBucket,
		Target:    targetBucket,
		Family:    family,
		FrameType: frameType,
	})
	store.frameBytes[frameBytesSeriesKey{Scope: "passive", Family: family, FrameType: frameType, Part: "request"}] += float64Frame(frameWireLen(event.Request))
	if event.HasResponse {
		store.frameBytes[frameBytesSeriesKey{Scope: "passive", Family: family, FrameType: frameType, Part: "response"}] += float64Frame(responseWireLen(event.Response))
	}
	store.pushRecentLocked(BusMessageRecord{
		Scope:       "passive",
		Family:      family,
		FrameType:   frameType,
		Outcome:     "success",
		ObservedAt:  now,
		Source:      event.Request.Source,
		Target:      event.Request.Target,
		RequestLen:  frameWireLen(event.Request),
		ResponseLen: passiveResponseLen(event),
	})
	store.recordPassiveWarmupSuccessLocked(event)
	store.recordBusyLocked(event)
	store.recordPeriodicityLocked(event, family)
	if !implementedFamily(store.cfg.Collaborator, family) && event.HasRequest {
		store.pushSpecimenLocked(family, event, frameType, "success", event.ObservedAt)
	}
}

func (store *BusObservabilityStore) bootstrapPassiveWarmupFromTrafficLocked(event PassiveClassifiedEvent) {
	if store.passive.state != "unavailable" {
		return
	}
	switch store.passive.unavailableReason {
	case "capability_withdrawn", "unsupported_or_misconfigured":
		return
	}
	snapshot := store.reconstructorSnapshotLocked()
	if !snapshot.TapStatus.Connected {
		return
	}
	observedAt := event.ObservedAt
	if observedAt.IsZero() {
		observedAt = store.now()
	}
	store.passiveStartWarmupLocked(observedAt, false)
}

func isScanRelatedAbandon(reason PassiveAbandonReason) bool {
	switch reason {
	case PassiveAbandonReasonScanTimeout, PassiveAbandonReasonScanCollision, PassiveAbandonReasonArbitrationFragment:
		return true
	default:
		return false
	}
}

func (store *BusObservabilityStore) recordPassiveAbandonedLocked(event PassiveClassifiedEvent) {
	if event.HasRequest {
		family := classifyFamily(event.Request)
		local := store.localAddressSnapshotLocked()
		frameType := classifyPassiveFrameType(event, local)
		targetBucket := store.normalizeAddressLocked(event.Request.Target)
		if isScanRelatedAbandon(event.AbandonReason) {
			targetBucket = "scan"
		}
		store.incrementFrameLocked(frameSeriesKey{
			Scope:     "passive",
			Source:    store.normalizeAddressLocked(event.Request.Source),
			Target:    targetBucket,
			Family:    family,
			FrameType: frameType,
		})
		store.frameBytes[frameBytesSeriesKey{Scope: "passive", Family: family, FrameType: frameType, Part: "request"}] += float64Frame(frameWireLen(event.Request))
		if event.HasResponse {
			store.frameBytes[frameBytesSeriesKey{Scope: "passive", Family: family, FrameType: frameType, Part: "response"}] += float64Frame(responseWireLen(event.Response))
		}
		store.pushRecentLocked(BusMessageRecord{
			Scope:       "passive",
			Family:      family,
			FrameType:   frameType,
			Outcome:     string(event.AbandonReason),
			ObservedAt:  event.ObservedAt,
			Source:      event.Request.Source,
			Target:      event.Request.Target,
			RequestLen:  frameWireLen(event.Request),
			ResponseLen: passiveResponseLen(event),
		})
		if !implementedFamily(store.cfg.Collaborator, family) {
			store.pushSpecimenLocked(family, event, frameType, string(event.AbandonReason), event.ObservedAt)
		}
	}
	class, phase := classifyPassiveAbandon(event.AbandonReason)
	if class != "" {
		store.incrementErrorLocked(errorSeriesKey{
			Scope: "passive",
			Class: class,
			Phase: phase,
		})
	}
	store.passive.terminalEvents++
	if !event.ObservedAt.IsZero() {
		store.touchLocked(event.ObservedAt)
	} else {
		store.touchLocked(store.now())
	}
}

func (store *BusObservabilityStore) recordPassiveDiscontinuityLocked(event PassiveClassifiedEvent) {
	class := passiveDiscontinuityClass(event.DiscontinuityReason)
	if class != "" {
		store.incrementErrorLocked(errorSeriesKey{
			Scope: "passive",
			Class: class,
			Phase: "terminal",
		})
	}
	switch event.DiscontinuityReason {
	case PassiveDiscontinuityConnected:
		store.passiveStartWarmupLocked(event.ObservedAt, false)
	case PassiveDiscontinuityDisconnected:
		store.passiveNoteTimeoutLocked(event.ObservedAt, "socket_loss")
	case PassiveDiscontinuityTransportReset, PassiveDiscontinuityDecodeFault:
		store.passiveStartWarmupLocked(event.ObservedAt, true)
	case PassiveDiscontinuityCriticalSubscriberFault:
		if event.Subscriber != "" {
			store.passive.terminalEvents++
		}
	}
}

func (store *BusObservabilityStore) recordPassiveWarmupSuccessLocked(event PassiveClassifiedEvent) {
	if store.passive.state != "warming_up" {
		return
	}
	store.passive.terminalEvents++
	store.passive.completedTransactions++
	snapshot := store.reconstructorSnapshotLocked()
	if snapshot.TapStatus.ObservedSymbolCount-store.passive.symbolBaseline >= 100 && store.passive.terminalEvents > 0 {
		store.passive.fallbackHealthy = true
	}
	if event.Kind == PassiveClassifiedEventBroadcastFrame || event.Kind == PassiveClassifiedEventMasterFrame || event.Kind == PassiveClassifiedEventTransaction {
		store.passive.fallbackHealthy = true
	}
	store.promotePassiveIfReadyLocked(event.ObservedAt, snapshot.TapStatus)
}

func (store *BusObservabilityStore) recordBusyLocked(event PassiveClassifiedEvent) {
	if store.passiveTimingQuality == "unavailable" {
		return
	}
	if event.Timing.RequestStart.IsZero() || event.Timing.Terminal.IsZero() || !event.Timing.Terminal.After(event.Timing.RequestStart) {
		return
	}
	segment := busySegment{Start: event.Timing.RequestStart, End: event.Timing.Terminal}
	store.busySegments = append(store.busySegments, segment)
	store.totalBusy += segment.End.Sub(segment.Start)
	cutoff := store.now().Add(-observeFirstBusyWindowHorizon)
	filtered := store.busySegments[:0]
	for _, item := range store.busySegments {
		if item.End.After(cutoff) {
			filtered = append(filtered, item)
		}
	}
	store.busySegments = filtered
}

func (store *BusObservabilityStore) recordPeriodicityLocked(event PassiveClassifiedEvent, family string) {
	if store.passiveTimingQuality == "unavailable" || !event.HasRequest || event.Kind == PassiveClassifiedEventAbandonedTransaction {
		return
	}
	if event.ObservedAt.IsZero() {
		return
	}

	key := periodicityKey{
		SourceBucket: store.normalizeAddressLocked(event.Request.Source),
		TargetBucket: store.normalizeAddressLocked(event.Request.Target),
		Primary:      event.Request.Primary,
		Secondary:    event.Request.Secondary,
	}
	entry, ok := store.periodicity[key]
	if !ok {
		store.evictStalePeriodicityLocked(event.ObservedAt)
		if len(store.periodicity) >= store.cfg.ObserveFirstPeriodicityCapacity {
			if !store.evictLRUPeriodicityLocked() {
				store.periodicityOverflowTotal++
			}
		}
		entry = &BusPeriodicityEntry{
			SourceBucket: key.SourceBucket,
			TargetBucket: key.TargetBucket,
			Primary:      key.Primary,
			Secondary:    key.Secondary,
			Family:       family,
		}
		store.periodicity[key] = entry
	}

	if !entry.lastObservedAt.IsZero() && event.ObservedAt.After(entry.lastObservedAt) {
		interval := event.ObservedAt.Sub(entry.lastObservedAt)
		entry.SampleCount++
		entry.LastInterval = interval
		entry.totalInterval += interval
		if entry.MinInterval == 0 || interval < entry.MinInterval {
			entry.MinInterval = interval
		}
		if interval > entry.MaxInterval {
			entry.MaxInterval = interval
		}
		entry.MeanInterval = time.Duration(int64(entry.totalInterval) / int64(entry.SampleCount))
	}
	entry.Family = family
	entry.LastSeen = event.ObservedAt
	entry.lastObservedAt = event.ObservedAt
}

func (store *BusObservabilityStore) exportedPeriodicityEntryLocked(entry *BusPeriodicityEntry) BusPeriodicityEntry {
	item := *entry
	if item.SampleCount < observeFirstPeriodicitySamples || store.passive.state != "available" {
		item.State = "warming_up"
	} else {
		item.State = "available"
	}
	return item
}

func (store *BusObservabilityStore) incrementFrameLocked(key frameSeriesKey) {
	if _, ok := store.frames[key]; ok {
		store.frames[key]++
		return
	}
	totalSeries := len(store.frames) + len(store.errors) + len(store.frameBytes)
	if len(store.frames) >= observeFirstFramesHardCap || totalSeries >= store.cfg.ObserveFirstSeriesBudget {
		store.seriesBudgetOverflowTotal++
	}
	store.frames[key] = 1
}

func (store *BusObservabilityStore) incrementErrorLocked(key errorSeriesKey) {
	if _, ok := store.errors[key]; ok {
		store.errors[key]++
		return
	}
	totalSeries := len(store.frames) + len(store.errors) + len(store.frameBytes)
	if len(store.errors) >= observeFirstErrorsHardCap || totalSeries >= store.cfg.ObserveFirstSeriesBudget {
		store.seriesBudgetOverflowTotal++
	}
	store.errors[key]++
}

func (store *BusObservabilityStore) pushRecentLocked(record BusMessageRecord) {
	if len(store.recent) == 0 {
		return
	}
	if store.recentLen == len(store.recent) {
		store.recent[store.recentStart] = record
		store.recentStart = (store.recentStart + 1) % len(store.recent)
		return
	}
	idx := (store.recentStart + store.recentLen) % len(store.recent)
	store.recent[idx] = record
	store.recentLen++
}

func (store *BusObservabilityStore) normalizeAddressLocked(address byte) string {
	if address == protocol.AddressBroadcast {
		return "0xfe"
	}
	if value, ok := store.addressBuckets[address]; ok {
		return value
	}
	// No address cap — eBUS address space is protocol-bounded (max 25 initiator-capable,
	// max 256 total). Real buses have <10 participants. Every address gets its own bucket.
	value := fmt.Sprintf("0x%02x", address)
	store.addressBuckets[address] = value
	store.addressOrder = append(store.addressOrder, address)
	return value
}

func (store *BusObservabilityStore) localAddressSnapshotLocked() LocalAddressSnapshot {
	if store.cfg.LocalAddressSnapshotter == nil {
		return LocalAddressSnapshot{}
	}
	return store.cfg.LocalAddressSnapshotter.LocalAddressSnapshot()
}

func (store *BusObservabilityStore) evictStalePeriodicityLocked(now time.Time) {
	cutoff := now.Add(-store.cfg.ObserveFirstPeriodicityStaleTTL)
	mutated := false
	for key, entry := range store.periodicity {
		if entry.LastSeen.Before(cutoff) {
			delete(store.periodicity, key)
			mutated = true
		}
	}
	if mutated {
		store.touchLocked(now)
	}
}

func (store *BusObservabilityStore) evictLRUPeriodicityLocked() bool {
	var (
		oldestKey periodicityKey
		oldestAt  time.Time
		found     bool
	)
	for key, entry := range store.periodicity {
		if !found || entry.LastSeen.Before(oldestAt) {
			oldestKey = key
			oldestAt = entry.LastSeen
			found = true
		}
	}
	if !found {
		return false
	}
	delete(store.periodicity, oldestKey)
	store.periodicityOverflowTotal++
	return true
}

func (store *BusObservabilityStore) reconstructorSnapshotLocked() PassiveReconstructorSnapshot {
	if store.reconstructor == nil {
		return PassiveReconstructorSnapshot{}
	}
	return store.reconstructor.Snapshot()
}

func (store *BusObservabilityStore) refreshPassiveStateLocked(now time.Time, tapStatus PassiveTapStatus) {
	if store.passive.state == "" {
		store.passive.state = "unavailable"
		store.passive.processStartedAt = now
		store.touchLocked(now)
	}
	if !store.cfg.BroadcastListen {
		stateChanged := store.passive.state != "unavailable"
		store.setPassiveStateLocked(now, "unavailable")
		metadataChanged := false
		if store.passive.unavailableReason != "capability_withdrawn" {
			store.passive.unavailableReason = "capability_withdrawn"
			metadataChanged = true
		}
		if !store.passive.startupWindowClosed {
			store.passive.startupWindowClosed = true
			metadataChanged = true
		}
		if metadataChanged && !stateChanged {
			store.touchLocked(now)
		}
		return
	}
	if reason := PassiveTransportUnavailableReason(store.cfg); reason != "" {
		stateChanged := store.passive.state != "unavailable"
		store.setPassiveStateLocked(now, "unavailable")
		metadataChanged := false
		if store.passive.unavailableReason != reason {
			store.passive.unavailableReason = reason
			metadataChanged = true
		}
		if !store.passive.startupWindowClosed {
			store.passive.startupWindowClosed = true
			metadataChanged = true
		}
		if metadataChanged && !stateChanged {
			store.touchLocked(now)
		}
		return
	}
	if !store.passive.startupWindowClosed && !now.Before(store.passive.processStartedAt.Add(store.cfg.ObserveFirstWarmupOuterWindow)) {
		if store.passive.state == "warming_up" && store.passive.fallbackHealthy {
			store.setPassiveStateLocked(now, "available")
			store.passive.lastCompletionMode = "fallback_path"
			store.passive.probeOutcomes["confirmed"]++
		} else if store.passive.state != "available" {
			store.setPassiveStateLocked(now, "unavailable")
			store.passive.unavailableReason = "startup_timeout"
			store.passive.probeOutcomes["timed_out"]++
			store.touchLocked(now)
		}
		store.passive.startupWindowClosed = true
	}
	if store.passive.state == "warming_up" && !store.passive.sessionDeadline.IsZero() && !now.Before(store.passive.sessionDeadline) {
		if store.passive.fallbackHealthy {
			store.setPassiveStateLocked(now, "available")
			store.passive.lastCompletionMode = "fallback_path"
			store.passive.probeOutcomes["confirmed"]++
		} else {
			store.setPassiveStateLocked(now, "unavailable")
			if store.passive.unavailableReason == "" {
				store.passive.unavailableReason = "reconnect_timeout"
			}
			store.passive.probeOutcomes["timed_out"]++
			store.touchLocked(now)
		}
	}
	if tapStatus.EndpointState == PassiveEndpointStateUnsupportedOrMisconfigured {
		stateChanged := store.passive.state != "unavailable"
		store.setPassiveStateLocked(now, "unavailable")
		if store.passive.unavailableReason != "unsupported_or_misconfigured" {
			store.passive.unavailableReason = "unsupported_or_misconfigured"
			if !stateChanged {
				store.touchLocked(now)
			}
		}
	}
	store.promotePassiveIfReadyLocked(now, tapStatus)
}

func (store *BusObservabilityStore) promotePassiveIfReadyLocked(now time.Time, tapStatus PassiveTapStatus) {
	if store.passive.state != "warming_up" {
		return
	}
	// requiredTransactions == 0 means warmup is disabled (adapter-direct
	// mode) — promote immediately without waiting for transactions.
	if store.passive.requiredTransactions == 0 {
		store.setPassiveStateLocked(now, "available")
		store.passive.lastCompletionMode = "warmup_disabled"
		store.passive.unavailableReason = ""
		store.passive.probeOutcomes["confirmed"]++
		store.passive.startupWindowClosed = true
		return
	}
	if store.passive.connectedWindow > 0 && now.Before(store.passive.sessionStartedAt.Add(store.passive.connectedWindow)) && store.passive.settlingDeadline.IsZero() {
		return
	}
	if !store.passive.settlingDeadline.IsZero() && now.Before(store.passive.settlingDeadline) {
		return
	}
	if store.passive.completedTransactions < store.passive.requiredTransactions {
		return
	}
	if tapStatus.ConnectCount == 0 && !store.passive.fallbackHealthy {
		return
	}
	store.setPassiveStateLocked(now, "available")
	store.passive.lastCompletionMode = "thresholds_met"
	store.passive.unavailableReason = ""
	store.passive.probeOutcomes["confirmed"]++
	store.passive.startupWindowClosed = true
}

func (store *BusObservabilityStore) passiveStartWarmupLocked(observedAt time.Time, postReset bool) {
	store.passive.probeAttemptsTotal++
	store.passive.sessionStartedAt = observedAt
	store.passive.completedTransactions = 0
	store.passive.terminalEvents = 0
	store.passive.fallbackHealthy = false
	store.passive.unavailableReason = ""
	if snapshot := store.reconstructorSnapshotLocked(); snapshot.TapStatus.ObservedSymbolCount > 0 {
		store.passive.symbolBaseline = snapshot.TapStatus.ObservedSymbolCount
	}
	if postReset {
		store.passive.connectedWindow = store.cfg.ObserveFirstWarmupPostResetWindow
		store.passive.requiredTransactions = store.cfg.ObserveFirstWarmupPostResetTransactions
		store.passive.settlingDeadline = observedAt.Add(store.cfg.ObserveFirstWarmupPostResetWindow)
	} else {
		store.passive.connectedWindow = store.cfg.ObserveFirstWarmupConnectedWindow
		store.passive.requiredTransactions = store.cfg.ObserveFirstWarmupCompletedTransactions
		store.passive.settlingDeadline = time.Time{}
	}
	if !store.passive.startupWindowClosed {
		store.passive.sessionDeadline = store.passive.processStartedAt.Add(store.cfg.ObserveFirstWarmupOuterWindow)
	} else {
		store.passive.sessionDeadline = observedAt.Add(store.cfg.ObserveFirstWarmupOuterWindow)
	}
	store.setPassiveStateLocked(observedAt, "warming_up")
	store.touchLocked(observedAt)
}

func (store *BusObservabilityStore) passiveNoteTimeoutLocked(at time.Time, reason string) {
	store.setPassiveStateLocked(at, "unavailable")
	store.passive.unavailableReason = reason
	store.passive.completedTransactions = 0
	store.passive.requiredTransactions = 0
	store.passive.settlingDeadline = time.Time{}
	store.touchLocked(at)
}

func (store *BusObservabilityStore) setPassiveStateLocked(at time.Time, next string) {
	if store.passive.state == next {
		return
	}
	key := store.passive.state + "->" + next
	store.passive.transitions[key]++
	store.passive.state = next
	if next != "warming_up" {
		store.passive.connectedWindow = 0
		store.passive.requiredTransactions = 0
		store.passive.completedTransactions = 0
		store.passive.terminalEvents = 0
		store.passive.settlingDeadline = time.Time{}
	}
	store.touchLocked(at)
}

func (store *BusObservabilityStore) touchLocked(at time.Time) {
	if store == nil || at.IsZero() {
		return
	}
	at = at.UTC()
	if store.lastUpdatedAt.IsZero() || at.After(store.lastUpdatedAt) {
		store.lastUpdatedAt = at
	}
}

func classifyFamily(frame protocol.Frame) string {
	return fmt.Sprintf("%02X%02X", frame.Primary, frame.Secondary)
}

func (store *BusObservabilityStore) pushSpecimenLocked(family string, event PassiveClassifiedEvent, frameType, outcome string, now time.Time) {
	store.specimens.Insert(specimens.Input{
		Family: family, Source: event.Request.Source, Target: event.Request.Target,
		FrameType: frameType, RequestData: event.Request.Data, ResponseData: event.Response.Data,
		RequestLen: frameWireLen(event.Request), ResponseLen: responseWireLen(event.Response),
		Outcome: outcome, HasResponse: event.HasResponse, ObservedAt: now,
	})
}

func classifyActiveFrameType(frame protocol.Frame, local LocalAddressSnapshot) string {
	if frame.Type() == protocol.FrameTypeInitiatorInitiator && local.Known && frame.Target == local.Address {
		return "local_participant_inbound"
	}
	return classifyFrameType(frame.Type())
}

func classifyPassiveFrameType(event PassiveClassifiedEvent, local LocalAddressSnapshot) string {
	if event.Kind == PassiveClassifiedEventAbandonedTransaction {
		return "abandoned_partial"
	}
	if event.Request.Type() == protocol.FrameTypeInitiatorInitiator && local.Known && event.Request.Target == local.Address {
		return "local_participant_inbound"
	}
	return classifyFrameType(event.Request.Type())
}

func classifyFrameType(frameType protocol.FrameType) string {
	switch frameType {
	case protocol.FrameTypeBroadcast:
		return "broadcast"
	case protocol.FrameTypeInitiatorInitiator:
		return "initiator_initiator"
	case protocol.FrameTypeInitiatorTarget:
		return "initiator_target"
	default:
		return "abandoned_partial"
	}
}

func classifyActiveError(event protocol.BusEvent) (string, string) {
	switch event.Kind {
	case protocol.BusEventTimeout:
		return "timeout", "terminal"
	case protocol.BusEventNACK:
		return "nack", "ack"
	case protocol.BusEventCRCMismatch:
		return "crc_mismatch", "response"
	case protocol.BusEventEchoMismatch:
		return "echo_mismatch", "request"
	default:
		return "", ""
	}
}

// echoMismatchReemitWindow bounds how long after an echo_mismatch event
// with an observed byte a byte-less one is read as its outcome re-emit.
const echoMismatchReemitWindow = 250 * time.Millisecond

const (
	echoMismatchSubclassByteUnknown = "byte_unknown"
	echoMismatchSubclassEscapePair  = "escape_pair_verify"
)

// echoMismatchByteObserved reports whether the event carries the byte
// that was read in place of the expected echo. The protocol layer sets
// ByteKnown only when Byte holds a byte observed on the wire, so a real
// 0x00 stays post_grant_ack and an event without an observed byte (such
// as the outcome re-emit) is byte-less whatever its Byte value.
func echoMismatchByteObserved(event protocol.BusEvent) bool {
	return event.ByteKnown
}

// attributeEchoMismatchLocked decides whether an echo_mismatch event is a
// new observation and which subclass it belongs to.
func (store *BusObservabilityStore) attributeEchoMismatchLocked(event protocol.BusEvent, escapePairTotal uint64, escapePairKnown bool) (bool, string) {
	now := store.now()
	if echoMismatchByteObserved(event) {
		store.armEchoMismatchReemitLocked(event, now)
		return true, classifyEchoMismatchSubclass(event.Byte, event.EchoWasEscaped)
	}
	if escapePairTotal > store.escapePairAttributed {
		store.escapePairAttributed++
		store.lastByteEchoMismatchAt = time.Time{}
		return true, echoMismatchSubclassEscapePair
	}
	if !store.lastByteEchoMismatchAt.IsZero() && now.Sub(store.lastByteEchoMismatchAt) <= echoMismatchReemitWindow &&
		(!event.HasRequest || !store.lastEchoMismatchHasRequest || framesEqual(event.Request, store.lastEchoMismatchRequest)) {
		store.lastByteEchoMismatchAt = time.Time{}
		return false, ""
	}
	// Counted as unknown: its own outcome re-emit may follow.
	store.armEchoMismatchReemitLocked(event, now)
	return true, echoMismatchSubclassByteUnknown
}

func (store *BusObservabilityStore) armEchoMismatchReemitLocked(event protocol.BusEvent, now time.Time) {
	store.lastByteEchoMismatchAt = now
	store.lastEchoMismatchRequest = event.Request
	store.lastEchoMismatchHasRequest = event.HasRequest
}

func framesEqual(a, b protocol.Frame) bool {
	return a.Source == b.Source && a.Target == b.Target && a.Primary == b.Primary &&
		a.Secondary == b.Secondary && a.FrameType == b.FrameType && bytes.Equal(a.Data, b.Data)
}

// syncEscapePairGenerationLocked drops the attribution count when the
// failure counts come from a different driver generation, so a replacement
// whose first failure reports the same total as its predecessor's last one
// is still recognised as new. A strict decrease within one generation is
// still read as a counter reset. Only a real provider snapshot can show
// either.
func (store *BusObservabilityStore) syncEscapePairGenerationLocked(total, generation uint64) {
	if generation != store.escapePairGeneration {
		store.escapePairGeneration = generation
		store.escapePairAttributed = 0
		return
	}
	if total < store.escapePairAttributed {
		store.escapePairAttributed = 0
	}
}

// SetEscapePairFailureProvider registers the source of the mux's lifetime
// escape-pair verification failure counts (lead, suffix). Nil is a no-op.
func (store *BusObservabilityStore) SetEscapePairFailureProvider(provider func() (lead, suffix uint64)) {
	if provider == nil {
		return
	}
	store.SetEscapePairFailureGenerationProvider(func() (uint64, uint64, uint64) {
		lead, suffix := provider()
		return lead, suffix, 0
	})
}

// SetEscapePairFailureGenerationProvider registers the source of the
// current driver generation's escape-pair failure counts (lead, suffix)
// together with an identifier that changes whenever the generation does.
func (store *BusObservabilityStore) SetEscapePairFailureGenerationProvider(provider func() (lead, suffix, generation uint64)) {
	if store == nil {
		return
	}
	store.mu.Lock()
	store.escapePairFailureProvider = provider
	store.mu.Unlock()
}

// classifyEchoMismatchSubclass labels the observed byte at the echo position.
// For SYN, the escape flag distinguishes a wire SYN from a payload byte.
func classifyEchoMismatchSubclass(readByte byte, echoWasEscaped bool) string {
	switch readByte {
	case protocol.SymbolSyn:
		if echoWasEscaped {
			return "pre_echo_syn_escaped_data"
		}
		return "pre_echo_syn_raw"
	case protocol.SymbolEscape:
		return "post_grant_reserved"
	case protocol.SymbolAck:
		return "post_grant_ack"
	case protocol.SymbolNack:
		return "post_grant_nack"
	}
	switch protocol.AddressClassOf(readByte) {
	case protocol.AddressClassMaster:
		return "post_grant_collision_initiator"
	case protocol.AddressClassSlave:
		return "post_grant_collision_target"
	case protocol.AddressClassBroadcast:
		// Broadcast is destined for all; reading one in echo
		// position means another initiator was emitting a broadcast
		// frame during our TX. Same class as the target case
		// (someone else was on the wire mid-frame).
		return "post_grant_collision_target"
	}
	return "bit_flip"
}

func classifyPassiveAbandon(reason PassiveAbandonReason) (string, string) {
	switch reason {
	case PassiveAbandonReasonNACK:
		return "nack", "ack"
	case PassiveAbandonReasonCRCMismatch:
		return "crc_mismatch", "response"
	case PassiveAbandonReasonTransportReset:
		return "transport_reset", "terminal"
	case PassiveAbandonReasonDecodeFault:
		return "decode_fault", "request"
	case PassiveAbandonReasonNoResponse, PassiveAbandonReasonNoProgress, PassiveAbandonReasonDisconnected, PassiveAbandonReasonShutdown:
		return "timeout", "terminal"
	case PassiveAbandonReasonCorruptedRequest, PassiveAbandonReasonCorruptedTarget,
		PassiveAbandonReasonUnexpectedSYN, PassiveAbandonReasonUnexpectedSymbol,
		PassiveAbandonReasonScanTimeout, PassiveAbandonReasonScanCollision,
		PassiveAbandonReasonArbitrationFragment, PassiveAbandonReasonSelfEcho,
		PassiveAbandonReasonAmbiguousRetransmit,
		PassiveAbandonReasonInvalidQQ, PassiveAbandonReasonInvalidZZ,
		PassiveAbandonReasonInvalidNNMaster, PassiveAbandonReasonInvalidNNSlave,
		PassiveAbandonReasonBufferOverflow:
		// Bus contention artifacts: CRC failures, arbitration noise, and
		// reconstructor desync are expected on a shared-bus passive tap.
		// The CRC check correctly identifies invalid frames — that is not
		// a software error, it is the bus operating as designed.
		return "", ""
	default:
		return "abandoned", "terminal"
	}
}

func passiveDiscontinuityClass(reason PassiveDiscontinuityReason) string {
	switch reason {
	case PassiveDiscontinuityTransportReset:
		return "transport_reset"
	case PassiveDiscontinuityDecodeFault:
		return "decode_fault"
	default:
		return ""
	}
}

func timingQualityForActive(cfg Config) string {
	if canonicalTransportProtocol(cfg.TransportConfig.Protocol) == TransportEbusdTCP {
		return "unavailable"
	}
	return "estimated"
}

func timingQualityForPassive(cfg Config) string {
	if !PassiveTransportSupported(cfg) || !cfg.BroadcastListen {
		return "unavailable"
	}
	return "estimated"
}

func frameWireLen(frame protocol.Frame) int {
	return 6 + len(frame.Data)
}

func responseWireLen(frame protocol.Frame) int {
	return 2 + len(frame.Data)
}

func responseLen(event protocol.BusEvent) int {
	if !event.HasResponse {
		return 0
	}
	return responseWireLen(event.Response)
}

func passiveResponseLen(event PassiveClassifiedEvent) int {
	if !event.HasResponse {
		return 0
	}
	return responseWireLen(event.Response)
}

func float64Frame(value int) uint64 {
	if value <= 0 {
		return 0
	}
	return uint64(value)
}

func passiveElapsedSeconds(state passiveWarmupRuntime, now time.Time) float64 {
	if state.sessionStartedAt.IsZero() || state.state != "warming_up" {
		return 0
	}
	return now.Sub(state.sessionStartedAt).Seconds()
}

func passiveBlockerReason(state passiveWarmupRuntime, now time.Time) string {
	if state.state != "warming_up" {
		return ""
	}
	if !state.settlingDeadline.IsZero() && now.Before(state.settlingDeadline) {
		return "post_reset_settling"
	}
	if state.completedTransactions < state.requiredTransactions {
		return "completed_transactions"
	}
	if !state.fallbackHealthy {
		return "healthy_symbol_ingress"
	}
	if state.connectedWindow > 0 && now.Before(state.sessionStartedAt.Add(state.connectedWindow)) {
		return "connected_observation_window"
	}
	return "startup_outer_window"
}

func windowBusyDuration(segments []busySegment, now time.Time, window time.Duration) time.Duration {
	if window <= 0 {
		return 0
	}
	cutoff := now.Add(-window)
	var total time.Duration
	for _, segment := range segments {
		start := segment.Start
		if start.Before(cutoff) {
			start = cutoff
		}
		end := segment.End
		if end.After(now) {
			end = now
		}
		if end.After(start) {
			total += end.Sub(start)
		}
	}
	return total
}

func parseBusyWindow(value string) time.Duration {
	switch value {
	case "1m":
		return time.Minute
	case "5m":
		return 5 * time.Minute
	case "15m":
		return 15 * time.Minute
	case "1h":
		return time.Hour
	default:
		return 0
	}
}

func clippedRatio(total time.Duration, window time.Duration) float64 {
	if window <= 0 {
		return 0
	}
	ratio := total.Seconds() / window.Seconds()
	if ratio < 0 {
		return 0
	}
	if ratio > 1 {
		return 1
	}
	return ratio
}

func readDedupDegradedState() float64 {
	value := strings.Trim(observeFirstDedupState.String(), "\"")
	if value == "degraded" {
		return 1
	}
	return 0
}
