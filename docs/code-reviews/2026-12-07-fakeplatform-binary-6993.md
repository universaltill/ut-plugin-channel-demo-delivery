# Review: standalone fake-platform binary (ut-docs#6993 PR2)

Reviewer: claude-opus-5-5 (Opus 5.5), independent. The author was a Sonnet Dev agent and the Tester was a separate agent. 2026-12-07.
Scope: `git diff 4634a44..900bac4` on `feat/6993-fakeplatform-binary` (`48b690c` WIP binary, `900bac4` Tester test fixes), plus this round's fixes (uncommitted when this was written).
What shipped:
- `cmd/fakeplatform`: flags and signal handling.
- `internal/fakeserver`: config and loopback rules, TLS certificate, offset clock, asynchronous signed webhook deliverer, bearer-guarded control API, and `Run`.
- The webhook secret in `internal/fakeplatform` is now 64 hex characters.
- README usage section.
- `manifest.json` 0.1.0 -> 0.1.1. The README is shipped, so the version must be bumped.

Design: BA/Architect design for 6993 PR2 (loopback only, 0600 handoff, no secrets on stdout, stderr or argv). No ADR needed: this is test-only tooling inside the plugin repo.

## Findings and how each was resolved

| # | Severity | Finding (file:line) | Failure scenario | Status |
|---|---|---|---|---|
| R1 | minor | Both `http.Server`s used the default `ErrorLog`, which is the process stderr, not the writer passed to `Run` (`internal/fakeserver/run.go:182-183`). Tester nit 1. | A local client sends a bad SNI. `http: TLS handshake error …` goes to the process stderr. The AC6 secret scan of Run's writer never sees such lines, and stderr is no longer limited to codes and counts. | **FIXED**: `ErrorLog: log.New(logw, "", 0)` on both servers. TDD: new assertion in `TestRunHandoffTLSAndWebhook` (the refused-SNI line must appear in Run's stderr buffer). Seen red before the fix (`got "ready …\nshutdown\n"`). Re-verified red with only the `ErrorLog` fields reverted; green once restored. |
| R2 | minor | `deliverer.stop` drained the whole queue with no overall bound (`deliver.go:143`). Tester nit 2. | The callback hangs and 256 webhooks are queued. SIGTERM then takes up to 256 × 10 s, and a second Ctrl-C is swallowed by `NotifyContext`. | **FIXED**: `stop(grace)` lets the queue drain for `shutdownGrace` (5 s). After that it cancels the deliverer's context, which aborts the in-flight post; the remaining items fail fast. Each one is recorded as `error:"shutdown"`, and the worker has ended before `Run` returns. TDD: `TestDelivererStopIsBoundedByGrace` uses a hung callback, 3 queued items and a 50 ms grace. It was seen red with the new signature but no bound (timed out at 5 s). It is green now, with all three records showing `shutdown`. README notes the drain bound. |
| R3 | minor | `Shutdown` gives up at its deadline and leaves the remaining connections open (`run.go:211`). A connection that finished the TLS handshake but never sent a request stays in `StateNew`, which `Shutdown` only treats as idle after 5 s. That was exactly the grace. | A harness's `http.Transport` pre-dials a spare connection. Shutdown then waits the whole 5 s, and `Run` returns with that connection and its serving goroutine still alive. This is also why `TestRunHandoffTLSAndWebhook` sometimes took 5 s. | **FIXED**: if `Shutdown` returns an error, `Close()` is called. `shutdownGrace` is now a package `var` so a test can shorten it. TDD: `TestRunClosesConnectionsLeftAfterGrace` (handshaken idle connection, 100 ms grace). Seen red (`read: i/o timeout`, the connection was still open), green after the fix. The run test now closes its clients' idle connections before stopping, so its timing is deterministic: 40 runs (`-count=10 -cpu 1,4 -race`) took 6.7 s in total. |
| R4 | minor | The TLS certificate's validity was taken from the injected platform clock (`run.go:147`, formerly `clk.Now()`). | A Go harness injects `Config.Now` far from wall time to test expiry. The client checks validity against its own wall clock, so every handshake fails with `certificate has expired or is not yet valid`. | **FIXED**: the certificate uses `time.Now()`, with a comment explaining why. The platform clock stays injected and advanceable. TDD: `TestRunCertificateUsesWallClock` (base clock 2001). Seen red with the x509 expiry error; re-verified red with only that line reverted; green now. |
| R5 | test gap | `--callback-ca` had no test (Tester's accepted gap). | A regression in the RootCAs wiring would go unnoticed until an https harness hit it. | **COVERED**: `TestCallbackClientTrustsCallbackCA`: an httptest TLS callback is trusted through the PEM file and gets 200. Without the file the result is `callback_unreachable` and the receiver is not hit. A missing file and a file with no certificate are both refused. This adds coverage only; no production change. |
| R6 | info | `fakeplatform.sendLocked` releases `s.mu` around the sink (`internal/fakeplatform/fakeplatform.go:406`). | Two concurrent emitters (a control trigger and an API call) can enqueue sequence N+1 before N. The binary delivers in enqueue order, not strictly in platform sequence order. | Accepted. This behaviour predates this PR (PR #1). Real platforms reorder too, receivers must tolerate it, and `out_of_order_events` exercises it on purpose. |
| R7 | info | The certificate is a self-signed `IsCA: true` root with no name constraints. | Only matters if the private key leaks. It never leaves memory, is per run, and the trust is placed only in the harness's own pool. | Accepted. |
| R8 | info | `Validate` accepts an IPv4-mapped or zoned loopback callback or listen address (`[::ffff:127.0.0.1]`, `[::1%lo]`). Tester info 3. | Still loopback only. | Accepted. |

Count: 0 blocking, 0 important, 4 minor (all fixed), 1 test gap (covered), 3 info (accepted).

## What else I checked and found sound

- **Secret leakage.**
  - Secrets exist only in memory and in the handoff file. It is opened with `O_CREATE|O_EXCL|O_WRONLY` and mode 0600, fsynced, and removed by `defer`. A failed write also removes it.
  - No secret appears in argv, env, stdout (one ready line: addresses and handoff path), stderr (`ready`, `delivery_failed seq/status/code`, `shutdown`, and now the server error lines), or in error strings.
  - The delivery log keeps ids and codes only: `eventOf` decodes into the doorbell `Event`, and the record copies event_id, event and order_id.
  - The test placeholder `control-token-for-this-test-only` is fine.
- **Loopback.**
  - Listen, control-listen and callback must be IP literals (`netip`), so there is no resolver and no wildcard. Validation runs before any bind or write.
- **SSRF.**
  - The callback URL is fixed at start. The client has no proxy and never follows a redirect (tested). Only the body varies, and it is the platform's doorbell.
- **TLS SAN scope.**
  - The certificate's DNSNames are exactly the mode's two `.example` hosts, with no IP SANs. `GetCertificate` refuses any other SNI on the server side (tested with `InsecureSkipVerify`).
- **Control auth.**
  - Every route needs the bearer token. The comparison is SHA-256 on both sides and then `subtle.ConstantTimeCompare`, so it is constant time and independent of length. The `Bearer ` prefix is required.
  - Bodies are capped at 64 KiB, unknown fields are refused, and ids are validated with a regexp before use.
  - CSRF and DNS rebinding are not reachable: a browser cannot attach the bearer header without a CORS preflight, which the server never answers.
- **Concurrency.**
  - `enqueue` takes `d.mu` and never blocks (`queue_full`). `stop` is idempotent, and `enqueue` after `stop` is a no-op, so it cannot send on a closed channel.
  - The offset clock is under a mutex. The trigger map is read-only.
  - The `-race` stress described under R3 was clean.
- **Shipped artifact.**
  - `cmd/` and `internal/` are `//go:build !wasip1`. `bin/plugin.wasm` is built from `./src` only. The package tar holds manifest, README, bin and LICENSE.

## Tester summary

Verdict: PASS WITH FINDINGS.
- The Tester mutation-tested about 20 behaviours and found four false-pass or missing tests. All four were fixed in `900bac4`:
  - the max-body cap (the old oversized case was refused by the note limit instead);
  - the server-side SNI refusal;
  - `O_EXCL` on the handoff;
  - no-redirect on the callback client.
- They drove the built binary for real: triggers, the HMAC check at a Python receiver, TLS with only `ca_pem` trusted, a bad SNI, a 301 s clock advance leading to expiry webhooks, SIGINT and SIGTERM cleanup, refusals, and a secret scan of stdout and stderr.
- They raised two production nits (R1, R2), now fixed, and two info items (R8, and Dev's deviations, which are consistent).

## Security note: what the binary exposes

The binary is test tooling and never ships in the plugin package. While it runs it exposes:
- **TLS listener (loopback).** The invented platform's API and auth hosts. It is the same handler as the conformance tests, token-gated, with no DELETE. The certificate is valid only for the two `.example` hosts.
- **Control listener (loopback, plain HTTP).**
  - Every trigger, the clock advance, and read-only state, all behind a per-run 256-bit bearer token.
  - Anyone on the host who can read the 0600 handoff file, which means the same user, can drive the fake. That is the intended trust boundary.
- **Outbound traffic.** Only POSTs of signed doorbell webhooks to the one loopback callback fixed at start, with no proxy and no redirects.
- **Credentials.** Generated per run and partner-shaped. They authenticate nothing but this process and live only in memory and the handoff file, which is removed on exit. SIGKILL leaves the file behind, so harnesses should put it under `t.TempDir()` / `mktemp -d`.

A non-loopback (container) harness is out of scope and needs its own card and security review (design §7.5).

## Verification

Pre-flight: on this tree, every gate passed:
- `gofmt -l .` produced no output.
- `go vet ./...` ok; `GOOS=wasip1 GOARCH=wasm go vet ./...` ok.
- `scripts/build.sh` built `bin/plugin.wasm` from `./src`.
- `go test -race -count=1 ./...` all ok, plus fakeserver stress `-race -count=10 -cpu 1,4` ok.
- `scripts/validate.sh` ok, v0.1.1.
- `scripts/package.sh` packaged 0.1.1.
- `shellcheck scripts/*.sh` clean.
- `scripts/check-version-bump.test.sh` passed; `scripts/publish.test.sh` ok.

Other pre-flight checks:
- No secret literals and no real host or shop data in the diff.
- `test_only: true` is kept.
- No deploy, and nothing ran against a real platform.
- The `time.Sleep`-free rule holds: the new tests wait on channels, timers and deadlines.

Not verified: CI on GitHub. The orchestrator pushes.

Verdict: **APPROVED** once this round's fixes are committed (R1–R4 fixed, R5 covered, R6–R8 accepted).

Deferred: nothing new. Design §7 follow-ups (ut-cloud host override, e2e harnesses, compose harness, Deliverect reuse, retry) stay as planned.
