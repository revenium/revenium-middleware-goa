package revenium

import (
	"context"
	"time"

	"goa.design/goa-ai/runtime/agent/model"
)

const iso8601 = "2006-01-02T15:04:05Z"

// callRecorder sends the metering payload for a model call. Both metered
// clients share it, so they build the payload the same way.
type callRecorder struct {
	meter          *Meter
	runID          string
	modelID        string
	agentID        string
	provider       string
	capturePrompts bool
}

// modelCall describes one model call.
type modelCall struct {
	req        *model.Request
	usage      model.TokenUsage
	stopReason string
	content    []model.Message
	start      time.Time
	streamed   bool
	refusal    error
	shared     *sharedCall
}

// begin starts one model call. The run ID in a trace context is not an ID for a
// call; any other ID there is one the planner chose.
func (r *callRecorder) begin(ctx context.Context, call modelCall) (context.Context, modelCall) {
	plannerID := ""
	if tc := GetTraceContext(ctx); tc != nil && tc.TransactionID != r.runID {
		plannerID = tc.TransactionID
	}
	call.start = time.Now()
	ctx, call.shared = withSharedCall(ctx, plannerID)
	return ctx, call
}

func (r *callRecorder) record(ctx context.Context, call modelCall) {
	end := time.Now()
	modelName := call.usage.Model
	if modelName == "" {
		modelName = r.resolveModel(call.req)
	}
	counts := meteredTokens(r.provider, modelName, call.usage)
	payload := &MeteringPayload{
		Model:                   modelName,
		InputTokenCount:         counts.input,
		OutputTokenCount:        call.usage.OutputTokens,
		TotalTokenCount:         counts.total,
		StopReason:              MapStopReason(call.stopReason),
		RequestTime:             call.start.UTC().Format(iso8601),
		CompletionStartTime:     call.start.UTC().Format(iso8601),
		ResponseTime:            end.UTC().Format(iso8601),
		RequestDuration:         end.Sub(call.start).Milliseconds(),
		Provider:                r.provider,
		IsStreamed:              call.streamed,
		BillingUnit:             "PER_TOKEN",
		Agent:                   r.agentID,
		CacheReadTokenCount:     call.usage.CacheReadTokens,
		CacheCreationTokenCount: call.usage.CacheWriteTokens,
	}
	if call.refusal != nil {
		payload.StopReason = StopReasonError
	}

	if call.shared == nil {
		call.shared = &sharedCall{}
	}
	call.shared.observe(call.usage, call.refusal)
	payload.TransactionID = call.shared.transactionID()
	if tc := GetTraceContext(ctx); tc != nil {
		payload.TraceID = tc.TraceID
		payload.TraceName = tc.TraceName
		payload.TraceType = tc.TraceType
		payload.ParentTxnID = tc.ParentTxnID
	}

	if r.capturePrompts {
		populatePromptFields(payload, call.req, call.content)
	}

	r.meter.recordCall(r.runID, payload.TransactionID)
	r.meter.SendAsync(ctx, payload)
}

// recordRejected records a failed call when goa-ai kept its token counts.
func (r *callRecorder) recordRejected(ctx context.Context, call modelCall, err error) {
	usage, ok := rejectedUsage(err)
	if !ok {
		return
	}
	call.usage = usage
	call.refusal = err
	r.record(ctx, call)
}

// resolveModel returns the request's model name, or the recorder's fallback
// name.
func (r *callRecorder) resolveModel(req *model.Request) string {
	if req.Model != "" {
		return req.Model
	}
	return r.modelID
}
