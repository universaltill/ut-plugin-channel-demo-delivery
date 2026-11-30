# ut-plugin-channel-demo-delivery

The **demo delivery platform** for Universal Till
(`com.universaltill.channel-demo-delivery`). A pretend food-delivery platform
that lets Universal Till's delivery-order path be built and tested without any
real platform account: orders arrive, staff accept, reject, mark them
preparing, ready and collected, change the prep time, and the shop can pause
taking orders. Every store, order and customer is invented.

It is a signed **WASM plugin of type `channel`, kind `delivery`**, that runs
only in the ut-cloud channel host, never on a till (ADR-0169, ADR-0215,
contract `ut-docs/reference/contracts/sales-channel-v1.md` section 14). It is
**`test_only`**: offered only to test shops, never in production. It is the
reference adapter of section 14.9 and the home of the delivery conformance
cases of ADR-0215 Decision 12 (ut-docs#6993).

## Manifest

- `channel.account_model: "fixed"` with exact hosts (no wildcards, ADR-0215
  Decision 6), all under the reserved `.example` TLD so nothing can resolve:
  live `api.demo-delivery.example` / `auth.demo-delivery.example`, sandbox
  `api.sandbox.demo-delivery.example` / `auth.sandbox.demo-delivery.example`.
  A test shop is in sandbox mode, so the sandbox pair is the one in use.
- `store_ref` `^[A-Za-z0-9_-]{1,64}$`; `auth.grants: ["client_credentials"]`
  (the host holds the partner credential; the plugin never sees it).
- Capabilities: `orders: pull`, `order_status: push`, `service: push`,
  `prep: order`, `cancel: push`, `order_reject: push`, `modifiers: true`,
  `accept_window_s: 600`. Not declared: `availability`, `menu` (they wait for
  the menu snapshot host function, ut-docs#6994).
- `webhooks.route: "app"` (one address per platform app and mode), verified
  with `X-Demo-Signature` = hex HMAC-SHA256 over
  `X-Demo-Sequence + " " + body` (`canonical`), secret from the host's Key
  Vault entry for the mode.

## What it does

| Ask | Behaviour |
|---|---|
| `channel.webhook.ask` | A doorbell: returns `store_ref`, the order id and a dedupe id (`evt:<event_id>`, or `refund:<refund_id>` so a retried refund is one event). `store.linked` -> `store_linked`, `menu.upload_result` -> `menu_result`. No tenant, no host call but `log`, nothing persisted; a body it cannot parse fails the ask (non-2xx). |
| `channel.fetch.ask` / `channel.tick` | Re-read the orders (by id, or updated since the `orders.since` cursor) and submit contract `order` records: the SDK's `channel.Order` plus `delivery`, `note` and line `modifiers`/`note` (section 14.3). The platform's customer object is never decoded. An order with a note over 500 bytes, totals that do not add up, or a malformed field is not submitted and is logged by code only (`note_too_long`, `total_mismatch`, `malformed`). |
| `channel.outbox.ask` | `order.status` (`accept`, `reject`, `preparing`, `ready`, `collected`, `prep_time`, `cancel`; the op id is the `Idempotency-Key`) and `service.set` (`open`/`paused`). Answers: `already_in_state`, `invalid_transition` (the platform's true state is re-submitted), `window_expired`, `store_closed`, `rate_limited`, `unauthorized`, `channel_error`, `not_found`; a 400 is never success. Anything else is `unsupported_op`. Reasons are a closed vocabulary, never free text. |
| `channel.connect.test.ask` | Reads the bound store; writes nothing. |
| `channel.register.ask` | Confirms the bound store is the one named and reports the platform's capabilities; the callback address is never logged. |

The plugin's only network path is `channel_http` with
`https://{account}/v1/stores/{store_ref}/...`; the host fills in both and adds
the credential.

## Layout

```
manifest.json            channel block (kind delivery, fixed hosts), test_only
src/                     main.go (channel.Run) and app/ (the asks)
internal/fakeplatform/   the invented platform: API + auth host, signed webhooks,
                         every Decision 12 trigger, per-run random secrets
conformance/             host emulators (connection + app route) and the
                         Decision 12 cases, with self-tests on broken adapters
scripts/                 build, validate, package, publish, approve
```

## The fake platform

`fakeplatform.New` generates the webhook secret, client id, client secret and
every token with `crypto/rand` per run; none is a constant or a file. It runs
in the test process (an `http.Handler` plus a webhook callback, no network) on
an injected clock. Triggers: `NewOrder` (asap/scheduled, delivery/collection,
modifiers, note), `DuplicateWebhook`, `OutOfOrderEvents`, `CancelAfterAccept`,
`SetAcceptWindow` + `Expire` (a real auto-reject at expiry), `PartnerRefund` /
`RepeatRefund`, `ConflictNext` (409), `RateLimitNext` (429 + Retry-After),
`FailNext` (5xx then ok), `ExpireTokens`, `BadSignatureNext`,
`WrongStoreNext`, `MenuResultNext` (async upload result), `CloseStore`,
`BadRequestNext` (a bare 400). Signatures in both forms: prefixed
(`sequence + " " + body`, the manifest's) and plain (`body`).

A standalone binary for the cloud and till end-to-end harness is the next PR
(ut-docs#6993 PR2).

## Conformance (ADR-0215 Decision 12)

`conformance.Run` runs every case it can run on the adapter, its fake platform
and the two host emulators: signature good/bad/unknown store/replayed (both
signature forms, identical 401), **mode separation (tested, not yet a gate:
Decision 5.6 waits on ADR-0204)**, host allowlist and token secrecy,
idempotent intake with duplicates and out-of-order events, platform expiry,
status transitions, per-action operations, pause round trip, late cancel,
refund dedupe by `refund_id`, menu result event, note never logged and no raw
body persisted, the personal-data gate with modifier names, parse failure is
non-2xx, a 400 is never success, 429/5xx/token expiry/store closed. The cases
that belong to the cloud or the till skip with the card they wait for.
`selftest_test.go` runs the checks against deliberately broken adapters.

The emulators are **not** the cloud host; ut-cloud's `channelhost` and
`channelhook` tests pin the real one.

## Develop

```
go vet ./... && GOOS=wasip1 GOARCH=wasm go vet ./...
scripts/build.sh                 # bin/plugin.wasm
go test ./...                    # unit tests, fake platform, conformance
scripts/validate.sh && scripts/package.sh
```

The SDK is pinned to universal-till `feat/6988-t1-sdk-fields` (cc058a828);
re-pin to main after that branch merges.

## Security

No secret, client id, token or real platform data lives in this repo. The
plugin holds no credential; the partner credential and webhook secret are the
host's (ADR-0215 Decision 4). The repo is public, so CI runs on GitHub-hosted
runners only.

MIT licensed, see `LICENSE`.
