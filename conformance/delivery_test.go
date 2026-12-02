//go:build !wasip1

package conformance_test

import (
	"testing"

	"github.com/universaltill/ut-plugin-channel-demo-delivery/conformance"
	"github.com/universaltill/ut-plugin-channel-demo-delivery/src/app"
)

// TestDemoDeliveryConforms runs the ADR-0215 Decision 12 delivery suite
// against this repo's adapter and its own fake platform.
func TestDemoDeliveryConforms(t *testing.T) {
	conformance.Run(t, conformance.Target{Handlers: app.Handlers()})
}
