// Package matrix plans and runs the adaptermux-v2 transport conformance
// matrix: the case inventory, the case runner, the external clients, the
// synthetic contender, the guarded ebusd relay and the write guard.
package matrix

// Transport names the transport of one side of a cell.
type Transport string

const (
	TransportENS      Transport = "ens"
	TransportENH      Transport = "enh"
	TransportUDPPlain Transport = "udp"
	TransportTCPPlain Transport = "tcp"
	TransportEbusdTCP Transport = "ebusd-tcp"
)

// TopologyKind names the composition class of a cell.
type TopologyKind string

// TopologyCase is one cell of the matrix.
type TopologyCase struct {
	ID               string       `json:"id"`
	Kind             TopologyKind `json:"kind"`
	GatewayTransport Transport    `json:"gateway_transport"`
	EbusdTransport   Transport    `json:"ebusd_transport,omitempty"`
	UsesEbusd        bool         `json:"uses_ebusd"`
	// AdapterMux carries the matrix identity of the cell.
	AdapterMux *AdapterMuxCell `json:"adapter_mux,omitempty"`
}
