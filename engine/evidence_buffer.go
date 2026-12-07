package engine

import "github.com/Project-Helianthus/helianthus-ebusgo/engine/evidence/discovery"

// EvidenceStrength classifies an observation's contribution to discovery candidacy.
type EvidenceStrength = discovery.EvidenceStrength

const (
	EvidencePresenceOnly = discovery.EvidencePresenceOnly
	EvidenceWeak         = discovery.EvidenceWeak
	EvidenceStrong       = discovery.EvidenceStrong
)

// EvidenceRecord is a single observation for a bus address.
type EvidenceRecord = discovery.EvidenceRecord

// EvidenceBuffer delegates bounded discovery evidence storage to its eBUS owner.
type EvidenceBuffer = discovery.EvidenceBuffer

// ValidateBaselineTopologySeed validates the configured responder addresses.
func ValidateBaselineTopologySeed(seed []byte) error {
	return discovery.ValidateBaselineTopologySeed(seed)
}

func NewEvidenceBuffer(maxEntries int, baseline []byte) (*EvidenceBuffer, error) {
	return discovery.NewEvidenceBuffer(maxEntries, baseline)
}
