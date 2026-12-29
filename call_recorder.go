package revenium

import (
	"context"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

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

// modelCall describes one finished model call.
type modelCall struct {
	req        *model.Request
	usage      model.TokenUsage
	stopReason string
	content    []model.Message
	start      time.Time
	streamed   bool
	rejected   bool
	sharedID   *sharedTransactionID
}

type sharedTransactionIDKey struct{}

// sharedTransactionID gives a model call one transaction ID when several
// recorders see it, as with nested MeteringPlanners. The innermost recorder
// chooses the ID and reports it outwards. Handing an ID inwards would give a
// retry made between two recorders the ID of the call it repeats.
type sharedTransactionID struct {
	outer     *sharedTransactionID
	fromInner atomic.Pointer[string]
}

func withSharedTransactionID(ctx context.Context) (context.Context, *sharedTransactionID) {
	outer, _ := ctx.Value(sharedTransactionIDKey{}).(*sharedTransactionID)
	shared := &sharedTransactionID{outer: outer}
	return context.WithValue(ctx, sharedTransactionIDKey{}, shared), shared
}

func withoutSharedTransactionID(ctx context.Context) context.Context {
	return context.WithValue(ctx, sharedTransactionIDKey{}, (*sharedTransactionID)(nil))
}

func (s *sharedTransactionID) reported() (string, bool) {
	if s == nil {
		return "", false
	}
	id := s.fromInner.Load()
	if id == nil {
		return "", false
	}
	return *id, true
}

func (s *sharedTransactionID) reportOutwards(id string) {
	if s != nil && s.outer != nil {
		s.outer.fromInner.Store(&id)
	}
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
	payload.TransactionID = r.transactionID(tc, call)
	if tc != nil {
		payload.TraceID = tc.TraceID
		payload.TraceName = tc.TraceName
		payload.TraceType = tc.TraceType
		payload.ParentTxnID = tc.ParentTxnID
	}

	if r.capturePrompts {
		populatePromptFields(payload, call.req, call.content)
	}

	call.sharedID.reportOutwards(payload.TransactionID)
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
	call.rejected = true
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

// transactionID returns the ID a recorder closer to the provider sent for this
// call, or the planner's own ID for it, or a new one. The run ID in a trace
// context is not an ID for a call. A rejected call does not take the
// planner's ID directly, so that it and a later retry are normally separate
// records.
func (r *callRecorder) transactionID(tc *TraceContext, call modelCall) string {
	if id, ok := call.sharedID.reported(); ok {
		return id
	}
	if !call.rejected && tc != nil && tc.TransactionID != "" && tc.TransactionID != r.runID {
		return tc.TransactionID
	}
	return uuid.New().String()
}
