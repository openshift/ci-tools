# pj-rehearse webhook admission

New pull request comments containing only `/pj-rehearse ack` or `/pj-rehearse skip`
commands use two dedicated execution slots per process, independent of the regular
handler capacity and queue. Each admitted comment checks PR trust and applies the
acknowledgement label at most once, even if the comment contains multiple such
commands. The fast path skips the generic processing reply and still reports a
`needs-ok-to-test` rejection. Mixed comments and commands in pull request bodies
use the regular dispatcher. Commands in a mixed comment retain their order.

If both dedicated slots are busy, the request is dropped immediately without
queueing or calling GitHub. The service logs the drop and increments
`pj_rehearse_handler_requests_dropped_total{reason="acknowledgement_capacity_full"}`.

Both paths use `--handler-timeout-minutes` and the shared in-flight and timeout
metrics. A timeout stops the dispatcher from waiting for the handler. It does not
cancel an API call or release the slot. The handler retains its slot and remains
counted as in flight until it returns.
