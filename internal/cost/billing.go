// Package cost computes actual and list-price equivalent USD costs for request log rows.
package cost

import (
	"github.com/47vigen/remora/internal/engine/cliproxyapi"
	"github.com/47vigen/remora/internal/store"
)

// Mode is a provider's billing mode.
type Mode string

// Billing modes.
const (
	ModeMetered      Mode = "metered"
	ModeSubscription Mode = "subscription"
	ModeFree         Mode = "free"
	ModeSurplus      Mode = "surplus"
)

const kindSurplus store.ProviderKind = "surplus"

type billingEntry struct {
	mode Mode
	fee  *float64
}

// Mode returns the effective billing mode and optional monthly fee for provider.
func (p *Pricer) Mode(provider string) (Mode, *float64) {
	st := p.loadState()
	if b, ok := st.billings[provider]; ok {
		return b.mode, cloneFloat(b.fee)
	}
	return defaultMode(provider, st), nil
}

func defaultMode(provider string, st *state) Mode {
	if _, ok := cliproxyapi.ProviderByName(provider); ok {
		return ModeSubscription
	}
	if prov, ok := st.providers[provider]; ok && prov.Kind == kindSurplus {
		return ModeSurplus
	}
	return ModeMetered
}

func cloneFloat(v *float64) *float64 {
	if v == nil {
		return nil
	}
	return new(*v)
}
