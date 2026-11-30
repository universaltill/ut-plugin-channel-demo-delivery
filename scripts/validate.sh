#!/usr/bin/env bash
# Manifest sanity for the demo delivery-platform plugin (ADR-0169, ADR-0215;
# contract sales-channel-v1.md sections 1 and 14). ut-cloud re-validates the
# same rules when it signs and again when its channel host loads a release;
# this is the early, local copy of the ones that are cheap to check here.
set -euo pipefail
cd "$(dirname "$0")/.."
python3 - <<'PY'
import json, os, re, sys
m = json.load(open("manifest.json"))
errs = []
if m.get("id") != "com.universaltill.channel-demo-delivery": errs.append("id must stay com.universaltill.channel-demo-delivery (the cloud's demo flag and every connection key on it)")
for f in ("name", "version", "description"):
    if not m.get(f): errs.append(f"missing {f}")
if not re.match(r'^\d+\.\d+\.\d+$', m.get("version", "")): errs.append("bad version")
if m.get("test_only") is not True: errs.append("test_only must be true: this plugin is never offered to a shop in production (ut-docs#6988)")
if m.get("canonical_type") != "channel": errs.append("canonical_type must be 'channel' (ADR-0169 section 3)")
if m.get("hosts") != ["cloud"]: errs.append('hosts must be ["cloud"]: a channel never runs on a till')
if m.get("channel_contract") != 1: errs.append("channel_contract must be 1")
if m.get("runtime") != "wasm": errs.append("runtime must be 'wasm' (ADR-0001)")
if m.get("permissions") != ["net:{account}"]: errs.append('permissions must be exactly ["net:{account}"]: no db:own, secret:*, http:* or other net:')
if not m.get("locales"): errs.append("the marketplace upload gate needs at least one locale")
ep = (m.get("entrypoint") or "")
if not ep.startswith("./") or not ep.endswith(".wasm"): errs.append("wasm runtime needs a ./...wasm entrypoint")
elif not os.path.isfile(ep[2:]): errs.append(f"module not found: {ep} (run scripts/build.sh)")
extra = set(m) - {"id","name","version","description","author","website","entrypoint","runtime","canonical_type","device_arch","min_pos_version","permissions","hosts","channel_contract","channel","locales","platforms","capabilities","test_only"}
if extra: errs.append(f"a channel manifest may not declare {sorted(extra)}: it runs in the cloud host and reads only the channel block")

c = m.get("channel") or {}
if c.get("kind") != "delivery": errs.append("channel.kind must be delivery")
if c.get("account_model") != "fixed": errs.append('channel.account_model must be "fixed" (ADR-0215 Decision 6)')
if "account" in c or "account_suffix" in c: errs.append("a fixed-host channel declares no account or account_suffix")

# Exact host names only (ADR-0215 Decision 6: no wildcard, no regex), all
# under the reserved .example TLD (RFC 2606) so nothing can ever resolve.
host_re = re.compile(r'^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)+$')
hosts = c.get("hosts") or {}
if set(hosts) - {"live", "sandbox"} or "live" not in hosts: errs.append("channel.hosts has live (required) and sandbox only")
seen = {}
for mode, pair in sorted(hosts.items()):
    if set(pair or {}) != {"api", "auth"}: errs.append(f"channel.hosts.{mode} must have exactly api and auth")
    for k, h in sorted((pair or {}).items()):
        if not isinstance(h, str) or not host_re.match(h): errs.append(f"channel.hosts.{mode}.{k} {h!r} is not an exact lower-case host name")
        elif not h.endswith(".demo-delivery.example"): errs.append(f"channel.hosts.{mode}.{k} {h!r} must be under .demo-delivery.example (invented, never resolves)")
        if h in seen and seen[h] != mode: errs.append(f"host {h!r} is declared for both modes")
        seen[h] = mode
if hosts.get("live") != {"api": "api.demo-delivery.example", "auth": "auth.demo-delivery.example"}:
    errs.append("channel.hosts.live must be exactly api.demo-delivery.example and auth.demo-delivery.example (design ut-docs#6988 section 10)")

sr = c.get("store_ref", "")
mm = re.match(r'^\^\[([A-Za-z0-9_\-]+)\]\{([0-9]{1,2}),([0-9]{1,3})\}\$$', sr)
if not mm: errs.append("channel.store_ref must be one anchored character class with a bounded length")
else:
    rx = re.compile(sr)
    for probe in ("", ".", "..", "a/b", "a?b", "a#b", "a b", "a.b", "a:b", "a@b", "a%2f", "{a}", "https://evil.example", "../a"):
        if rx.match(probe): errs.append(f"channel.store_ref accepts {probe!r}")

a = c.get("auth") or {}
if a.get("grants") != ["client_credentials"]: errs.append("auth.grants must be exactly [client_credentials]: the host holds the partner credential (ADR-0215 Decision 4)")
if not str(a.get("token_url", "")).startswith("https://{auth}/"): errs.append("auth.token_url must start with https://{auth}/")
if "authorize_url" in a or "callback_verify" in a: errs.append("no authorize_url or callback_verify with client_credentials")
inj = a.get("inject") or {}
if not inj.get("header"): errs.append("auth.inject.header is required")

caps = c.get("capabilities") or {}
allowed = {"orders": {"pull"}, "order_status": {"push"}, "availability": {"push"}, "service": {"push"}, "menu": {"push"},
           "modifiers": {True, False}, "allergens": {True, False}, "prep": {"order", "store", "none"},
           "cancel": {"push", "absent"}, "payouts": {"pull", "absent"}, "order_reject": {"push", "absent"},
           "aggregator_auto_accept": {"readable", "absent"}}
for k, v in sorted(caps.items()):
    if k == "accept_window_s":
        if not (isinstance(v, int) and not isinstance(v, bool) and 1 <= v <= 3600): errs.append("accept_window_s is a whole number of seconds, 1..3600")
    elif k not in allowed: errs.append(f"unknown capability {k!r}")
    elif v not in allowed[k]: errs.append(f"capability {k!r} is {v!r}")

w = c.get("webhooks")
if w is not None:
    v = w.get("verify") or {}
    if w.get("route") != "app": errs.append("webhooks.route must be app (one address per platform app and mode, ADR-0215 Decision 5)")
    if v.get("alg") != "hmac-sha256" or v.get("encoding") not in ("hex", "base64") or not v.get("header"):
        errs.append("webhooks.verify must be {header, alg: hmac-sha256, encoding}")
    if v.get("canonical") not in (None, "body", '{sequence_header} + " " + body'): errs.append("webhooks.verify.canonical is body or the sequence form")
    if v.get("canonical") == '{sequence_header} + " " + body' and (not v.get("sequence_header") or v.get("sequence_header", "").lower() == v.get("header", "").lower()):
        errs.append("webhooks.verify.sequence_header must name a header other than the signature header")
    if v.get("secret_source") not in (None, "key_vault"): errs.append("webhooks.verify.secret_source must be key_vault (the per-run test secret never travels in a body)")
for s in c.get("schedules", []):
    if s.get("every_s", 0) < 30: errs.append("schedules every_s is at least 30")
if errs:
    print("FAIL: " + "; ".join(errs)); sys.exit(1)
print(f"ok {m['id']} v{m['version']}")
PY
