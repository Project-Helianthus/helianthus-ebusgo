package engine

// PassiveTransportUnavailableReason classifies TransportConfig for passive
// observation independently of a pre-set PassiveTransport. It returns an empty
// string when the classification yields no reason.
func PassiveTransportUnavailableReason(cfg Config) string {
	config, err := normalizeTransportConfig(cfg.TransportConfig)
	if err == nil {
		switch config.Protocol {
		case TransportEbusdTCP:
			return "unsupported_or_misconfigured"
		case TransportENH, TransportENS:
			if passiveObserveFirstDirectAdapterEndpoint(config.Network, config.Address) {
				return "unsupported_or_misconfigured"
			}
		}
		return ""
	}

	switch canonicalTransportProtocol(cfg.TransportConfig.Protocol) {
	case TransportEbusdTCP:
		return "unsupported_or_misconfigured"
	case TransportENH, TransportENS:
		if passiveObserveFirstDirectAdapterEndpoint(cfg.TransportConfig.Network, cfg.TransportConfig.Address) {
			return "unsupported_or_misconfigured"
		}
	}
	return ""
}

// PassiveTransportSupported reports whether cfg supports passive observation.
func PassiveTransportSupported(cfg Config) bool {
	if cfg.PassiveTransport != nil {
		return true
	}
	return PassiveTransportUnavailableReason(cfg) == ""
}
