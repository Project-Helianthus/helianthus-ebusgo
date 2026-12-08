//go:build !tinygo

package engine

import (
	"context"

	"github.com/Project-Helianthus/helianthus-ebusgo/transport"
)

// ReadEbusdScanResults reads cached scan rows over a separate command
// connection to the configured ebusd TCP endpoint. Empty addresses and
// other transport selections return nil, nil without dialing. Valid rows
// read before a response error are returned alongside that error.
func ReadEbusdScanResults(ctx context.Context, cfg TransportConfig) ([]transport.EbusdScanResult, error) {
	config, err := NormalizeTransportConfig(cfg)
	if err != nil {
		return nil, err
	}
	if config.Protocol != TransportEbusdTCP || config.Network != "tcp" || config.Address == "" {
		return nil, nil
	}

	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	dial := config.Dial
	if dial == nil {
		dial = dialContext
	}
	dialCtx := ctx
	cancel := func() {}
	if config.DialTimeout > 0 {
		dialCtx, cancel = context.WithTimeout(ctx, config.DialTimeout)
	}

	conn, err := dial(dialCtx, config.Network, config.Address, config.DialTimeout)
	cancel()
	if err != nil {
		if conn != nil {
			_ = conn.Close()
		}
		return nil, err
	}

	return transport.ReadEbusdScanResults(ctx, conn, config.ReadTimeout, config.WriteTimeout)
}
