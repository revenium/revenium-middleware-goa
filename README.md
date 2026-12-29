# Revenium Metering Middleware for goa-ai

![Revenium Labs](https://img.shields.io/badge/Revenium-Labs-6f42c1?style=for-the-badge)
![Status: Beta](https://img.shields.io/badge/status-beta%20(best--effort)-f0a020?style=for-the-badge)

> ### 🧪 This is a Revenium Labs project
> **Revenium Labs** projects are field-developed, best-effort solutions. They are working,
> beta-quality software, built to solve real customer problems and shared in the open. They are
> **not** part of Revenium's officially supported products.
>
> - It works and solves a real problem, but may need adaptation to fit your exact environment.
> - It's provided as-is, without the versioned-release guarantees, SLAs, or formal support
>   that back our core products.
> - We welcome your issues, feedback, and PRs, and **we're happy to work with you** to make it
>   fit your use case. [Come talk to us on Discord](https://discord.gg/J2DbmjZ2nA).
>
> → **[What is Revenium Labs?](https://github.com/revenium/.github/blob/main/LABS.md)**

Metering middleware for the [goa-ai](https://goa.design/goa-ai/) agent framework. Captures LLM completion metrics (tokens, timing, model) and agent activity (tool calls, workflow phases) and sends them asynchronously to the Revenium metering API.

## Installation

```bash
go get github.com/revenium/revenium-middleware-goa
```

### Upgrading from v0.1.0

v0.2.0 is a breaking release. It needs goa-ai v0.79.2, and your planner code, generated code and runtime setup must change with it. Follow [UPGRADING.md](UPGRADING.md) before you update. To stay where you are, use `go get github.com/revenium/revenium-middleware-goa@v0.1.0`.

**Recorded usage rises.** v0.1.0 sent the run's ID as the `transactionId` of every call it recorded that used the context your planner was given. Revenium stores one record for each ID, so only one of those calls was kept. Now each recorded call normally gets a random ID of its own, unless your planner sets one. For runs with more than one recorded model call, where calls were dropped this way, recorded calls, tokens and cost go up after you upgrade, and budgets and alerts may trip sooner. Your provider bills do not change. Calls that were already dropped are not recovered.

### Import

Import it in your Go code:

```go
import (
    revenium "github.com/revenium/revenium-middleware-goa"
)
```

## Environment Variables

| Variable | Required | Description |
|---|---|---|
| `REVENIUM_API_KEY` | Yes | Revenium API key (must start with `hak_`) |
| `REVENIUM_METERING_BASE_URL` | No | Revenium metering API base URL (default: `https://api.revenium.ai`) |
| `REVENIUM_BASE_URL` | No | Alias for `REVENIUM_METERING_BASE_URL` |
| `REVENIUM_ENVIRONMENT` | No | Deployment environment (e.g., `production`, `staging`) |
| `REVENIUM_SQUAD` | No | Override for the squad/service-group identifier |
| `REVENIUM_SUBSCRIPTION_ID` | No | Subscription identifier for Revenium correlation |
| `REVENIUM_PRODUCT_NAME` | No | Product name for Revenium correlation |
| `REVENIUM_SUBSCRIBER_ID` | No | Subscriber/end-user identifier |
| `REVENIUM_SUBSCRIBER_EMAIL` | No | Subscriber email address |

When both `REVENIUM_BASE_URL` and `REVENIUM_METERING_BASE_URL` are set, `REVENIUM_BASE_URL` takes precedence. Programmatic options always override environment variables.

## Quick Start

```bash
export REVENIUM_API_KEY="hak_your_key_here"
export REVENIUM_METERING_BASE_URL="https://your-revenium-instance.example.com"
export OPENAI_API_KEY="sk-..."
go run ./main.go
```

## Usage

### 1. Create a Meter

```go
import revenium "github.com/revenium/revenium-middleware-goa"

meter, err := revenium.NewMeter(
    revenium.WithAPIKey(os.Getenv("REVENIUM_API_KEY")),
    revenium.WithEnvironment("production"),
)
if err != nil {
    panic(err)
}
defer meter.Flush()
```

If `REVENIUM_API_KEY` is set in the environment, you can omit the `WithAPIKey` option — the middleware reads it automatically.

You can also set the base URL and subscriber metadata programmatically:

```go
meter, err := revenium.NewMeter(
    revenium.WithBaseURL("https://your-revenium-instance.example.com"),
    revenium.WithSubscriptionID("sub-456"),
    revenium.WithProductName("Free Trial"),
    revenium.WithSubscriber("user-123", "user@example.com"),
    revenium.WithSubscriberCredential("Production Key", "pk-abc123"),
)
```

### 2. Wrap Planners with MeteringPlanner

Wrap each agent's planner to intercept LLM calls and capture token usage, timing, and model metadata:

```go
cfg := assistant.AssistantAgentConfig{
    Planner: &revenium.MeteringPlanner{
        Inner:    myPlanner,
        Meter:    meter,
        AgentID:  "demo.assistant",
        Provider: "OpenAI",
    },
}

err := assistant.RegisterAssistantAgent(ctx, rt, cfg)
```

The `AgentID` is used for squad auto-detection (the prefix before the first `.` becomes the squad name). For example, `"demo.assistant"` produces squad `"demo"`. Override this with `WithSquad` or `REVENIUM_SQUAD`.

To capture system prompts, input messages, and output responses in metering payloads, set `CapturePrompts: true`:

```go
Planner: &revenium.MeteringPlanner{
    Inner:          myPlanner,
    Meter:          meter,
    AgentID:        "demo.assistant",
    Provider:       "OpenAI",
    CapturePrompts: true,
},
```

This fills the `systemPrompt`, `inputMessages`, and `outputResponse` fields from the call's plain text. A field can be missing or incomplete, for example when a call fails or a reply has citations. Disabled by default since prompts may contain sensitive data.

### 3. Wrap the Stream Sink with MeteringSink

Wrap the stream sink to observe tool calls, workflow phases, and child agent runs:

```go
rt := runtime.New(
    inmem.New(),
    runtime.WithStream(&revenium.MeteringSink{
        Inner: &ConsoleSink{},
        Meter: meter,
    }, stream.RuntimeHostProfile()),
)
```

`inmem` is `goa.design/goa-ai/runtime/agent/storage/inmem`, a store for local work and tests. In production pass your own `storage.Store`. `stream.RuntimeHostProfile()` sends every event to your sink. These events are private, because they can hold model thinking and provider data, so choose what to pass on before anything reaches a browser.

### Full Example

See the [worked example](UPGRADING.md#planner-after) in `UPGRADING.md`: a planner and a runtime with both integration points wired in.

## What Gets Metered

### MeteringPlanner (LLM completions)

The middleware sends a payload to `POST {baseURL}/meter/v2/ai/completions` for model calls your planner makes through `ModelClient` or `PlannerModelClient`, streamed or not. A streamed call is sent at most once, after it ends, and only if the middleware received token counts for it. With `ModelClient` that happens when the stream is closed. See [Known limits](#known-limits). The payload contains, among other fields:

- **model**: the model name goa-ai returns with the reply. If there is none, the request's `Model`, then `ModelName`, then the ID the client is registered under
- **provider**: the `Provider` you set, or `unknown`
- **inputTokenCount** / **outputTokenCount** / **totalTokenCount**: token counts
- **cacheReadTokenCount** / **cacheCreationTokenCount**: tokens read from and written to the provider's prompt cache
- **requestDuration**: wall-clock latency in milliseconds
- **stopReason**: why the reply ended
- **transactionId**: the ID of this one call
- **traceId**: the ID that groups the calls of a run. See [Agent Interaction Tracking](#agent-interaction-tracking)
- **environment**: deployment metadata

If a call fails and the error that reaches the middleware carries token counts, the call is normally sent with `stopReason` `ERROR`. [Known limits](#known-limits) lists an exception for `ModelClient`. If the error carries no counts, nothing is sent for it, apart from counts a `ModelClient` stream had already received.

#### OpenAI prompt caching

OpenAI includes cached tokens in its input count. For OpenAI calls the middleware sends:

| Field | Value |
|---|---|
| `inputTokenCount` | Input tokens, including cache reads, without cache writes |
| `cacheReadTokenCount` | Cache reads |
| `cacheCreationTokenCount` | Cache writes |
| `totalTokenCount` | All input tokens plus output tokens |

For example, OpenAI reports 2,000 input tokens, of which 1,500 were written to the cache, and 100 output tokens. The payload has input 500, cache writes 1,500, output 100 and total 2,100.

A call follows these rules when `Provider` contains `openai`, or when the model name is `openai` or starts with `gpt-`, `chatgpt-`, `codex-` or `o` and a digit, with or without `openai/` or `ft:` in front. Set `Provider` to be sure. It does not when `Provider` contains `bedrock`, or when the model name contains `claude` or `grok`. For Azure OpenAI set `Provider` to `azure-openai`, so that a deployment with a name of its own is recognized. For all other calls the input, output and cache counts are sent as goa-ai reports them, and the total is input plus output.

#### Known limits

- With goa-ai v0.79.2, a streamed call through `PlannerModelClient` is recorded only if it finishes, or if goa-ai returns an error that carries token counts. At that version, a call that is cancelled or loses its connection usually carries no counts in its error, so it is not recorded, even if some counts had already arrived. Through `ModelClient`, the counts received up to that point are recorded.
- With goa-ai v0.89.0 or later, a `PlannerModelClient` reply that stops because the context window is full is not recorded.
- A reply that only goa-ai's last check refuses keeps its ordinary stop reason through `ModelClient`. Through `PlannerModelClient` it is sent as `ERROR`. The counts are the same.
- With `CapturePrompts` on and a goa-ai history policy, `PlannerModelClient` records the messages your planner passed in. `ModelClient` records the messages left after the policy is applied.
- goa-ai does not report how long OpenAI keeps a cache write, so the payload does not say.
- The OpenAI rules above are not applied when `Provider` contains `bedrock`. OpenAI models on Amazon Bedrock are then sent with goa-ai's input, output and cache counts, and a total of input plus output.
- With goa-ai v0.89.0 or later, a run's ID no longer contains its parent's. An agent called by a child agent, on a `Meter` that does not know that child, gets the child's run ID as its `traceId`.
- If one `MeteringPlanner` wraps another, both send each call, normally with the same `transactionId`, so an organization that receives both stores the call once. With only one `MeteringPlanner`, the same happens when a metered model client of your own calls another metered client. This normally also holds when your code between the two closes a stream late. In both setups, your code between the two can still cause two kinds of problem in an organization that receives both:
  - **Two calls stored as one.** This can happen when it makes one metered call and one call to an unmetered client, for example because one replaces the other. It does not matter which call comes first. The two can be stored as one when:
    - it drops the answer of the metered call, or part of it, and uses the answer of the unmetered call,
    - it drops the answer of the metered call, and the unmetered call fails with exactly the same token counts, or
    - both calls fail, and it returns both errors with the metered call's error first, as in `errors.Join(meteredErr, unmeteredErr)`, or wraps only the metered call's error.

    To avoid all three, make both calls with metered clients, and return their errors as you got them. If both succeed, use the answer of the later call: if you use the earlier one, the later call can be stored with the earlier call's token counts.

    For the last one it is also enough to return both errors as you got them with the unmetered call's error first, as in `errors.Join(unmeteredErr, meteredErr)`. It may not be enough if both calls have exactly the same token counts: then only one of them can be recorded. Putting it first needs an unmetered error that carries its own call's token counts: if it has none, nothing is sent for that call. If you add them yourself with goa-ai's `model.RetainUsage`, put them on the unmetered call's own error, not on an error that wraps the metered call's. If several unmetered calls fail, only the one whose error is first is recorded.

    In other cases, a metered call that fails with token counts is normally kept apart from the call that replaces it.
  - **One call stored twice.** This can happen when:
    - it starts the call with a context that was not made from the one it was given for that call. Examples are the context your planner was given, and a new context into which it copies the fields of the `TraceContext` one by one. Pass on the context of the call itself. To leave a deadline or a cancellation behind, use `context.WithoutCancel(ctx)` on that context.
    - it hides or replaces the error of a failed call, or changes its token counts, for example when it wraps that error with `model.RetainUsage` and other counts. Return that error as it is, or wrap it with `%w`.
    - it keeps the errors of earlier failed calls and returns them together with the error of a later one, oldest first. Return only the error of the later call, or put it first.
    - it sends token counts of its own, for example while several metered streams are open and one of them is read later. Do not send counts of your own.
- If a model client of your own keeps a reply cache and gives a saved answer again with its token counts, that answer is recorded as a new call, and its tokens and cost are counted again. One `MeteringPlanner` is enough for this. Leave the token counts out of saved answers. A saved answer that is streamed is then not recorded, but one that is not streamed is still stored as one call with zero tokens and zero cost. To record nothing, look in the cache before you call the metered client.
- If two nested planners send to different Revenium organizations, a child agent's `parentTransactionId` can name a call that only one of the organizations has.
- If code below a metered client (for example a model client of your own) makes another metered call and passes on the context it was given, the two calls can be sent with one `transactionId`, and an organization that receives both then stores only one of them. If it is a separate call, start it from the context your planner was given instead. If one call replaces the other, follow the advice under "Two calls stored as one" above. If your code only forwards the call to the metered client, always pass on the context it was given. Otherwise, even with only one `MeteringPlanner`, one call can be sent with two IDs and stored twice.

### MeteringSink (observability events)

Logs tool start/end, workflow phase transitions, child run links, and usage events at debug level. Enable debug logging with `WithDebug(true)` or inspect events in your own sink.

## Agent Interaction Tracking

When agents call other agents (e.g., `demo.assistant` delegates to `weather.forecaster`), the middleware automatically correlates all metering payloads across the agent chain:

- **`traceId`**: groups the calls of a run with those of the agents it calls. With goa-ai v0.79.2 it is the `RunID` of the top-level run, so search for that ID to find the run. If the context that goa-ai passes to the planner already holds a trace ID, set with `WithTraceContext`, that one is used instead. A workflow engine that runs planners in another process passes it on only if you set that up. Do not use `/`, `\`, `%` or `;` in run IDs: Revenium stores the calls, but cannot open a trace whose ID contains one of them. If your run IDs need them, set a trace ID of your own with `WithTraceContext`.
- **`transactionId`**: the ID of one model call. The middleware makes a new random one for each call it records, and keeps it when it has to send the same payload again. If your planner gives a call a context with a non-empty `TransactionID` other than the run ID, that value is normally sent instead. A call sent with `stopReason` `ERROR` normally gets a random ID. Use a different value for each call, because Revenium stores one record for each ID.
- **`parentTransactionId`**: sent for a child agent. It is the `transactionId` of the last call of the parent run that this `Meter` had recorded before this turn of the child began. With nested `MeteringPlanner`s it can come from the `Meter` of any of them. It is left out when no such call is known.

The middleware reads these IDs from the context your planner passes to the model call, so pass on the context your planner was given. A model client of your own that only forwards a call to a metered client must pass on the context it was itself given. See [Known limits](#known-limits). A call made with a context that has no `TraceContext` still gets a `transactionId`, but no `traceId`.

For a query like "What's the weather in Paris?", with one model call in each turn. The IDs in this example are made up. The top-level run has the ID `run-1`.

| Agent | traceId | transactionId | parentTransactionId |
|---|---|---|---|
| demo.assistant (PlanStart) | `run-1` | `call-a` | _(empty)_ |
| weather.forecaster (PlanStart) | `run-1` | `call-b` | `call-a` |
| demo.assistant (PlanResume) | `run-1` | `call-c` | _(empty)_ |

This is handled automatically by `MeteringPlanner` and `MeteringSink`:

1. **MeteringPlanner** uses the trace ID in the context if there is one. If not, it checks `run.Context.ParentRunID`. A top-level run uses its own run ID as the trace ID. A child run looks up its parent's trace ID in the `Meter`. If it finds none, it uses the top-level run's ID, which with goa-ai v0.79.2 it works out from its parent's run ID. See [Known limits](#known-limits) for later versions.
2. **MeteringSink** removes a run's entries from its own `Meter` when it receives the event that the run completed, failed or was canceled. If the context holds a trace ID when a child run is linked, it also stores that ID for the child.

This needs no extra setup when both agents use `MeteringPlanner`. If a child agent runs in another process or with another `Meter`, its calls still get the top-level run's ID as `traceId` with goa-ai v0.79.2, but not a trace ID that only the parent's context held. Their `parentTransactionId` can then be missing, or name an earlier call of the parent. It can also be missing when a run continues after it waited for outside input.

When goa-ai continues a run that stopped to wait for outside input, it starts a new run with a new ID. Unless the context holds a trace ID, the continued top-level run has a `traceId` of its own.

## Per-Request Configuration

For multi-tenant applications where metering metadata varies per request, use `MeteringContext` to set organization, subscription, product, and subscriber information dynamically:

```go
handleRequest := func(ctx context.Context, userID, subscriptionID string) error {
    // Set per-request metering metadata
    ctx = revenium.ContextWithMetering(ctx,
        revenium.WithSubscriberInfo(userID, "user@example.com"),
        revenium.WithSubscription(subscriptionID),
        revenium.WithProduct("Enterprise"),
        revenium.WithOrganization("Acme Corp"),
    )

    // Pass ctx to agent - metering payloads will use these values
    _, err := client.Run(ctx, "session-1", messages, runtime.WithRunID(uuid.NewString()))
    return err
}
```

`uuid` is `github.com/google/uuid`. Give each run a new, unique ID, and reuse one only to retry the same request.

You can also set subscriber credentials:

```go
ctx = revenium.ContextWithMetering(ctx,
    revenium.WithSubscriberInfo("user-123", "user@example.com"),
    revenium.WithSubscriberCredentialInfo("API Key", "pk-abc123"),
)
```

Or build a `MeteringContext` manually:

```go
mc := revenium.NewMeteringContext(
    revenium.WithOrganization("Acme Corp"),
    revenium.WithSubscription("sub-456"),
)
ctx = revenium.WithMeteringContext(ctx, mc)
```

## Configuration Precedence

1. Payload field already set explicitly
2. `MeteringContext` from request context (per-request config)
3. Programmatic options (`WithAPIKey`, `WithBaseURL`, etc.)
4. Environment variables (`REVENIUM_API_KEY`, `REVENIUM_METERING_BASE_URL`, etc.)
5. Defaults (`https://api.revenium.ai`)

## Design

- **Fire-and-forget async** — Metering never blocks agent execution
- **WaitGroup flush** — `defer meter.Flush()` ensures all metering completes before exit
- **3 retries with exponential backoff** — 1s, 2s, 4s between attempts
- **PlannerContext wrapping** — Intercepts `ModelClient()` and `PlannerModelClient()` to inject metering transparently
- **Trace propagation**: within a planner turn the trace ID travels in `context.Context`. A child run finds it through the `Meter` or, with goa-ai v0.79.2, works it out from its parent's run ID
- **Standalone package** — All code under `revenium/` with no imports from `gen/` or main
