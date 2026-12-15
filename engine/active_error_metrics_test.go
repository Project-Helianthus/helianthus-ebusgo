package engine

import (
	"fmt"
	"maps"
	"strings"
	"testing"

	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
)

var activeErrorMetricCases = []struct {
	kind   protocol.BusEventKind
	labels string
}{
	{protocol.BusEventTimeout, `class="timeout",phase="terminal",scope="active"`},
	{protocol.BusEventNACK, `class="nack",phase="ack",scope="active"`},
	{protocol.BusEventCRCMismatch, `class="crc_mismatch",phase="response",scope="active"`},
	{protocol.BusEventEchoMismatch, `class="echo_mismatch",phase="request",scope="active"`},
}

// activeErrorExpositionShape compares series identities and metric metadata,
// ignoring sample values.
func activeErrorExpositionShape(t *testing.T, output string) map[string]bool {
	t.Helper()
	shape := make(map[string]bool)
	for _, line := range strings.Split(output, "\n") {
		if line == "" {
			continue
		}
		key := line
		if !strings.HasPrefix(line, "#") {
			index := strings.LastIndexByte(line, ' ')
			if index < 0 {
				t.Fatal("exposition contains a sample without a value")
			}
			key = line[:index]
		}
		if shape[key] {
			t.Fatal("exposition contains a duplicate entry")
		}
		shape[key] = true
	}
	return shape
}

func TestActiveErrorMetricsRemainBoundedWithoutRequest(t *testing.T) {
	store := NewBusObservabilityStore(DefaultConfig())
	t.Cleanup(func() { _ = store.Close() })

	var baseline map[string]bool
	for i := 0; i < 512; i++ {
		for _, item := range activeErrorMetricCases {
			if err := store.OnBusEvent(protocol.BusEvent{
				Kind: item.kind, Initiator: byte(i),
			}); err != nil {
				t.Fatalf("record synthetic error: %v", err)
			}
		}
		output := "\n" + store.RenderPrometheus()
		shape := activeErrorExpositionShape(t, output)
		if i == 0 {
			baseline = shape
			if !shape["# HELP ebus_errors_total Bounded observe-first error counters."] ||
				strings.Count(output, "\n# HELP ebus_errors_total ") != 1 ||
				!shape["# TYPE ebus_errors_total counter"] ||
				strings.Count(output, "\n# TYPE ebus_errors_total ") != 1 {
				t.Fatal("expected one HELP line and one counter TYPE line for ebus_errors_total")
			}
		} else if !maps.Equal(shape, baseline) {
			t.Fatalf("input %d changed metric names, label sets, series count, or HELP/TYPE text", i)
		}
		for _, item := range activeErrorMetricCases {
			want := fmt.Sprintf("\nebus_errors_total{%s} %d\n", item.labels, i+1)
			if !strings.Contains(output, want) {
				t.Fatalf("missing cumulative error sample %q", want)
			}
		}
		count := strings.Count(output, "\nebus_errors_total{") + strings.Count(output, "\nebus_errors_total ")
		if count != len(activeErrorMetricCases) {
			t.Fatalf("error series count = %d; want %d fixed tuples", count, len(activeErrorMetricCases))
		}
	}
}

func TestActiveErrorAndEchoSubclassMetricsRemainBoundedAcrossRequests(t *testing.T) {
	store := NewBusObservabilityStore(DefaultConfig())
	t.Cleanup(func() { _ = store.Close() })

	// Expected rendered subclasses and their multiplicities per sweep.
	subclasses := []struct {
		name     string
		perSweep int
	}{
		{"pre_echo_syn_raw", 1},
		{"pre_echo_syn_escaped_data", 1},
		{"post_grant_collision_initiator", 1},
		{"post_grant_collision_target", 2},
		{"post_grant_ack", 1},
		{"post_grant_nack", 1},
		{"post_grant_reserved", 1},
	}
	echoes := []struct {
		value   byte
		escaped bool
	}{
		{protocol.SymbolSyn, false}, {protocol.SymbolSyn, true},
		{0xF1, false}, {0x15, false}, {protocol.AddressBroadcast, false},
		{protocol.SymbolAck, false}, {protocol.SymbolNack, false},
		{protocol.SymbolEscape, false},
	}
	const syntheticRequestMarker = "K02_SYNTHETIC_SECRET"
	wantSeries := len(activeErrorMetricCases) + len(subclasses)
	var baseline map[string]bool
	for i := 0; i < 512; i++ {
		identity := fmt.Sprintf("%s_request_%d", syntheticRequestMarker, i)
		request := protocol.Frame{
			Source: byte(i), Target: byte(i + 1),
			Primary: byte(i + 2), Secondary: byte(i + 3), Data: []byte(identity),
		}
		// Sweep all echo values independently of the request identity.
		for _, echo := range echoes {
			for _, item := range activeErrorMetricCases {
				if err := store.OnBusEvent(protocol.BusEvent{
					Kind: item.kind, Byte: echo.value, ByteKnown: true, EchoWasEscaped: echo.escaped,
					Initiator: byte(i), Request: request, HasRequest: i%2 == 0,
				}); err != nil {
					t.Fatalf("record synthetic event: %v", err)
				}
			}
		}

		output := "\n" + store.RenderPrometheus()
		if strings.Contains(output, syntheticRequestMarker) {
			t.Fatalf("input %d exposed the synthetic request marker", i)
		}
		shape := make(map[string]bool)
		for key := range activeErrorExpositionShape(t, output) {
			name, _, _ := strings.Cut(key, "{")
			if name == "ebus_errors_total" || name == "ebus_active_echo_mismatch_subclass_total" {
				shape[key] = true
			}
		}
		if len(shape) != wantSeries {
			t.Fatalf("input %d: want %d error and %d subclass series, got %d total",
				i, len(activeErrorMetricCases), len(subclasses), len(shape))
		}
		if i == 0 {
			baseline = shape
		} else if !maps.Equal(shape, baseline) {
			t.Fatalf("input %d changed bounded public label tuples", i)
		}
		for _, item := range activeErrorMetricCases {
			want := fmt.Sprintf("\nebus_errors_total{%s} %d\n", item.labels, (i+1)*len(echoes))
			if !strings.Contains(output, want) {
				t.Fatalf("missing cumulative error sample %q", want)
			}
		}
		for _, subclass := range subclasses {
			want := fmt.Sprintf("\nebus_active_echo_mismatch_subclass_total{subclass=%q} %d\n",
				subclass.name, (i+1)*subclass.perSweep)
			if !strings.Contains(output, want) {
				t.Fatalf("missing emitted subclass sample %q", want)
			}
		}
	}
}
