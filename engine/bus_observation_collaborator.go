package engine

import "github.com/Project-Helianthus/helianthus-ebusgo/protocol"

// BusObservationCollaborator optionally supplies a driver's passive discovery
// and traffic-family decisions. The observation store will call these methods
// while holding its lock, so they must be pure and must not call back into the
// store.
type BusObservationCollaborator interface {
	IsStrongDiscoveryEvidence(request, response protocol.Frame) bool
	IsImplementedFamily(family string) bool
}

func strongDiscoveryEvidence(collaborator EngineCollaborator, request, response protocol.Frame) bool {
	observation, ok := collaborator.(BusObservationCollaborator)
	return ok && observation.IsStrongDiscoveryEvidence(request, response)
}

func implementedFamily(collaborator EngineCollaborator, family string) bool {
	observation, ok := collaborator.(BusObservationCollaborator)
	return ok && observation.IsImplementedFamily(family)
}
