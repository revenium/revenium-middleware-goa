# Changelog

This file follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and versions follow [Semantic Versioning](https://semver.org/).

## [0.2.0] - Unreleased

**This release is breaking.** Follow [UPGRADING.md](UPGRADING.md) before you update.

### Changed

- **Breaking:** each recorded model call now normally has a `transactionId` of its own, unless the planner sets one. Before, calls made with the context the planner was given shared the run's ID, and Revenium kept only one of them. **For runs with more than one recorded model call, where calls were dropped this way, recorded calls, tokens and cost go up after you upgrade,** and budgets and alerts may trip sooner. Provider bills do not change. Calls already dropped are not recovered. Answers that your own reply cache gives again with their token counts are now normally recorded as new calls too: see [Known limits](README.md#known-limits).
- **Breaking:** with goa-ai v0.79.2, `traceId` is now normally the top-level run's ID, unless the context holds another trace ID. [Known limits](README.md#known-limits) covers later versions. Before, each planner turn of a top-level run could get a new random one. To find a top-level run by its ID, search by `traceId`, not `transactionId`. With goa-ai v0.79.2, a child run's own ID is no longer sent: find its calls in the top-level run's trace, by agent name.
- **Breaking:** `parentTransactionId` on a child agent's call is now normally the `transactionId` of a call its parent made. Before, it was the parent's run ID. It is left out when the middleware knows no such call.
- **Breaking:** requires goa-ai v0.79.2 (was v0.43.5) and Goa v3.31.1. goa-ai's planner, model, stream and storage types changed, so planner code, generated code and runtime setup must change too.
- **Breaking:** the model name goa-ai returns with a reply is now the one sent. For OpenAI and Anthropic calls this can differ from the name v0.1.0 sent. Check custom prices saved under the old name.
- **Breaking:** `TraceContext` has a new unexported field, so code that fills it without field names no longer compiles. Name the fields, as [UPGRADING.md](UPGRADING.md#9-name-the-fields-of-tracecontext) shows.
- For calls recognized as OpenAI, tokens written to the prompt cache are no longer counted as ordinary input. They are sent in `cacheCreationTokenCount`. The [README](README.md#openai-prompt-caching) says which calls are recognized.
- The stop reasons `max_output_tokens` and `incomplete` are sent as `TOKEN_LIMIT`, and `cancelled` as `CANCELLED`.
- With `CapturePrompts` on, a reply that is not streamed and holds several text blocks can lose the line breaks between them in `outputResponse`, because goa-ai now returns the blocks as one message.

### Added

- OpenAI cache reads and cache writes are sent, in `cacheReadTokenCount` and `cacheCreationTokenCount`.
- Calls made through goa-ai's `PlannerModelClient` can now be metered too, streamed or not. See [Known limits](README.md#known-limits) in the README.
- A failed model call can now be metered: when the error that reaches the middleware carries token counts, it is normally sent with stop reason `ERROR`.

## [0.1.0]

The first tagged version, for goa-ai v0.43.5.

- `MeteringPlanner` meters model calls made through `ModelClient`.
- `MeteringSink` observes tool, workflow and child-run events.
- `MeteringContext` sets metering details for one request.
