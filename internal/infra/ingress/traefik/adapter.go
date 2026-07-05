package traefik

import (
	"context"

	"github.com/tidefly-oss/tidefly-plane/internal/infra/ingress"
)

// Adapter implements ingress.Adapter for Traefik.
// Since Traefik uses a pull-based HTTP Provider, routes are managed
// via the database — no direct API calls needed.
// The Provider reads from DB and Traefik polls the Provider endpoint.
type Adapter struct{}

func NewAdapter() *Adapter {
	return &Adapter{}
}

func (a *Adapter) AddRoute(_ context.Context, _ ingress.Route) error {
	// No-op: Traefik pulls config from DB via HTTP Provider
	return nil
}

func (a *Adapter) RemoveRoute(_ context.Context, _ string) error {
	// No-op: Traefik pulls config from DB via HTTP Provider
	return nil
}

func (a *Adapter) UpdateRoute(_ context.Context, _ ingress.Route) error {
	// No-op: Traefik pulls config from DB via HTTP Provider
	return nil
}

func (a *Adapter) AddTCPRoute(_ context.Context, _ ingress.TCPRoute) error {
	return nil
}

func (a *Adapter) RemoveTCPRoute(_ context.Context, _ string) error {
	return nil
}
