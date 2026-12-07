package engine_test

import (
	"testing"

	"github.com/Project-Helianthus/helianthus-ebusgo/engine"
)

func TestCanonicalTransportProtocol(t *testing.T) {
	for _, tc := range []struct {
		input engine.TransportProtocol
		want  engine.TransportProtocol
	}{
		{" \tEnH\n", engine.TransportENH},
		{" EnS ", engine.TransportENS},
		{" eBuSd ", engine.TransportEbusdTCP},
		{" EbUsD-TcP ", engine.TransportEbusdTCP},
		{" Unknown ", "unknown"},
		{" ", ""},
	} {
		if got := engine.CanonicalTransportProtocol(tc.input); got != tc.want {
			t.Errorf("CanonicalTransportProtocol(%q) = %q, want %q", tc.input, got, tc.want)
		}
	}
}

func TestResponderEmission(t *testing.T) {
	const tcpAddress = "host:9999"
	const serialPath = "/dev/ttyEBusExample"
	for _, tc := range []struct {
		name         string
		protocol     engine.TransportProtocol
		network      string
		address      string
		wantProtocol engine.TransportProtocol
		wantEmits    bool
	}{
		{"enh TCP", engine.TransportENH, "tcp", tcpAddress, engine.TransportENH, true},
		{"ens TCP", engine.TransportENS, "tcp", tcpAddress, engine.TransportENS, true},
		{"enh overridden by adapter-direct", engine.TransportENH, "tcp", "adapter-direct://" + tcpAddress, engine.TransportENH, false},
		{"enh overridden by adapter-direct-ens", engine.TransportENH, "tcp", "adapter-direct-ens://" + tcpAddress, engine.TransportENH, false},
		{"enh bare serial device path", engine.TransportENH, "", serialPath, engine.TransportENH, false},
		{"enh path with explicit TCP", engine.TransportENH, "tcp", serialPath, engine.TransportENH, true},
		{"ens serial endpoint", engine.TransportENS, "", "ens:" + serialPath, engine.TransportENS, false},
		{"explicit serial network", engine.TransportENH, " serial ", "/synthetic/ebus-adapter", engine.TransportENH, false},
		{"ens TCP endpoint", "", "", "ens://" + tcpAddress, "", true},
		{"ebusd overridden by enh", " eBuSd ", "tcp", "enh://" + tcpAddress, engine.TransportEbusdTCP, true},
		{"enh overridden by tcp-plain", engine.TransportENH, "tcp", "tcp-plain://" + tcpAddress, engine.TransportENH, false},
		{"enh overridden by udp-plain", engine.TransportENH, "tcp", "udp-plain://" + tcpAddress, engine.TransportENH, false},
		{"enh overridden by ebusd", engine.TransportENH, "tcp", "ebusd://" + tcpAddress, engine.TransportENH, false},
		{"enh overridden by ebusd-tcp", engine.TransportENH, "tcp", "ebusd-tcp://" + tcpAddress, engine.TransportENH, false},
		{"ebusd alias", " eBuSd ", "tcp", tcpAddress, engine.TransportEbusdTCP, false},
		{"ebusd-tcp canonical", " EbUsD-TcP ", "tcp", tcpAddress, engine.TransportEbusdTCP, false},
		{"udp-plain", engine.TransportUDPPlain, "udp", tcpAddress, engine.TransportUDPPlain, false},
		{"tcp-plain", engine.TransportTCPPlain, "tcp", tcpAddress, engine.TransportTCPPlain, false},
		{"adapter-direct", engine.TransportAdapterDirect, "tcp", tcpAddress, engine.TransportAdapterDirect, false},
		{"default enhanced protocol", "", "tcp", tcpAddress, "", true},
		{"malformed plain endpoint falls back to ens", " EnS ", "", "tcp-plain://host", engine.TransportENS, true},
		{"malformed enhanced endpoint falls back to ebusd", " eBuSd ", "", "enh://host", engine.TransportEbusdTCP, false},
		{"malformed endpoint with empty protocol", "", "", "enh://host", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := engine.TransportConfig{Protocol: tc.protocol, Network: tc.network, Address: tc.address}
			protocol, emits := engine.ResponderEmission(cfg)
			if protocol != tc.wantProtocol || emits != tc.wantEmits {
				t.Errorf("ResponderEmission(%q, %q, %q) = (%q, %t), want (%q, %t)",
					tc.protocol, tc.network, tc.address, protocol, emits, tc.wantProtocol, tc.wantEmits)
			}
		})
	}
}
