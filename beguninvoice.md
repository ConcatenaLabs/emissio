# Begun payment reconciliation

Before paying an invoice, Emissio persists its exact invoice, asset and amount
in the checked transition from reserved to begun. After an invoice command
error, and between serial worker jobs during periodic follows for rows older
than ten minutes, it asks `arca lightning payments` for recorded payments.
Exactly one matching invoice with matching asset and amount, a valid payment
reference and state `paid` settles the original row. Its timestamp is preserved.
An invoice identifies the payment independently of the process lifetime.

This is deliberately limited to Sequentia invoices. The inspected Arca CLI
implements `lightning payments` as its Sequentia send map; native BTC payments
belong to its separate Bitcoin wallet. No equivalent exact-request lookup for
ordinary `send` was found. Existing begun rows without the persisted invoice
cannot be safely matched retroactively.

An empty map, missing record, failed/returned state, malformed answer or CLI
error never releases a reservation. The available response has no versioned
completeness acknowledgement or explicit definitive not-paid result. Automatic
release requires a wallet lookup contract binding that result to the exact
request and guaranteeing that it cannot subsequently complete. Issue #98's
negative-result release and ordinary-send reconciliation remain unimplemented
until that contract is available. Do not substitute an empty history for it.

The Bitcoin peer collector is maintained separately in the ops repository.
It keeps maximum observed peer heights and the server's first-listing height,
not the peer's first-listing heights. Emissio describes that exact comparison.
A single observation describes newly started or restarted server list history
and asks for another submission after two minutes, without asserting that the
tester disconnected. This covers the collector's reset after a gap over five
minutes without inferring a reset cause its file does not encode.
