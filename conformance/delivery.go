//go:build !wasip1

package conformance

import (
	"github.com/universaltill/universal-till/sdk/plugin/channel"

	"github.com/universaltill/ut-plugin-channel-demo-delivery/internal/fakeplatform"
)

// CredentialHeader and CredentialScheme are the manifest's auth.inject.
const (
	CredentialHeader = "Authorization"
	CredentialScheme = "Bearer"
)

// NewDeliveryEmulator is one fixed-host connection of the demo platform: the
// account is the platform environment's API host, the store is storeRef and
// the credential is a fresh token from the platform (the host's own
// client_credentials call; the adapter never sees it).
func NewDeliveryEmulator(t TB, handlers channel.Handlers, fp *fakeplatform.Server, storeRef string) *Emulator {
	t.Helper()
	api, _ := fp.Hosts()
	e := NewEmulator(t, handlers, fp, api, CredentialHeader, fp.MintToken())
	e.CredentialScheme = CredentialScheme
	e.StoreRef = storeRef
	return e
}

// RefreshToken is the host's token refresh after the platform said the
// token expired.
func (e *Emulator) RefreshToken(fp *fakeplatform.Server) { e.Credential = fp.MintToken() }
