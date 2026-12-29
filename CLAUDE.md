# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## Overview

This is a Go middleware library for the [goa-ai](https://goa.design/goa-ai/) agent framework. It captures LLM completion metrics (tokens, timing, model) and agent activity (tool calls, workflow phases) and sends them asynchronously to the Revenium metering API.

Module: `github.com/revenium/revenium-middleware-goa`

## Build Commands

```bash
go build ./...        # Build the module
go test ./...         # Run tests
go fmt ./...          # Format code
go vet ./...          # Static analysis
go mod tidy           # Clean up dependencies
```

## Architecture

The middleware uses a **decorator/wrapper pattern** with two integration points into the goa-ai framework:

### Integration Points

1. **MeteringPlanner** (`planner.go`) — Wraps `planner.Planner` interface
   - Intercepts `PlanStart()` and `PlanResume()` lifecycle events
   - Wraps the clients returned by `ModelClient()` and `PlannerModelClient()` to capture LLM completions
   - Handles trace context creation and propagation

2. **MeteringSink** (`sink.go`) — Wraps `stream.Sink` interface
   - Observes workflow lifecycle events (ToolStart/End, Workflow phases)
   - Pre-registers child run trace mappings for multi-agent coordination

### Core Components

- **Meter** (`metering.go`) — Central orchestrator for async payload delivery with retry logic
- **meteringProvider** (`model_client.go`): goa-ai provider middleware that meters `ModelClient()` calls
- **meteringPlannerClient** (`planner_client.go`): Wraps `planner.PlannerModelClient` to meter its calls
- **callRecorder** (`call_recorder.go`): Builds the payload for both clients
- **sharedCall** (`shared_call.go`): Normally gives one model call one transaction ID when nested recorders see it, also when a stream closes late
- **meteredTokens** (`token_usage.go`): Works out the input and total counts, with OpenAI's cache rules
- **Config** (`config.go`) — Functional options pattern with environment variable fallback
- **TraceContext** (`context.go`) — Context-based trace correlation across agent boundaries

### Data Flow

```
Agent Planner → MeteringPlanner → meteringProvider or meteringPlannerClient → LLM Provider
                                       ↓
                                  callRecorder → Meter.SendAsync() → Revenium API
```

### Multi-Agent Trace Correlation

- `traceId`: groups the calls of a run with those of the agents it calls. With goa-ai v0.79.2 it is normally the top-level run's RunID, unless the context holds another trace ID (later versions: README, Known limits). A child run finds it through the Meter or, with goa-ai v0.79.2, works it out from its parent's run ID
- `transactionId`: one per recorded model call, random unless the planner sets one. Nested MeteringPlanners normally send the same one for the same call (exceptions: README, Known limits)
- `parentTransactionId`: on a child agent's calls, the ID of the last parent call known when the child's turn began. With nested MeteringPlanners it can come from the Meter of any of them. Left out when no such call is known

The Meter keeps two maps (`sync.Map`) by RunID: the run's trace ID and the ID of its last recorded call.

## Key Patterns

- **Functional options**: `NewMeter(WithAPIKey(...), WithEnvironment(...))`
- **Fire-and-forget async**: Metering never blocks agent execution
- **Graceful shutdown**: `defer meter.Flush()` ensures completion
- **Retry with backoff**: 3 retries at 1s, 2s, 4s intervals
- **Squad auto-detection**: Agent ID prefix before `.` becomes squad (e.g., `demo.assistant` → `demo`)

## Configuration Precedence

1. Programmatic options (highest)
2. Environment variables (`REVENIUM_API_KEY`, `REVENIUM_METERING_BASE_URL`, etc.)
3. Defaults (`https://api.revenium.ai`)

## Environment Variables

| Variable | Required | Description |
|---|---|---|
| `REVENIUM_API_KEY` | Yes | API key (must start with `hak_`) |
| `REVENIUM_METERING_BASE_URL` | No | API base URL |
| `REVENIUM_ENVIRONMENT` | No | Deployment environment |
| `REVENIUM_SQUAD` | No | Override squad identifier |
