package engine

// ResponderEmission returns the canonical configured protocol and reports
// whether the protocol resolved from the endpoint supports responder emission.
// If endpoint normalization fails, the configured protocol determines support.
func ResponderEmission(cfg TransportConfig) (protocol TransportProtocol, emits bool) {
	protocol = CanonicalTransportProtocol(cfg.Protocol)
	resolved := protocol
	if normalized, err := NormalizeTransportConfig(cfg); err == nil {
		resolved = normalized.Protocol
	}
	return protocol, resolved == TransportENH || resolved == TransportENS
}
