module github.com/universaltill/ut-plugin-channel-demo-delivery

go 1.27.1

// The till SDK is pinned to universal-till branch feat/6988-t1-sdk-fields
// (cc058a828, PR #2831): it is the first SDK with the delivery fields
// (WebhookResult.StoreRef, OpOrderStatus, CapOrderReject). Re-pin to the
// merge commit on main after T1 merges (ut-docs#6988).
require github.com/universaltill/universal-till/sdk/plugin v1.1.1-0.20261130193836-cc058a828a93
