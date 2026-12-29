package revenium

import (
	"context"
	"regexp"

	"goa.design/goa-ai/runtime/agent/model"
	"goa.design/goa-ai/runtime/agent/planner"
	"goa.design/goa-ai/runtime/agent/run"
)

// MeteringPlanner wraps a planner.Planner to inject metering into LLM calls.
// It intercepts ModelClient() and PlannerModelClient() calls on the
// PlannerContext to wrap the returned client with metering instrumentation.
type MeteringPlanner struct {
	// Inner is the wrapped planner.
	Inner planner.Planner

	// Meter is the metering client.
	Meter *Meter

	// AgentID identifies the agent for squad detection and trace metadata.
	AgentID string

	// Provider identifies the LLM provider (e.g., "OpenAI", "Anthropic").
	// If empty, defaults to "unknown".
	Provider string

	// ModelName is the model name to report when neither goa-ai's token counts
	// nor the request names one (e.g., "gpt-4o", "claude-3-opus"). If empty,
	// falls back to the registered model ID.
	ModelName string

	// CapturePrompts enables capturing system prompts, input messages, and
	// output responses in metering payloads. Disabled by default since
	// prompts may contain sensitive data.
	CapturePrompts bool
}

func (p *MeteringPlanner) PlanStart(ctx context.Context, input *planner.PlanInput) (*planner.PlanResult, error) {
	ctx = p.ensureTraceContext(ctx, input.RunContext)
	input.Agent = p.meteredContext(input.Agent, input.RunContext.RunID)
	return p.Inner.PlanStart(ctx, input)
}

func (p *MeteringPlanner) PlanResume(ctx context.Context, input *planner.PlanResumeInput) (*planner.PlanResult, error) {
	ctx = p.ensureTraceContext(ctx, input.RunContext)
	input.Agent = p.meteredContext(input.Agent, input.RunContext.RunID)
	return p.Inner.PlanResume(ctx, input)
}

func (p *MeteringPlanner) meteredContext(agent planner.PlannerContext, runID string) planner.PlannerContext {
	return &meteringPlannerContext{
		PlannerContext: agent,
		meter:          p.Meter,
		runID:          runID,
		agentID:        p.AgentID,
		provider:       p.resolveProvider(),
		modelName:      p.ModelName,
		capturePrompts: p.CapturePrompts,
	}
}

func (p *MeteringPlanner) resolveProvider() string {
	if p.Provider != "" {
		return p.Provider
	}
	return "unknown"
}

func (p *MeteringPlanner) ensureTraceContext(ctx context.Context, rc run.Context) context.Context {
	// A run can be started from inside another run's model call. Its calls are
	// not that call, so they must not report their IDs to it.
	ctx = withoutSharedTransactionID(ctx)

	existing := GetTraceContext(ctx)
	if existing == nil {
		existing = &TraceContext{}
	}
	tc := &TraceContext{
		TraceID:       p.traceID(existing, rc),
		TraceName:     existing.TraceName,
		TraceType:     "agent",
		TransactionID: rc.RunID,
		ParentTxnID:   p.parentTransactionID(existing, rc),
		Squad:         ResolveSquad(p.Meter.cfg, p.AgentID),
	}
	p.Meter.RegisterTrace(rc.RunID, tc.TraceID)
	return WithTraceContext(ctx, tc)
}

func (p *MeteringPlanner) traceID(existing *TraceContext, rc run.Context) string {
	if existing.TraceID != "" {
		return existing.TraceID
	}
	if rc.ParentRunID == "" {
		return rc.RunID
	}
	if parentTraceID, ok := p.Meter.LookupTrace(rc.ParentRunID); ok {
		return parentTraceID
	}
	fallback := topLevelRunID(rc.ParentRunID)
	p.Meter.logger.Warn("parent trace not found for run=%s parent=%s, using run ID %s", rc.RunID, rc.ParentRunID, fallback)
	return fallback
}

// parentTransactionID returns the ID of a call the parent run made, or "". A
// context that carries this run's ID was made by a MeteringPlanner around this
// one, so its link belongs to this run.
func (p *MeteringPlanner) parentTransactionID(existing *TraceContext, rc run.Context) string {
	if rc.ParentRunID == "" {
		return ""
	}
	if existing.TransactionID == rc.RunID && existing.ParentTxnID != "" {
		return existing.ParentTxnID
	}
	return p.Meter.lastCall(rc.ParentRunID)
}

// nestedRunID matches the ID goa-ai v0.79.2 gives a child run:
// {parent}/agent/{tool}/{tool call}.
var nestedRunID = regexp.MustCompile(`^(.+)/agent/.+/[0-9a-f]{64}$`)

// topLevelRunID removes one nested level at a time, because a tool name can
// contain a slash.
func topLevelRunID(runID string) string {
	for {
		parts := nestedRunID.FindStringSubmatch(runID)
		if parts == nil {
			return runID
		}
		runID = parts[1]
	}
}

// meteringPlannerContext wraps PlannerContext to meter both of its model
// clients. All other PlannerContext methods are inherited from the embedded
// interface.
type meteringPlannerContext struct {
	planner.PlannerContext
	meter          *Meter
	runID          string
	agentID        string
	provider       string
	modelName      string
	capturePrompts bool
}

func (m *meteringPlannerContext) ModelClient(id string) (model.Client, bool) {
	client, ok := m.PlannerContext.ModelClient(id)
	if !ok {
		return nil, false
	}
	metered, err := model.WrapClient(client, func(raw model.Provider) model.Provider {
		return &meteringProvider{inner: raw, counter: client, recorder: m.recorder(id)}
	})
	if err != nil {
		m.meter.logger.Error("model client %s is not metered: %v", id, err)
		return client, true
	}
	return metered, true
}

func (m *meteringPlannerContext) PlannerModelClient(id string) (planner.PlannerModelClient, bool) {
	client, ok := m.PlannerContext.PlannerModelClient(id)
	if !ok {
		return nil, false
	}
	return &meteringPlannerClient{inner: client, recorder: m.recorder(id)}, true
}

func (m *meteringPlannerContext) recorder(id string) *callRecorder {
	// Use configured modelName if set, otherwise fall back to registered model ID
	modelID := m.modelName
	if modelID == "" {
		modelID = id
	}
	return &callRecorder{
		meter:          m.meter,
		runID:          m.runID,
		modelID:        modelID,
		agentID:        m.agentID,
		provider:       m.provider,
		capturePrompts: m.capturePrompts,
	}
}

// Compile-time interface satisfaction check.
var _ planner.PlannerContext = (*meteringPlannerContext)(nil)
