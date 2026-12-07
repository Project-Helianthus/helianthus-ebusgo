package engine

import (
	"testing"

	"github.com/Project-Helianthus/helianthus-ebusgo/transport"
)

func TestPassiveTransportSupported(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		cfg           Config
		wantSupported bool
		wantReason    string
	}{
		{
			name: "protocol field ebusd-tcp",
			cfg: Config{
				TransportConfig: TransportConfig{
					Protocol: TransportEbusdTCP,
					Network:  "tcp",
					Address:  "127.0.0.1:8888",
				},
			},
			wantSupported: false,
			wantReason:    "unsupported_or_misconfigured",
		},
		{
			name: "endpoint scheme ebusd",
			cfg: Config{
				TransportConfig: TransportConfig{
					Address: "ebusd://127.0.0.1:8888",
				},
			},
			wantSupported: false,
			wantReason:    "unsupported_or_misconfigured",
		},
		{
			name: "enh transport",
			cfg: Config{
				TransportConfig: TransportConfig{
					Protocol: TransportENH,
					Network:  "tcp",
					Address:  "127.0.0.1:9999",
				},
			},
			wantSupported: true,
		},
		{
			name: "direct enh remote adapter unsupported",
			cfg: Config{
				TransportConfig: TransportConfig{
					Protocol: TransportENH,
					Network:  "tcp",
					Address:  "192.0.2.2:9999",
				},
			},
			wantSupported: false,
			wantReason:    "unsupported_or_misconfigured",
		},
		{
			name: "direct ens remote adapter unsupported",
			cfg: Config{
				TransportConfig: TransportConfig{
					Protocol: TransportENS,
					Network:  "tcp",
					Address:  "192.0.2.2:9999",
				},
			},
			wantSupported: false,
			wantReason:    "unsupported_or_misconfigured",
		},
		{
			name: "direct enh remote adapter hostname unsupported",
			cfg: Config{
				TransportConfig: TransportConfig{
					Protocol: TransportENH,
					Network:  "tcp",
					Address:  "adapter.example:9999",
				},
			},
			wantSupported: false,
			wantReason:    "unsupported_or_misconfigured",
		},
		{
			name: "remote ens proxy-like endpoint supported",
			cfg: Config{
				TransportConfig: TransportConfig{
					Protocol: TransportENS,
					Network:  "tcp",
					Address:  "192.0.2.4:19001",
				},
			},
			wantSupported: true,
		},
		{
			name: "remote ens proxy-like hostname endpoint supported",
			cfg: Config{
				TransportConfig: TransportConfig{
					Protocol: TransportENS,
					Network:  "tcp",
					Address:  "proxy.example:19001",
				},
			},
			wantSupported: true,
		},
		{
			name: "local ens proxy endpoint supported",
			cfg: Config{
				TransportConfig: TransportConfig{
					Protocol: TransportENS,
					Network:  "tcp",
					Address:  "127.0.0.1:19001",
				},
			},
			wantSupported: true,
		},
		{
			name: "loopback endpoint uri supported",
			cfg: Config{
				TransportConfig: TransportConfig{
					Address: "ens://127.0.0.1:19001",
				},
			},
			wantSupported: true,
		},
		{
			name: "remote endpoint uri unsupported",
			cfg: Config{
				TransportConfig: TransportConfig{
					Address: "enh://192.0.2.2:9999",
				},
			},
			wantSupported: false,
			wantReason:    "unsupported_or_misconfigured",
		},
		{
			name: "remote endpoint hostname uri unsupported",
			cfg: Config{
				TransportConfig: TransportConfig{
					Address: "ens://adapter.example:9999",
				},
			},
			wantSupported: false,
			wantReason:    "unsupported_or_misconfigured",
		},
		{
			name: "remote proxy-like endpoint uri supported",
			cfg: Config{
				TransportConfig: TransportConfig{
					Address: "ens://192.0.2.4:19001",
				},
			},
			wantSupported: true,
		},
		{
			name: "remote proxy-like hostname endpoint uri supported",
			cfg: Config{
				TransportConfig: TransportConfig{
					Address: "ens://proxy.example:19001",
				},
			},
			wantSupported: true,
		},
		{
			name: "unix endpoint unchanged",
			cfg: Config{
				TransportConfig: TransportConfig{
					Protocol: TransportENH,
					Network:  "unix",
					Address:  "/var/run/adapter.sock",
				},
			},
			wantSupported: true,
		},
		{
			name: "pre-wired passive transport overrides heuristic",
			cfg: Config{
				PassiveTransport: transport.NewLoopback(),
				TransportConfig: TransportConfig{
					Protocol: TransportENH,
					Network:  "tcp",
					Address:  "192.0.2.2:9999",
				},
			},
			wantSupported: true,
			wantReason:    "unsupported_or_misconfigured",
		},
		{
			name: "pre-wired passive transport overrides ebusd-tcp",
			cfg: Config{
				PassiveTransport: transport.NewLoopback(),
				TransportConfig: TransportConfig{
					Protocol: TransportEbusdTCP,
					Network:  "tcp",
					Address:  "127.0.0.1:8888",
				},
			},
			wantSupported: true,
			wantReason:    "unsupported_or_misconfigured",
		},
	}

	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			if got := PassiveTransportSupported(test.cfg); got != test.wantSupported {
				t.Fatalf("PassiveTransportSupported() = %v; want %v", got, test.wantSupported)
			}
			if got := PassiveTransportUnavailableReason(test.cfg); got != test.wantReason {
				t.Fatalf("PassiveTransportUnavailableReason() = %q; want %q", got, test.wantReason)
			}
		})
	}
}
