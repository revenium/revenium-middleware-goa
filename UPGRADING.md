# Upgrading from v0.1.0 to v0.2.0

v0.2.0 is a breaking release. It moves the middleware from goa-ai v0.43.5 to v0.79.2, and goa-ai changed its planner, model and storage types between those versions. Your own planner code, your generated code and your runtime setup have to move with it.

What you get for it: the middleware can now meter OpenAI cache reads and cache writes, and calls made through goa-ai's newer `PlannerModelClient`. It also normally records every model call of a run that it can meter, not just one. See [Known limits](#known-limits).

This guide covers planner and metering code. goa-ai has more changes than these. Read its own guide too: [Preview upgrade guide](https://github.com/goadesign/goa-ai/blob/v0.79.2/docs/runtime.md#preview-upgrade-guide).

## Before you start

1. **Finish or cancel every unfinished workflow** that the old version started. The new goa-ai runtime rejects their saved input. If some must go on, keep them on their old workers.
2. **Back up your session and run records.** goa-ai replaced its session and run-log stores with one store, and records saved in the old layout may need converting. Its guide lists the conversions.
3. **Plan for no way back if you use goa-ai's tool registry.** goa-ai does not support going back to an older registry once traffic on the new one has started.
4. **Deploy workers, generated code and callers together.** goa-ai does not support a mix of old and new processes.

## Steps

### 1. Update the modules and generate again

```bash
go get github.com/revenium/revenium-middleware-goa@v0.2.0
go get goa.design/goa-ai@v0.79.2 goa.design/goa/v3@v3.31.1
go get goa.design/goa/v3/cmd/goa@v3.31.1
go run goa.design/goa/v3/cmd/goa gen <your module>/design
go mod tidy
```

### 2. Change planner code

| v0.1.0 (goa-ai v0.43.5) | v0.2.0 (goa-ai v0.79.2) |
|---|---|
| `in.ToolResults` | `in.ToolOutputs`. `Result` is now JSON bytes, not a decoded value |
| `result.Error` | `output.Failure`, with the message in `output.Failure.Error.Message` |
| `resp.ToolCalls` (a field) | `resp.ToolCalls()` (a method) |
| `planner.ToolRequest{..., ToolCallID: call.ID}` | `planner.ToolRequestFromModelCall(call)`, which returns the request and an error |
| `chunk.Type`, `chunk.Message` | A type switch on the chunk: `model.TextChunk`, `model.ToolCallChunk` and so on |
| `in.Events.AssistantChunk(...)`, `PlanResult.Streamed` | Gone. Stream with `PlannerModelClient` (step 3) |
| `model.ToolDefinition{..., InputSchema: ...}` | `in.Agent.AdvertisedToolDefinitions()` for the agent's own tools |
| `Specs` in a generated toolset package (a variable) | `Specs()` (a function) |
| A tool executor takes `*planner.ToolRequest` and returns `*planner.ToolResult` | It takes `*runtime.ToolCall` and returns `*runtime.ToolExecutionResult`. Wrap the result in `runtime.Executed(...)` |

The `summary.ToolCalls` you get from a `PlannerModelClient` stream are already planner requests. Return them as they are.

If a model reply ends the run, return the message goa-ai gave you: the last entry of `resp.Content`, or `summary.FinalResponse()` for a stream. Do not rebuild or edit it: goa-ai can fail the run if you do.

**Name a model in every request.** Set `Model` or `ModelClass` on each `model.Request`. A request with neither compiles, then panics when it runs, which can stop your whole process.

### 3. Choose a client for each call

- **`PlannerModelClient`** has a `Stream` method that sends text to your stream sink as the model writes it, so use it when users watch the answer appear. The client accepts one call per planner turn, and your planner must return the result of that call.
- **`ModelClient`** is for any other call in the same turn. It does not send text to the stream sink as it arrives. When you stream with it, read until `io.EOF` before you close the stream, or let `planner.ConsumeStream(ctx, stream)` do both.

The middleware can meter both. See [Known limits](#known-limits).

### 4. Change the runtime setup

- `runtime.New` takes a store as its first argument. For local work use `runtime/agent/storage/inmem`. goa-ai's MongoDB session and run-log packages are gone, so a production application supplies its own `storage.Store`.
- `runtime.WithStream` takes a profile that selects which events the sink receives. `stream.RuntimeHostProfile()` selects all of them. **These events are private:** they can hold model thinking and provider data. Choose what to pass on before anything reaches a browser.
- `rt.CreateSession` is gone. Create sessions in your store. With the in-memory store: `store.CreateSession(ctx, "session-1", time.Now())`.
- A run in a session needs an ID: pass `runtime.WithRunID(...)` to `Run` or `Start`. **Use a new, unique ID for each run,** for example `uuid.NewString()` from `github.com/google/uuid`. Reuse an ID only to retry the same request. While the workflow engine can still find the first run, the same request returns that run, and a different request returns a "workflow start conflict" error.

### 5. OpenAI only

- **If you pass in your own OpenAI client,** it is now the official SDK, `github.com/openai/openai-go/v3`, and goa-ai calls the Responses API through it. If you use `openai.NewFromAPIKey`, the arguments are the same.

  ```go
  sdk := openaisdk.NewClient(option.WithAPIKey(os.Getenv("OPENAI_API_KEY")))
  client, err := openai.New(openai.Options{Client: &sdk.Responses, DefaultModel: modelName})
  ```

- **Remove any `Cache` policy from agents that use OpenAI.** goa-ai's OpenAI client returns an error for a request that asks for a cache checkpoint.

### 6. Set `Provider`

Set `Provider` on each `MeteringPlanner`, for example `"OpenAI"` or `"Anthropic"`. For Azure OpenAI use `"azure-openai"`. The middleware uses it, with the model name, to tell which calls follow OpenAI's cache rules. See [OpenAI prompt caching](README.md#openai-prompt-caching).

### 7. Check prices saved under the old model name

The model name goa-ai returns with a reply is now the one that is sent. For OpenAI and Anthropic calls, v0.1.0 sent the name in your request, then `ModelName`, then the ID you registered the client under. So a call that was sent as `openai` can now be sent under its full model name. For Azure OpenAI it is the name Azure returns.

If you saved a custom price, a filter or an alert in Revenium under the old name, add the new name.

### 8. Expect higher recorded usage

v0.1.0 sent the run's ID as the `transactionId` of every call it recorded that used the context your planner was given. Revenium stores one record for each ID, so only one of those calls was kept. Now each recorded call normally gets a random ID of its own, unless your planner sets one. For runs with more than one recorded model call, where calls were dropped this way, recorded calls, tokens and cost go up after you upgrade, and budgets and alerts may trip sooner. Your provider bills do not change. Calls that were already dropped are not recovered.

If a model client of your own gives saved answers from a reply cache together with their token counts, each one is now normally recorded as a new call. v0.1.0 usually hid this, because calls that shared the run's ID were stored once. [Known limits](README.md#known-limits) in the README says how to avoid it.

To find a top-level run by its ID in Revenium, search by `traceId`, not `transactionId`. If the context your planner is given already holds a trace ID, set with `WithTraceContext`, search for that one instead. With goa-ai v0.79.2, a child run's own ID is no longer sent: find its calls in the top-level run's trace, by agent name. Records sent by v0.1.0 keep the run ID as their `transactionId`.

Do not use `/`, `\`, `%` or `;` in run IDs: Revenium stores the calls, but cannot open a trace whose ID contains one of them. If your run IDs need them, set a trace ID of your own with `WithTraceContext`. A workflow engine that runs planners in another process passes that trace ID on only if you set that up.

If your own code also sends these calls to Revenium with the run ID as `transactionId`, remove it, or they can be counted twice.

### 9. Name the fields of `TraceContext`

`TraceContext` has a new unexported field, so code that fills it without field names no longer compiles and must name the fields:

```go
tc := &revenium.TraceContext{"trace-1", "Support", "agent", "", "", ""}                     // before
tc := &revenium.TraceContext{TraceID: "trace-1", TraceName: "Support", TraceType: "agent"} // after
```

## Known limits

- With goa-ai v0.79.2, a streamed call through `PlannerModelClient` is recorded only if it finishes, or if goa-ai returns an error that carries token counts. At that version, a call that is cancelled or loses its connection usually carries no counts in its error, so it is not recorded, even if some counts had already arrived. Through `ModelClient`, the counts received up to that point are recorded.
- Other limits are in the [README](README.md#known-limits).

## Staying on v0.1.0

```bash
go get github.com/revenium/revenium-middleware-goa@v0.1.0
```

v0.1.0 needs goa-ai v0.43.5. It does not build with goa-ai v0.62.0 or later.

## Worked example

A weather assistant with one tool. The planner asks the model which tool to call, then streams the answer.

### Planner, before

```go
package planner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"goa.design/goa-ai/runtime/agent/model"
	"goa.design/goa-ai/runtime/agent/planner"

	"example.com/assistant/gen/weather/toolsets/lookup"
)

type Planner struct {
	ClientID string
	Model    string
}

func (p *Planner) PlanStart(ctx context.Context, in *planner.PlanInput) (*planner.PlanResult, error) {
	client, ok := in.Agent.ModelClient(p.ClientID)
	if !ok {
		return nil, errors.New("model client is not registered")
	}
	resp, err := client.Complete(ctx, p.request(in.Messages))
	if err != nil {
		return nil, err
	}
	if len(resp.ToolCalls) == 0 {
		return &planner.PlanResult{
			FinalResponse: &planner.FinalResponse{Message: &resp.Content[len(resp.Content)-1]},
		}, nil
	}
	calls := make([]planner.ToolRequest, 0, len(resp.ToolCalls))
	for _, call := range resp.ToolCalls {
		calls = append(calls, planner.ToolRequest{
			Name:       call.Name,
			Payload:    call.Payload,
			ToolCallID: call.ID,
		})
	}
	return &planner.PlanResult{ToolCalls: calls}, nil
}

func (p *Planner) PlanResume(ctx context.Context, in *planner.PlanResumeInput) (*planner.PlanResult, error) {
	for _, result := range in.ToolResults {
		if result.Error != nil {
			return nil, fmt.Errorf("%s failed: %s", result.Name, result.Error.Message)
		}
	}
	client, ok := in.Agent.ModelClient(p.ClientID)
	if !ok {
		return nil, errors.New("model client is not registered")
	}
	req := p.request(in.Messages)
	req.Stream = true
	stream, err := client.Stream(ctx, req)
	if err != nil {
		return nil, err
	}
	defer stream.Close()

	var answer strings.Builder
	for {
		chunk, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		if chunk.Type != model.ChunkTypeText || chunk.Message == nil {
			continue
		}
		for _, part := range chunk.Message.Parts {
			if text, ok := part.(model.TextPart); ok {
				answer.WriteString(text.Text)
				in.Events.AssistantChunk(ctx, text.Text)
			}
		}
	}
	return &planner.PlanResult{
		FinalResponse: &planner.FinalResponse{Message: &model.Message{
			Role:  model.ConversationRoleAssistant,
			Parts: []model.Part{model.TextPart{Text: answer.String()}},
		}},
		Streamed: true,
	}, nil
}

func (p *Planner) request(messages []*model.Message) *model.Request {
	tools := make([]*model.ToolDefinition, 0, len(lookup.Specs))
	for _, spec := range lookup.Specs {
		tools = append(tools, &model.ToolDefinition{
			Name:        string(spec.Name),
			Description: spec.Description,
			InputSchema: spec.Payload.Schema,
		})
	}
	return &model.Request{Model: p.Model, MaxTokens: 1000, Messages: messages, Tools: tools}
}
```

### Planner, after

```go
package planner

import (
	"context"
	"errors"
	"fmt"

	"goa.design/goa-ai/runtime/agent/model"
	"goa.design/goa-ai/runtime/agent/planner"
)

type Planner struct {
	ClientID string
	Model    string
}

func (p *Planner) PlanStart(ctx context.Context, in *planner.PlanInput) (*planner.PlanResult, error) {
	client, ok := in.Agent.ModelClient(p.ClientID)
	if !ok {
		return nil, errors.New("model client is not registered")
	}
	resp, err := client.Complete(ctx, p.request(in.Agent, in.Messages))
	if err != nil {
		return nil, err
	}
	modelCalls := resp.ToolCalls()
	if len(modelCalls) == 0 {
		return &planner.PlanResult{
			FinalResponse: &planner.FinalResponse{Message: &resp.Content[len(resp.Content)-1]},
		}, nil
	}
	calls := make([]planner.ToolRequest, 0, len(modelCalls))
	for _, modelCall := range modelCalls {
		call, err := planner.ToolRequestFromModelCall(modelCall)
		if err != nil {
			return nil, err
		}
		calls = append(calls, call)
	}
	return &planner.PlanResult{ToolCalls: calls}, nil
}

func (p *Planner) PlanResume(ctx context.Context, in *planner.PlanResumeInput) (*planner.PlanResult, error) {
	for _, output := range in.ToolOutputs {
		if output.Failure != nil {
			return nil, fmt.Errorf("%s failed: %s", output.Name, output.Failure.Error.Message)
		}
	}
	client, ok := in.Agent.PlannerModelClient(p.ClientID)
	if !ok {
		return nil, errors.New("model client is not registered")
	}
	req := p.request(in.Agent, in.Messages)
	req.Stream = true
	summary, err := client.Stream(ctx, req)
	if err != nil {
		return nil, err
	}
	if len(summary.ToolCalls) > 0 {
		return &planner.PlanResult{ToolCalls: summary.ToolCalls}, nil
	}
	return &planner.PlanResult{FinalResponse: summary.FinalResponse()}, nil
}

func (p *Planner) request(agent planner.PlannerContext, messages []*model.Message) *model.Request {
	return &model.Request{
		Model:     p.Model,
		MaxTokens: 1000,
		Messages:  messages,
		Tools:     agent.AdvertisedToolDefinitions(),
	}
}
```

### Runtime setup, before

```go
package app

import (
	"context"

	revenium "github.com/revenium/revenium-middleware-goa"
	"goa.design/goa-ai/runtime/agent/model"
	goaplanner "goa.design/goa-ai/runtime/agent/planner"
	"goa.design/goa-ai/runtime/agent/runtime"
	"goa.design/goa-ai/runtime/agent/stream"

	"example.com/assistant/gen/weather/agents/assistant"
	"example.com/assistant/gen/weather/toolsets/lookup"
	"example.com/assistant/planner"
)

func NewRuntime(ctx context.Context, meter *revenium.Meter, sink stream.Sink, client model.Client, provider, modelName string) (*runtime.Runtime, error) {
	rt := runtime.New(
		runtime.WithStream(&revenium.MeteringSink{Inner: sink, Meter: meter}),
	)
	if err := rt.RegisterModel("main", client); err != nil {
		return nil, err
	}
	if err := assistant.RegisterAssistantAgent(ctx, rt, assistant.AssistantAgentConfig{
		Planner: &revenium.MeteringPlanner{
			Inner:    &planner.Planner{ClientID: "main", Model: modelName},
			Meter:    meter,
			AgentID:  "weather.assistant",
			Provider: provider,
		},
	}); err != nil {
		return nil, err
	}
	return rt, assistant.RegisterUsedToolsets(ctx, rt,
		assistant.WithLookupExecutor(runtime.ToolCallExecutorFunc(forecast)))
}

func forecast(_ context.Context, _ *runtime.ToolCallMeta, call *goaplanner.ToolRequest) (*goaplanner.ToolResult, error) {
	return &goaplanner.ToolResult{
		Name:   call.Name,
		Result: &lookup.ForecastResult{Summary: "Sunny, 24 degrees"},
	}, nil
}
```

### Runtime setup, after

```go
package app

import (
	"context"

	revenium "github.com/revenium/revenium-middleware-goa"
	"goa.design/goa-ai/runtime/agent/model"
	goaplanner "goa.design/goa-ai/runtime/agent/planner"
	"goa.design/goa-ai/runtime/agent/runtime"
	"goa.design/goa-ai/runtime/agent/storage"
	"goa.design/goa-ai/runtime/agent/stream"

	"example.com/assistant/gen/weather/agents/assistant"
	"example.com/assistant/gen/weather/toolsets/lookup"
	"example.com/assistant/planner"
)

func NewRuntime(ctx context.Context, store storage.Store, meter *revenium.Meter, sink stream.Sink, client model.Client, provider, modelName string) (*runtime.Runtime, error) {
	rt := runtime.New(store,
		runtime.WithStream(&revenium.MeteringSink{Inner: sink, Meter: meter}, stream.RuntimeHostProfile()),
	)
	if err := rt.RegisterModel("main", client); err != nil {
		return nil, err
	}
	if err := assistant.RegisterAssistantAgent(ctx, rt, assistant.AssistantAgentConfig{
		Planner: &revenium.MeteringPlanner{
			Inner:    &planner.Planner{ClientID: "main", Model: modelName},
			Meter:    meter,
			AgentID:  "weather.assistant",
			Provider: provider,
		},
	}); err != nil {
		return nil, err
	}
	return rt, assistant.RegisterUsedToolsets(ctx, rt,
		assistant.WithLookupExecutor(runtime.ToolCallExecutorFunc(forecast)))
}

func forecast(_ context.Context, _ *runtime.ToolCallMeta, call *runtime.ToolCall) (*runtime.ToolExecutionResult, error) {
	return runtime.Executed(&goaplanner.ToolResult{
		Name:   call.Name,
		Result: &lookup.ForecastResult{Summary: "Sunny, 24 degrees"},
	}), nil
}
```

### Starting a run, before

```go
package docs

import (
	"context"

	revenium "github.com/revenium/revenium-middleware-goa"
	"goa.design/goa-ai/runtime/agent/api"
	"goa.design/goa-ai/runtime/agent/model"
	"goa.design/goa-ai/runtime/agent/stream"

	"example.com/assistant/app"
	"example.com/assistant/gen/weather/agents/assistant"
)

func Ask(ctx context.Context, meter *revenium.Meter, sink stream.Sink, client model.Client, messages []*model.Message) (*api.RunOutput, error) {
	rt, err := app.NewRuntime(ctx, meter, sink, client, "Anthropic", "claude-sonnet-4-5")
	if err != nil {
		return nil, err
	}
	if _, err := rt.CreateSession(ctx, "session-1"); err != nil {
		return nil, err
	}
	return assistant.NewClient(rt).Run(ctx, "session-1", messages)
}
```

### Starting a run, after

```go
package docs

import (
	"context"
	"time"

	"github.com/google/uuid"
	revenium "github.com/revenium/revenium-middleware-goa"
	"goa.design/goa-ai/runtime/agent/api"
	"goa.design/goa-ai/runtime/agent/model"
	"goa.design/goa-ai/runtime/agent/runtime"
	"goa.design/goa-ai/runtime/agent/storage/inmem"
	"goa.design/goa-ai/runtime/agent/stream"

	"example.com/assistant/app"
	"example.com/assistant/gen/weather/agents/assistant"
)

func Ask(ctx context.Context, meter *revenium.Meter, sink stream.Sink, client model.Client, messages []*model.Message) (*api.RunOutput, error) {
	store := inmem.New()
	rt, err := app.NewRuntime(ctx, store, meter, sink, client, "Anthropic", "claude-sonnet-4-5")
	if err != nil {
		return nil, err
	}
	if _, err := store.CreateSession(ctx, "session-1", time.Now()); err != nil {
		return nil, err
	}
	return assistant.NewClient(rt).Run(ctx, "session-1", messages, runtime.WithRunID(uuid.NewString()))
}
```

The in-memory store is for local work and tests only.
