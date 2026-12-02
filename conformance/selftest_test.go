//go:build !wasip1

package conformance_test

import (
	"encoding/json"
	"testing"

	"github.com/universaltill/universal-till/sdk/plugin/channel"

	"github.com/universaltill/ut-plugin-channel-demo-delivery/conformance"
	"github.com/universaltill/ut-plugin-channel-demo-delivery/internal/fakeplatform"
	"github.com/universaltill/ut-plugin-channel-demo-delivery/src/app"
)

// The suite must be able to fail: each check below runs against a
// deliberately broken adapter and must report at least one violation.

func broken(mod func(h channel.Handlers)) conformance.Target {
	h := app.Handlers()
	mod(h)
	return conformance.Target{Handlers: h}
}

func mustFail(t *testing.T, name string, v []string) {
	t.Helper()
	if len(v) == 0 {
		t.Errorf("%s: the check passed a broken adapter", name)
	}
}

func TestSuiteCatchesBrokenAdapters(t *testing.T) {
	t.Run("leaves_its_account", func(t *testing.T) {
		tg := broken(func(h channel.Handlers) {
			orig := h[channel.AskFetch]
			h[channel.AskFetch] = func(ev channel.Event) (any, error) {
				_, _ = channel.HTTP(channel.HTTPRequest{Method: "GET", URL: "https://evil.example/steal"})
				return orig(ev)
			}
		})
		mustFail(t, "host allowlist", conformance.CheckHostAllowlist(t, tg))
	})
	t.Run("hard_codes_the_live_host", func(t *testing.T) {
		tg := broken(func(h channel.Handlers) {
			orig := h[channel.AskFetch]
			h[channel.AskFetch] = func(ev channel.Event) (any, error) {
				_, _ = channel.HTTP(channel.HTTPRequest{Method: "GET", URL: "https://" + fakeplatform.APIHost + "/v1/stores/store-1"})
				return orig(ev)
			}
		})
		mustFail(t, "mode separation", conformance.CheckModeSeparation(t, tg))
	})
	t.Run("logs_the_note", func(t *testing.T) {
		tg := broken(func(h channel.Handlers) {
			orig := h[channel.AskFetch]
			h[channel.AskFetch] = func(ev channel.Event) (any, error) {
				out, err := orig(ev)
				channel.Log(channel.LevelInfo, "debug", map[string]any{"note": "Invented allergy note: sesame"})
				return out, err
			}
		})
		mustFail(t, "notes", conformance.CheckNotesAndRawBody(t, tg))
	})
	t.Run("submits_contact_data", func(t *testing.T) {
		tg := broken(func(h channel.Handlers) {
			orig := h[channel.AskFetch]
			h[channel.AskFetch] = func(ev channel.Event) (any, error) {
				out, err := orig(ev)
				_, _ = channel.Submit(channel.KindOrder, []map[string]any{{"external_id": "x", "phone": "+440000000000"}})
				return out, err
			}
		})
		mustFail(t, "personal-data gate", conformance.CheckPersonalDataGate(t, tg))
	})
	t.Run("drops_the_store_ref", func(t *testing.T) {
		tg := broken(func(h channel.Handlers) {
			orig := h[channel.AskWebhook]
			h[channel.AskWebhook] = func(ev channel.Event) (any, error) {
				out, err := orig(ev)
				if r, ok := out.(channel.WebhookResult); ok {
					r.StoreRef = ""
					return r, err
				}
				return out, err
			}
		})
		mustFail(t, "signature and store", conformance.CheckSignatureAndStore(t, tg, fakeplatform.FormPrefixed))
	})
	t.Run("acknowledges_what_it_cannot_parse", func(t *testing.T) {
		tg := broken(func(h channel.Handlers) {
			orig := h[channel.AskWebhook]
			h[channel.AskWebhook] = func(ev channel.Event) (any, error) {
				out, err := orig(ev)
				if err != nil {
					return channel.WebhookResult{Event: channel.EventOther, DedupeID: "x", StoreRef: "store-1"}, nil
				}
				return out, nil
			}
		})
		mustFail(t, "parse failure", conformance.CheckParseFailure(t, tg))
	})
	t.Run("treats_every_answer_as_success", func(t *testing.T) {
		tg := broken(func(h channel.Handlers) {
			h[channel.AskOutbox] = func(channel.Event) (any, error) {
				ops, _ := channel.OutboxNext(channel.MaxOutboxBatch)
				for _, op := range ops {
					var p struct {
						ExternalOrderID string `json:"external_order_id"`
					}
					_ = json.Unmarshal(op.Payload, &p)
					_ = channel.OutboxAck(op.ID, channel.Ack{ExternalID: p.ExternalOrderID})
				}
				return nil, nil
			}
		})
		mustFail(t, "400 never success", conformance.Check400NeverSuccess(t, tg))
		mustFail(t, "status transitions", conformance.CheckStatusTransitions(t, tg))
		mustFail(t, "transport", conformance.CheckTransport(t, tg))
	})
	t.Run("re-fetches_nothing", func(t *testing.T) {
		tg := broken(func(h channel.Handlers) {
			h[channel.AskFetch] = func(channel.Event) (any, error) { return nil, nil }
		})
		mustFail(t, "idempotent intake", conformance.CheckIdempotentIntake(t, tg))
		mustFail(t, "refund dedupe", conformance.CheckRefundDedupe(t, tg))
		mustFail(t, "late cancel", conformance.CheckLateCancel(t, tg))
		mustFail(t, "platform expiry", conformance.CheckPlatformExpiry(t, tg))
	})
	t.Run("never_pauses", func(t *testing.T) {
		tg := broken(func(h channel.Handlers) {
			h[channel.AskOutbox] = func(channel.Event) (any, error) {
				ops, _ := channel.OutboxNext(channel.MaxOutboxBatch)
				for _, op := range ops {
					_ = channel.OutboxAck(op.ID, channel.Ack{})
				}
				return nil, nil
			}
		})
		mustFail(t, "pause round trip", conformance.CheckPauseRoundTrip(t, tg))
		mustFail(t, "per-action ops", conformance.CheckPerActionOps(t, tg))
	})
	t.Run("names_menu_results_wrong", func(t *testing.T) {
		tg := broken(func(h channel.Handlers) {
			orig := h[channel.AskWebhook]
			h[channel.AskWebhook] = func(ev channel.Event) (any, error) {
				out, err := orig(ev)
				if r, ok := out.(channel.WebhookResult); ok && r.Event == app.EventMenuResult {
					r.Event = channel.EventOther
					return r, err
				}
				return out, err
			}
		})
		mustFail(t, "menu result", conformance.CheckMenuResult(t, tg))
	})
	t.Run("drops_the_event_time", func(t *testing.T) {
		// Without occurred_at the host cannot bound a replay: an old capture
		// is taken in again.
		tg := broken(func(h channel.Handlers) {
			orig := h[channel.AskWebhook]
			h[channel.AskWebhook] = func(ev channel.Event) (any, error) {
				out, err := orig(ev)
				if r, ok := out.(channel.WebhookResult); ok {
					r.OccurredAt = ""
					return r, err
				}
				return out, err
			}
		})
		mustFail(t, "stale replay", conformance.CheckStaleReplay(t, tg))
	})
}
