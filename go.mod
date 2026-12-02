module github.com/universaltill/ut-plugin-channel-demo-delivery

go 1.27.1

// The till SDK is pinned to the universal-till main merge 7f0293635 (T1 + T2:
// WebhookResult.StoreRef/OccurredAt, OpOrderStatus, CapOrderReject,
// AckError.RetryAfterS, ServiceSetPayload; ut-docs#6988). No replace directive.
require github.com/universaltill/universal-till/sdk/plugin v1.1.1-0.20261202003021-7f0293635d55
