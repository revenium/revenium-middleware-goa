package revenium

import (
	"context"
	"time"

	"github.com/google/uuid"

	"goa.design/goa-ai/runtime/agent/model"
)

const iso8601 = "2006-01-02T15:04:05Z"

// callRecorder sends the metering payload for a model call. Both metered
// clients share it, so they build the payload the same way.
type callRecorder struct {
	meter          *Meter
	modelID        string
	agentID        string
	provider       string
	capturePrompts bool
}

// modelCall describes one finished model call.
type modelCall struct {
	req        *model.Request
	usage      model.TokenUsage
	stopReason string
	content    []model.Message
	start      time.Time
	streamed   bool
	rejected   bool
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
	if call.rejected {
		payload.StopReason = StopReasonError
	}

	tc := GetTraceContext(ctx)
	payload.TransactionID = transactionID(tc, call.rejected)
	if tc != nil {
		payload.TraceID = tc.TraceID
		payload.TraceName = tc.TraceName
		payload.TraceType = tc.TraceType
		payload.ParentTxnID = tc.ParentTxnID
	}

	if r.capturePrompts {
		populatePromptFields(payload, call.req, call.content)
	}

	r.meter.SendAsync(ctx, payload)
}

// recordRejected records a failed call when goa-ai kept its token counts.
func (r *callRecorder) recordRejected(ctx context.Context, call modelCall, err error) {
	usage, ok := rejectedUsage(err)
	if !ok {
		return
	}
	call.usage = usage
	call.rejected = true
	r.record(ctx, call)
}

// resolveModel returns the concrete model name from the request or falls back
// to the registered model ID.
func (r *callRecorder) resolveModel(req *model.Request) string {
	if req.Model != "" {
		return req.Model
	}
	return r.modelID
}

// transactionID gives a rejected call an ID of its own, so that it and a later
// retry are separate records.
func transactionID(tc *TraceContext, rejected bool) string {
	if rejected {
		return uuid.New().String()
	}
	if tc == nil {
		return ""
	}
	return tc.TransactionID
}
