package discovery

import (
	"fmt"
	"sort"
	"sync"
	"time"
)

// EvidenceStrength classifies an observation's contribution weight toward
// promoting a suspect to a confirmed-identity candidate.
type EvidenceStrength uint8

const (
	// EvidencePresenceOnly records that an address was observed on the bus
	// without contributing to promotion, for example a sign-of-life broadcast
	// that contributes presence without making its source a discovery candidate.
	EvidencePresenceOnly EvidenceStrength = iota + 1
	// EvidenceWeak counts toward promotion (>=2 weak observations promote).
	// This includes request-target traffic without a reply classified as strong
	// evidence by the collaborator.
	EvidenceWeak
	// EvidenceStrong promotes on a single observation. A reply is strong evidence
	// when the collaborator recognizes it as evidence of the driver's protocol.
	EvidenceStrong
)

// EvidenceRecord is a single observation for a bus address.
type EvidenceRecord struct {
	Address  byte
	Strength EvidenceStrength
	Observed time.Time
	Kind     string
}

// ValidateBaselineTopologySeed checks the config-provided seed against the
// responder-address range.
func ValidateBaselineTopologySeed(seed []byte) error {
	for _, addr := range seed {
		if addr < 0x03 || addr >= 0xFE {
			return fmt.Errorf("evidence: baseline seed 0x%02X out of responder range [0x03, 0xFE]", addr)
		}
		if addr == 0xAA {
			return fmt.Errorf("evidence: baseline seed must not include SYN (0xAA)")
		}
	}
	return nil
}

// EvidenceBuffer is a bounded, LRU-with-baseline-protection buffer of
// per-address observations. Its max capacity is max_entries=128 (per AD05).
// When the buffer is full and a new non-baseline address is observed, the
// oldest non-baseline entry is evicted. Baseline addresses are NEVER
// evicted — they may update in place but never leave the buffer.
type EvidenceBuffer struct {
	mu         sync.Mutex
	maxEntries int
	baseline   map[byte]struct{}
	entries    map[byte]*addressState
	tick       uint64
}

type addressState struct {
	address      byte
	observations int
	strongObs    int
	lastObserved time.Time
	touchedAt    uint64
	promoted     bool
}

func NewEvidenceBuffer(maxEntries int, baseline []byte) (*EvidenceBuffer, error) {
	if err := ValidateBaselineTopologySeed(baseline); err != nil {
		return nil, err
	}
	if maxEntries < 32 || maxEntries > 1024 {
		return nil, fmt.Errorf("evidence: max_entries=%d out of range [32, 1024]", maxEntries)
	}
	buf := &EvidenceBuffer{
		maxEntries: maxEntries,
		baseline:   make(map[byte]struct{}, len(baseline)),
		entries:    make(map[byte]*addressState, maxEntries),
	}
	for _, addr := range baseline {
		buf.baseline[addr] = struct{}{}
	}
	return buf, nil
}

// Record adds or updates evidence for an address. Returns whether the address
// crossed the promotion threshold as a result (≥2 weak/strong observations
// OR any strong observation).
//
// EvidencePresenceOnly records a touch without contributing to the
// promotion threshold (`observations` and `strongObs` are NOT
// incremented). Used to keep an address fresh in the buffer without
// promoting it (see EvidencePresenceOnly docstring).
func (b *EvidenceBuffer) Record(record EvidenceRecord) (promoted bool) {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.tick++
	state, ok := b.entries[record.Address]
	if !ok {
		if len(b.entries) >= b.maxEntries {
			b.evictOldestNonBaselineLocked()
		}
		if len(b.entries) >= b.maxEntries {
			if _, isBaseline := b.baseline[record.Address]; !isBaseline {
				return false
			}
		}
		state = &addressState{address: record.Address}
		b.entries[record.Address] = state
	}

	state.lastObserved = record.Observed
	state.touchedAt = b.tick

	if record.Strength == EvidencePresenceOnly {
		// Presence-only: refresh the touch timestamp (so the entry
		// is not LRU-evicted) but do NOT contribute to the
		// promotion threshold.
		return false
	}

	state.observations++
	if record.Strength == EvidenceStrong {
		state.strongObs++
	}

	if !state.promoted && (state.observations >= 2 || state.strongObs >= 1) {
		state.promoted = true
		return true
	}
	return false
}

// Demote clears the promoted flag for an address and resets its
// observation counters, allowing the runtime promotion pipeline to
// give up on a candidate that has repeatedly failed active
// confirmation. The address remains in the buffer (so subsequent
// fresh evidence can re-promote it after threshold) but is no longer
// returned by PromotedAddresses.
//
// Returns true iff the address was promoted before this call.
func (b *EvidenceBuffer) Demote(addr byte) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	state, ok := b.entries[addr]
	if !ok || !state.promoted {
		return false
	}
	state.promoted = false
	state.observations = 0
	state.strongObs = 0
	return true
}

func (b *EvidenceBuffer) evictOldestNonBaselineLocked() {
	var (
		victimAddr byte
		victimTick = ^uint64(0)
		found      bool
	)
	for addr, st := range b.entries {
		if _, base := b.baseline[addr]; base {
			continue
		}
		if st.touchedAt < victimTick {
			victimTick = st.touchedAt
			victimAddr = addr
			found = true
		}
	}
	if found {
		delete(b.entries, victimAddr)
	}
}

// PromotedAddresses returns the sorted set of addresses that have crossed
// the promotion threshold. Caller uses this to build the directed probe
// target list for the ebusreg ScanDirected call.
func (b *EvidenceBuffer) PromotedAddresses() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()

	out := make([]byte, 0)
	for addr, st := range b.entries {
		if st.promoted {
			out = append(out, addr)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// Len returns the current count of stored entries.
func (b *EvidenceBuffer) Len() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.entries)
}

// Contains reports whether an address is retained, including unpromoted evidence.
// It exposes neither mutable storage nor observation counters.
func Contains(b *EvidenceBuffer, addr byte) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	_, ok := b.entries[addr]
	return ok
}
