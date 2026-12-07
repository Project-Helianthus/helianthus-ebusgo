package adaptermux

import (
	"context"
	"sync/atomic"

	"github.com/Project-Helianthus/helianthus-ebusgo/transport"
)

type generationHealthKey struct{}

type generationHealth struct {
	cancel           context.CancelFunc
	proxy            *ProxyListener
	lost             chan transport.LossTrigger
	lossClaimed      atomic.Bool
	onConnectionLost func(string)
}

func (health *generationHealth) publishLoss(trigger transport.LossTrigger) {
	health.lost <- trigger
	close(health.lost)
	if health.onConnectionLost != nil {
		health.onConnectionLost(string(trigger))
	}
}

func (m *Mux) generationHealth() *generationHealth {
	if m == nil || m.ctx == nil {
		return nil
	}
	health, _ := m.ctx.Value(generationHealthKey{}).(*generationHealth)
	return health
}

// Lost returns a channel that delivers the first terminal loss and then closes.
// The trigger is retained for a receiver that starts after the loss. A mux
// created without OpenAdapterDirect returns a nil channel.
func (m *Mux) Lost() <-chan transport.LossTrigger {
	if health := m.generationHealth(); health != nil {
		return health.lost
	}
	return nil
}

// ProxyReady reports whether the generation's configured proxy listener is
// bound and accepting work on a ready managed connection.
func (m *Mux) ProxyReady() bool {
	health := m.generationHealth()
	return health != nil && health.proxy.Ready() && m.ManagedConnectionReady()
}

// Fence withdraws adapter-direct admission and cancels the shared transport
// context. It returns without waiting for the listener, sessions or mux to close.
func (m *Mux) Fence() {
	if health := m.generationHealth(); health != nil {
		m.FenceManagedConnection()
		health.cancel()
	}
}
