package engine

import (
	"reflect"
	"slices"

	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
)

type busObservabilityTestEvidence struct {
	request  protocol.Frame
	response protocol.Frame
	strong   bool
}

type busObservabilityTestCollaborator struct {
	EngineCollaborator
	implemented []string
	evidence    []busObservabilityTestEvidence
}

func (collaborator busObservabilityTestCollaborator) IsImplementedFamily(family string) bool {
	return slices.Contains(collaborator.implemented, family)
}

func (collaborator busObservabilityTestCollaborator) IsStrongDiscoveryEvidence(request, response protocol.Frame) bool {
	for _, evidence := range collaborator.evidence {
		if reflect.DeepEqual(request, evidence.request) && reflect.DeepEqual(response, evidence.response) {
			return evidence.strong
		}
	}
	return false
}
