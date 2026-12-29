package revenium

import (
	"context"
	"time"

	"goa.design/goa-ai/runtime/agent/model"
	"goa.design/goa-ai/runtime/agent/planner"
)

var _ planner.PlannerModelClient = (*meteringPlannerClient)(nil)

// meteringPlannerClient wraps goa-ai's planner-scoped client. It returns the
// client's results untouched because the runtime matches them by identity.
type meteringPlannerClient struct {
	inner    planner.PlannerModelClient
	recorder *callRecorder
}

func (c *meteringPlannerClient) Complete(ctx context.Context, req *model.Request) (*model.Response, error) {
	ctx, sharedID := withSharedTransactionID(ctx)
	call := modelCall{req: req, start: time.Now(), sharedID: sharedID}
	resp, err := c.inner.Complete(ctx, req)
	if err != nil {
		c.recorder.recordRejected(ctx, call, err)
		return resp, err
	}

	call.usage = resp.Usage
	call.stopReason = resp.StopReason
	call.content = resp.Content
	c.recorder.record(ctx, call)
	return resp, nil
}

func (c *meteringPlannerClient) Stream(ctx context.Context, req *model.Request) (planner.StreamSummary, error) {
	ctx, sharedID := withSharedTransactionID(ctx)
	call := modelCall{req: req, start: time.Now(), streamed: true, sharedID: sharedID}
	summary, err := c.inner.Stream(ctx, req)
	if err != nil {
		c.recorder.recordRejected(ctx, call, err)
		return summary, err
	}

	if summary.Usage.InputTokens > 0 || summary.Usage.OutputTokens > 0 {
		call.usage = summary.Usage
		call.stopReason = summary.StopReason
		call.content = assistantText(summary.Text)
		c.recorder.record(ctx, call)
	}
	return summary, nil
}
