# Changelog

This file follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and versions follow [Semantic Versioning](https://semver.org/).

## [0.2.0] - Unreleased

**This release is breaking.** Follow [UPGRADING.md](UPGRADING.md) before you update.

### Changed

- **Breaking:** requires goa-ai v0.79.2 (was v0.43.5) and Goa v3.31.1. goa-ai's planner, model, stream and storage types changed, so planner code, generated code and runtime setup must change too.
- **Breaking:** the model name goa-ai returns with a reply is now the one sent. For OpenAI and Anthropic calls this can differ from the name v0.1.0 sent. Check custom prices saved under the old name.
- For calls recognized as OpenAI, tokens written to the prompt cache are no longer counted as ordinary input. They are sent in `cacheCreationTokenCount`. The [README](README.md#openai-prompt-caching) says which calls are recognized.
- The stop reasons `max_output_tokens` and `incomplete` are sent as `TOKEN_LIMIT`, and `cancelled` as `CANCELLED`.
- With `CapturePrompts` on, a reply that is not streamed and holds several text blocks can lose the line breaks between them in `outputResponse`, because goa-ai now returns the blocks as one message.
- **Breaking:** an empty or blank key passed in code now records nothing and logs one warning. Before, `REVENIUM_API_KEY` was used in place of an empty one, and `NewMeter` returned an error when there was none. An app that passes `os.Getenv("REVENIUM_API_KEY")` to `WithAPIKey` and forgets the variable now starts and logs the warning. See [UPGRADING.md](UPGRADING.md#8-check-how-you-pass-the-revenium-key).
- **Breaking:** a malformed key no longer makes `NewMeter` return an error. The agent's model calls go on, nothing is recorded, and one warning is logged.
- **Breaking:** with no key in code or in `REVENIUM_API_KEY`, `NewMeter` no longer returns an error. Your app starts, the agent's model calls go on, nothing is recorded, and one warning is logged. See [UPGRADING.md](UPGRADING.md#8-check-how-you-pass-the-revenium-key).
- Spaces and line breaks around a key are removed.

### Added

- OpenAI cache reads and cache writes are sent, in `cacheReadTokenCount` and `cacheCreationTokenCount`.
- Calls made through goa-ai's `PlannerModelClient` can now be metered too, streamed or not. See [Known limits](README.md#known-limits) in the README.
- A failed model call can now be metered: when the error that reaches the middleware carries token counts, it is normally sent with stop reason `ERROR` and a `transactionId` of its own.
- Revenium keys that start with `rev_` are accepted, as well as those that start with `hak_`.

## [0.1.0]

The first tagged version, for goa-ai v0.43.5.

- `MeteringPlanner` meters model calls made through `ModelClient`.
- `MeteringSink` observes tool, workflow and child-run events.
- `MeteringContext` sets metering details for one request.
