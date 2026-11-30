# ut-plugin-channel-demo-delivery

The **demo delivery platform** for Universal Till
(`com.universaltill.channel-demo-delivery`). A pretend food-delivery platform
that lets Universal Till's delivery-order path be built and tested without any
real platform account. Every store, order and customer is invented.

It is a signed **WASM plugin of type `channel`, kind `delivery`**, that runs
only in the ut-cloud channel host, never on a till (ADR-0169, ADR-0215,
contract `ut-docs/reference/contracts/sales-channel-v1.md` section 14). It is
`test_only`: offered only to test shops, never in production.

Work in progress: ut-docs#6993.

MIT licensed, see `LICENSE`.
