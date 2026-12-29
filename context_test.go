package revenium

import (
	"context"
	"testing"

	"goa.design/goa-ai/runtime/agent/model"
)

// newContextWithTrace is what a customer's code does to leave a deadline behind
// and keep the trace.
func newContextWithTrace(ctx context.Context) context.Context {
	return WithTraceContext(context.Background(), GetTraceContext(ctx))
}

func TestCallMadeWithACopiedTraceContextHasOneID(t *testing.T) {
	inNewContext := func(metered model.Provider) model.Provider {
		return customerProvider{
			Provider: metered,
			complete: func(ctx context.Context, req *model.Request) (*model.Response, error) {
				return metered.Complete(newContextWithTrace(ctx), req)
			},
			stream: func(ctx context.Context, req *model.Request) (model.Streamer, error) {
				return metered.Stream(newContextWithTrace(ctx), req)
			},
		}
	}
	for callName, call := range allCalls {
		t.Run(callName, func(t *testing.T) {
			api := newMeteringAPI(t)
			provider := scripted(scriptedReply{input: 500, output: 100})
			if err := planNested(t, api.meter, provider, []customerLayer{inNewContext}, calls(1, call)); err != nil {
				t.Fatal(err)
			}
			wantIDs(t, api, 2, 1)
		})
	}
}

func TestChildRunStartedWithACopiedTraceContextKeepsItsOwnTransactionIDs(t *testing.T) {
	for callName, call := range allCalls {
		t.Run(callName, func(t *testing.T) {
			api := newMeteringAPI(t)
			answer := scriptedReply{input: 500, output: 100}
			provider := agentStartingProvider{Provider: scripted(answer), startAgent: func(ctx context.Context) {
				child := newAgentRun(t, stubClient(t, scripted(answer, answer)), "run-2", api.meter).childOf("run-1")
				child.ctx = newContextWithTrace(ctx)
				child.start(calls(2, call))
			}}
			newAgentRun(t, stubClient(t, provider), "run-1", api.meter).start(calls(1, call))
			wantIDs(t, api, 3, 3)
		})
	}
}
