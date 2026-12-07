package engine

import (
	"reflect"
	"slices"
	"testing"

	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
)

type busObservationStub struct {
	donorCollaborator
	strong      func(request, response protocol.Frame) bool
	implemented func(family string) bool
}

func (stub busObservationStub) IsStrongDiscoveryEvidence(request, response protocol.Frame) bool {
	return stub.strong(request, response)
}

func (stub busObservationStub) IsImplementedFamily(family string) bool {
	return stub.implemented(family)
}

func TestBusObservationCollaboratorNeutralFallback(t *testing.T) {
	for _, tc := range []struct {
		name string
		cfg  Config
	}{
		{name: "nil"},
		{name: "existing collaborator", cfg: Config{Collaborator: donorCollaborator{}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if strongDiscoveryEvidence(tc.cfg.Collaborator, protocol.Frame{}, protocol.Frame{}) {
				t.Fatal("strongDiscoveryEvidence returned true without an observation collaborator")
			}
			if implementedFamily(tc.cfg.Collaborator, "synthetic-family") {
				t.Fatal("implementedFamily returned true without an observation collaborator")
			}
		})
	}
}

func TestBusObservationCollaboratorDelegates(t *testing.T) {
	// Give each field a nonzero value distinct from its counterpart in the
	// other frame. A dropped or substituted field, including FrameType or Data,
	// then changes the frame seen by the collaborator.
	wantRequest := protocol.Frame{
		Source: 0x10, Target: 0x21, Primary: 0x42, Secondary: 0x53,
		Data: []byte{0x64, 0x75}, FrameType: protocol.FrameTypeInitiatorTarget,
	}
	wantResponse := protocol.Frame{
		Source: 0x21, Target: 0x10, Primary: 0x86, Secondary: 0x97,
		Data: []byte{0x01, 0x02, 0x03}, FrameType: protocol.FrameTypeInitiatorInitiator,
	}
	const family = "synthetic-family"

	for _, tc := range []struct {
		name                string
		strong, implemented bool
	}{
		{name: "strong evidence", strong: true},
		{name: "implemented family", implemented: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request, response := wantRequest, wantResponse
			request.Data, response.Data = slices.Clone(wantRequest.Data), slices.Clone(wantResponse.Data)
			var strongCalls, familyCalls int
			cfg := Config{Collaborator: busObservationStub{
				strong: func(request, response protocol.Frame) bool {
					strongCalls++
					if !reflect.DeepEqual(request, wantRequest) || !reflect.DeepEqual(response, wantResponse) {
						t.Fatalf("collaborator received request %+v and response %+v, want %+v and %+v", request, response, wantRequest, wantResponse)
					}
					return tc.strong
				},
				implemented: func(got string) bool {
					familyCalls++
					if got != family {
						t.Fatalf("collaborator received family %q, want %q", got, family)
					}
					return tc.implemented
				},
			}}
			if got := strongDiscoveryEvidence(cfg.Collaborator, request, response); got != tc.strong {
				t.Errorf("strongDiscoveryEvidence = %t, want %t", got, tc.strong)
			}
			if got := implementedFamily(cfg.Collaborator, family); got != tc.implemented {
				t.Errorf("implementedFamily = %t, want %t", got, tc.implemented)
			}
			if strongCalls != 1 || familyCalls != 1 {
				t.Errorf("collaborator calls = %d strong and %d family, want one each", strongCalls, familyCalls)
			}
			if !reflect.DeepEqual(request, wantRequest) || !reflect.DeepEqual(response, wantResponse) {
				t.Fatal("observation helpers changed the input frames")
			}
		})
	}
}
