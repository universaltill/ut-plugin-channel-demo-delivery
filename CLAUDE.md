# ut-plugin-channel-demo-delivery — rules for working in this repo

The demo **delivery-platform** adapter, its invented platform
(`internal/fakeplatform`) and the delivery conformance cases of ADR-0215
Decision 12 (ut-docs#6993, epic ut-docs#6988; contract
`ut-docs/reference/contracts/sales-channel-v1.md` section 14). WASM `channel`
plugin (ADR-0009 one-repo-per-plugin, ADR-0001) of `kind: delivery` in Go on
the official guest SDK `github.com/universaltill/universal-till/sdk/plugin/channel`
— never hand-rolled `//go:wasmimport` lines. It runs only in the ut-cloud
channel host (`hosts: ["cloud"]`); a till lists it and refuses to run it.

- **Public repo. No secret, no client id, no real platform, no real shop
  data**, ever. The fake platform's webhook secret, client id, client secret
  and tokens are **generated per run** with `crypto/rand` inside the test
  (`fakeplatform.New`); never write one into a file, a fixture or a log.
- **`test_only: true` stays.** This plugin is never offered to a shop in
  production; `scripts/validate.sh` refuses a manifest without it.
- **Hosts are exact names under `.demo-delivery.example`** (RFC 2606, never
  resolves; ADR-0215 Decision 6: no wildcard, no regex). No test contacts a
  real host name: every request goes through the conformance emulator into
  the in-process fake.
- **The plugin never holds a credential or its own account.** Network is
  `channel.HTTP` only, with URLs `https://{account}/v1/stores/{store_ref}/...`;
  the host fills both in and adds the credential. Never add a second network
  path, a `DELETE`, or anything that reads a secret.
- **Ids that reach a URL** pass `okID` and `url.PathEscape`; values travel as
  JSON bodies, never interpolated.
- **No customer name, address, email or phone** in a submitted order, a
  cursor, a log field or an ack. The platform's customer object is never
  decoded. The free-text `note` (order and line) is carried to the host as
  written (it may hold an allergy) and is **never logged**: log fields are
  codes, counts and ids only.
- **The order record is the SDK's `channel.Order`** with the section 14.3
  additions (`delivery`, `note`, line `modifiers`/`note`) layered on top in
  `src/app/order.go`; never a second copy of the base fields.
- **Reject and cancel reasons are a closed vocabulary**, never free text.
- **The suite must be able to fail:** a conformance case that waits for
  another slice names the card and `t.Skip`s; never delete one or make it pass
  vacuously. The mode-separation case runs now and is documented as **"tested,
  not yet a gate"** until ADR-0204 is accepted (Decision 5.6).
- **Tests run natively on the SDK `FakeHost`** behind `conformance.Emulator`
  (`*_test.go` are `//go:build !wasip1`). Injected clocks, no `time.Sleep`.
  TDD: failing test first.

## Before committing

`gofmt -l .` (no output), `go vet ./...`, `GOOS=wasip1 GOARCH=wasm go vet ./...`,
`scripts/build.sh`, `go test ./...`, `scripts/validate.sh`, `scripts/package.sh`,
`shellcheck scripts/*.sh`, `scripts/check-version-bump.test.sh`,
`scripts/publish.test.sh`. Feature branch;
review record in `docs/code-reviews/<date>-<topic>.md`; then merge.

## Releases

Release = tag `v<version>` matching `manifest.json`, cut by `auto-tag-release.yml`
on merge. **Any PR that changes what ships — `manifest.json`, `README.md`,
`LICENSE`, anything under `src/`, `go.mod`/`go.sum`, `scripts/build.sh` or
`scripts/package.sh` — must bump `manifest.json`'s `version` in the same PR**
(ut-docs#1940), enforced by `scripts/check-version-bump.sh`. The marketplace
signs the release at approval; the plugin repo holds no signing key. Upload
runs only when the repo variable `MARKETPLACE_BASE_URL` is set (a `test_only`
key needs ut-cloud's C0/C1 first).
Releases go to `beta` by default; `scripts/publish.sh` refuses a
`test_only` build for `stable` (ut-docs#6988).
