package revenium

import (
	"context"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"goa.design/goa-ai/runtime/agent/model"
	"goa.design/goa-ai/runtime/agent/planner"
	"goa.design/goa-ai/runtime/agent/run"
	"goa.design/goa-ai/runtime/agent/runtime"
	"goa.design/goa-ai/runtime/agent/stream"
	"goa.design/goa-ai/runtime/agent/tools"
)

type turnFunc func(context.Context, planner.PlannerContext) error

// agentRun drives the planner turns of one run by hand. With several meters,
// one MeteringPlanner per meter is nested, the first on the outside.
type agentRun struct {
	t       *testing.T
	ctx     context.Context
	meters  []*Meter
	client  model.Client
	context run.Context
}

func newAgentRun(t *testing.T, client model.Client, runID string, meters ...*Meter) *agentRun {
	return &agentRun{t: t, ctx: context.Background(), meters: meters, client: client, context: run.Context{RunID: runID}}
}

func (r *agentRun) childOf(parentRunID string) *agentRun {
	r.context.ParentRunID = parentRunID
	return r
}

func (r *agentRun) planner(turn turnFunc) planner.Planner {
	var nested planner.Planner = planFunc(func(ctx context.Context, agent planner.PlannerContext) (*planner.PlanResult, error) {
		return nil, turn(ctx, agent)
	})
	for _, meter := range slices.Backward(r.meters) {
		nested = &MeteringPlanner{Inner: nested, Meter: meter, AgentID: "demo.assistant"}
	}
	return nested
}

func (r *agentRun) start(turn turnFunc) {
	r.t.Helper()
	if _, err := r.planner(turn).PlanStart(r.ctx, &planner.PlanInput{
		Agent: fakePlannerContext{client: r.client}, RunContext: r.context,
	}); err != nil {
		r.t.Fatal(err)
	}
}

func (r *agentRun) resume(turn turnFunc) {
	r.t.Helper()
	r.context.Attempt++
	if _, err := r.planner(turn).PlanResume(r.ctx, &planner.PlanResumeInput{
		Agent: fakePlannerContext{client: r.client}, RunContext: r.context,
	}); err != nil {
		r.t.Fatal(err)
	}
}

// calls is a turn that makes the same kind of model call several times.
func calls(times int, call clientCall) turnFunc {
	return func(ctx context.Context, agent planner.PlannerContext) error {
		for range times {
			if err := call(ctx, agent, textRequest()); err != nil {
				return err
			}
		}
		return nil
	}
}

func transactionIDs(payloads []MeteringPayload) []string {
	ids := make([]string, 0, len(payloads))
	for _, payload := range payloads {
		ids = append(ids, payload.TransactionID)
	}
	return ids
}

func distinct(ids []string) []string {
	return slices.Compact(slices.Sorted(slices.Values(ids)))
}

func TestEveryCallOfARunHasItsOwnTransactionID(t *testing.T) {
	replies := []openAIReply{
		{model: openAIModel, input: 2000, output: 100, total: 2100, items: textItem},
		{model: openAIModel, input: 2600, read: 2000, output: 150, total: 2750, items: textItem},
		{model: openAIModel, input: 3200, read: 2600, output: 200, total: 3400, items: textItem},
	}
	want := map[sentUsage]int{
		{Input: 2000, Output: 100, Total: 2100}:             1,
		{Input: 2600, Output: 150, Total: 2750, Read: 2000}: 1,
		{Input: 3200, Output: 200, Total: 3400, Read: 2600}: 1,
	}
	runs := map[string]func(*agentRun, clientCall){
		"a start and two resumes": func(r *agentRun, call clientCall) {
			r.start(calls(1, call))
			r.resume(calls(1, call))
			r.resume(calls(1, call))
		},
		"two calls in one turn": func(r *agentRun, call clientCall) {
			r.start(calls(2, call))
			r.resume(calls(1, call))
		},
		"the same start twice": func(r *agentRun, call clientCall) {
			r.start(calls(1, call))
			r.start(calls(1, call))
			r.resume(calls(1, call))
		},
	}
	for runName, play := range runs {
		for callName, call := range allCalls {
			t.Run(runName+"/"+callName, func(t *testing.T) {
				api, provider := newMeteringAPI(t), newOpenAIServer(t, replies...)
				play(newAgentRun(t, provider.client(t), "run-1", api.meter), call)

				sent := api.sent()
				if len(sent) != provider.requests || len(sent) != len(replies) {
					t.Fatalf("payloads sent = %d for %d provider requests, want %d", len(sent), provider.requests, len(replies))
				}
				ids := transactionIDs(sent)
				if len(distinct(ids)) != len(replies) || slices.Contains(ids, "") || slices.Contains(ids, "run-1") {
					t.Errorf("transaction ids %q, want %d different ones and none equal to the run id", ids, len(replies))
				}
				got := map[sentUsage]int{}
				for _, payload := range sent {
					got[usageOf(payload)]++
				}
				if !maps.Equal(got, want) {
					t.Errorf("sent counts %+v, want each reply once: %+v", got, want)
				}
			})
		}
	}
}

func wantOneTrace(t *testing.T, traceID string, payloads ...MeteringPayload) {
	t.Helper()
	for _, payload := range payloads {
		if payload.TraceID != traceID {
			t.Errorf("trace id = %q, want %q", payload.TraceID, traceID)
		}
	}
}

func wantParent(t *testing.T, payload MeteringPayload, parentTransactionID string) {
	t.Helper()
	if payload.ParentTxnID != parentTransactionID {
		t.Errorf("parent transaction id = %q, want %q", payload.ParentTxnID, parentTransactionID)
	}
}

func claudeText(t *testing.T) model.Client {
	t.Helper()
	return claudeClient(t, serveClaudeText)
}

func rejectedReply() openAIReply {
	reply := cachedReply(0, 1500)
	reply.items = brokenToolItem
	return reply
}

// rejectedCall makes a call that goa-ai refuses, and lets the turn go on.
func rejectedCall(t *testing.T, call clientCall) turnFunc {
	return func(ctx context.Context, agent planner.PlannerContext) error {
		if err := call(ctx, agent, toolRequest(t, false)); err == nil {
			t.Error("the call was not rejected")
		}
		return nil
	}
}

func noCall(context.Context, planner.PlannerContext) error { return nil }

// newPayload runs a step and returns the one payload it sent.
func (a *meteringAPI) newPayload(t *testing.T, step func()) MeteringPayload {
	t.Helper()
	before := len(a.sent())
	step()
	sent := a.sent()
	if len(sent) != before+1 {
		t.Fatalf("payloads sent by this step = %d, want 1", len(sent)-before)
	}
	return sent[before]
}

func TestAllTurnsOfARunShareOneTrace(t *testing.T) {
	client := claudeText(t)
	for turn := range 3 {
		api := newMeteringAPI(t)
		r := newAgentRun(t, client, "run-1", api.meter)
		if turn == 0 {
			r.start(calls(1, modelClientComplete))
		} else {
			r.resume(calls(1, modelClientComplete))
		}
		wantOneTrace(t, "run-1", api.onlyPayload(t))
	}
}

func TestTraceIDFromTheContextIsKept(t *testing.T) {
	api, client := newMeteringAPI(t), claudeText(t)
	callerContext := WithTraceContext(context.Background(), &TraceContext{TraceID: "caller-trace", TraceName: "Support"})
	parent := newAgentRun(t, client, "run-1", api.meter)
	parent.ctx = callerContext
	child := newAgentRun(t, client, "run-2", api.meter).childOf("run-1")
	child.ctx = callerContext
	parent.start(calls(1, modelClientComplete))
	child.start(calls(1, modelClientComplete))
	parent.resume(calls(1, modelClientComplete))

	sent := api.sent()
	if len(sent) != 3 {
		t.Fatalf("payloads sent = %d, want 3", len(sent))
	}
	wantOneTrace(t, "caller-trace", sent...)
	for _, payload := range sent {
		if payload.TraceName != "Support" {
			t.Errorf("trace name = %q, want the caller's", payload.TraceName)
		}
	}

	childWithoutTheContext := newAgentRun(t, client, "run-3", api.meter).childOf("run-1")
	wantOneTrace(t, "caller-trace", api.newPayload(t, func() {
		childWithoutTheContext.start(calls(1, modelClientComplete))
	}))
}

func TestResentPayloadKeepsItsTransactionID(t *testing.T) {
	var mu sync.Mutex
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		defer mu.Unlock()
		bodies = append(bodies, string(body))
		if len(bodies) == 1 {
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer srv.Close()
	meter, err := NewMeter(WithAPIKey("hak_test"), WithBaseURL(srv.URL))
	if err != nil {
		t.Fatal(err)
	}
	newAgentRun(t, claudeText(t), "run-1", meter).start(calls(1, modelClientComplete))
	meter.Flush()

	if len(bodies) != 2 || bodies[0] != bodies[1] {
		t.Fatalf("posted %q, want the same payload twice", bodies)
	}
	var payload MeteringPayload
	if err := json.Unmarshal([]byte(bodies[0]), &payload); err != nil || payload.TransactionID == "" {
		t.Errorf("transaction id = %q, %v, want one", payload.TransactionID, err)
	}
}

func TestChildCallPointsAtACallOfItsParent(t *testing.T) {
	for callName, call := range allCalls {
		t.Run("last of three calls/"+callName, func(t *testing.T) {
			api, client := newMeteringAPI(t), claudeText(t)
			parent := newAgentRun(t, client, "run-1", api.meter)
			parent.start(calls(2, call))
			last := api.newPayload(t, func() { parent.resume(calls(1, call)) })
			child := api.newPayload(t, func() {
				newAgentRun(t, client, "run-2", api.meter).childOf("run-1").start(calls(1, call))
			})
			wantParent(t, last, "")
			wantParent(t, child, last.TransactionID)
			wantOneTrace(t, "run-1", child)
		})
		t.Run("a rejected call with counts/"+callName, func(t *testing.T) {
			api := newMeteringAPI(t)
			rejected := api.newPayload(t, func() {
				newAgentRun(t, newOpenAIServer(t, rejectedReply()).client(t), "run-1", api.meter).start(rejectedCall(t, call))
			})
			child := api.newPayload(t, func() {
				newAgentRun(t, claudeText(t), "run-2", api.meter).childOf("run-1").start(calls(1, call))
			})
			wantParent(t, child, rejected.TransactionID)
			wantOneTrace(t, "run-1", child)
		})
	}
}

func TestChildOfAParentWithNoRecordedCallHasOnlyTheTrace(t *testing.T) {
	parentTurns := map[string]turnFunc{
		"no call made":                 noCall,
		"every call failed, no counts": rejectedCall(t, modelClientComplete),
	}
	for name, parentTurn := range parentTurns {
		t.Run(name, func(t *testing.T) {
			api := newMeteringAPI(t)
			newAgentRun(t, newOpenAIServer(t).client(t), "run-1", api.meter).start(parentTurn)
			newAgentRun(t, claudeText(t), "run-2", api.meter).childOf("run-1").start(calls(1, modelClientComplete))
			child := api.onlyPayload(t)
			wantParent(t, child, "")
			wantOneTrace(t, "run-1", child)
		})
	}
}

func TestChildNeverTakesTheParentLinkOfAnotherRun(t *testing.T) {
	otherRun := WithTraceContext(context.Background(), &TraceContext{TransactionID: "run-9", ParentTxnID: "call-of-run-9-parent"})
	for name, parentCalls := range map[string]int{"parent with a call": 1, "parent with no call": 0} {
		t.Run(name, func(t *testing.T) {
			api, client := newMeteringAPI(t), claudeText(t)
			newAgentRun(t, client, "run-1", api.meter).start(calls(parentCalls, modelClientComplete))
			wantLink := ""
			if parentCalls > 0 {
				wantLink = api.onlyPayload(t).TransactionID
			}
			child := newAgentRun(t, client, "run-2", api.meter).childOf("run-1")
			child.ctx = otherRun
			sent := api.newPayload(t, func() { child.start(calls(1, modelClientComplete)) })
			wantParent(t, sent, wantLink)
		})
	}
}

func TestChildOnAnotherMeterJoinsItsParentsTrace(t *testing.T) {
	parentAPI, childAPI, client := newMeteringAPI(t), newMeteringAPI(t), claudeText(t)
	newAgentRun(t, client, "run-1", parentAPI.meter).start(calls(1, modelClientComplete))
	child := newAgentRun(t, client, "run-2", childAPI.meter).childOf("run-1")
	child.start(calls(1, modelClientComplete))
	child.resume(calls(1, modelClientComplete))

	sent := childAPI.sent()
	if len(sent) != 2 {
		t.Fatalf("payloads sent = %d, want 2", len(sent))
	}
	wantOneTrace(t, "run-1", append(sent, parentAPI.onlyPayload(t))...)
	for _, payload := range sent {
		wantParent(t, payload, "")
	}
}

func TestGrandchildSharesTheTopLevelTrace(t *testing.T) {
	api, client := newMeteringAPI(t), claudeText(t)
	start := func(r *agentRun) MeteringPayload {
		return api.newPayload(t, func() { r.start(calls(1, modelClientComplete)) })
	}
	top := start(newAgentRun(t, client, "run-1", api.meter))
	child := start(newAgentRun(t, client, "run-2", api.meter).childOf("run-1"))
	grandchild := start(newAgentRun(t, client, "run-3", api.meter).childOf("run-2"))
	wantOneTrace(t, "run-1", top, child, grandchild)
	wantParent(t, child, top.TransactionID)
	wantParent(t, grandchild, child.TransactionID)
}

// The IDs come from goa-ai, so a goa-ai version that builds them in another way
// fails here.
func TestNestedRunOnAnotherMeterJoinsTheTopLevelTrace(t *testing.T) {
	toolCallID := strings.Repeat("0a1b", 16)
	client := claudeText(t)
	start := func(r *agentRun) { r.start(calls(1, modelClientComplete)) }

	t.Run("grandchild resumes on a meter that does not know its parent", func(t *testing.T) {
		api, emptyAPI := newMeteringAPI(t), newMeteringAPI(t)
		childID := runtime.NestedRunIDForToolCall("run-1", "weather.ask", toolCallID)
		grandchildID := runtime.NestedRunIDForToolCall(childID, "maps.ask", toolCallID)
		start(newAgentRun(t, client, "run-1", api.meter))
		start(newAgentRun(t, client, childID, api.meter).childOf("run-1"))
		grandchild := newAgentRun(t, client, grandchildID, api.meter).childOf(childID)
		start(grandchild)
		grandchild.meters = []*Meter{emptyAPI.meter}
		grandchild.resume(calls(1, modelClientComplete))
		wantOneTrace(t, "run-1", append(api.sent(), emptyAPI.onlyPayload(t))...)
	})

	t.Run("grandchild plans before its parent", func(t *testing.T) {
		api := newMeteringAPI(t)
		childID := runtime.NestedRunIDForToolCall("run-1", "weather.ask", toolCallID)
		grandchildID := runtime.NestedRunIDForToolCall(childID, "maps.ask", toolCallID)
		start(newAgentRun(t, client, grandchildID, api.meter).childOf(childID))
		start(newAgentRun(t, client, childID, api.meter).childOf("run-1"))
		wantOneTrace(t, "run-1", api.sent()...)
	})

	child := func(parentRunID, tool string) string {
		return runtime.NestedRunIDForToolCall(parentRunID, tools.Ident(tool), toolCallID)
	}
	parents := map[string]struct{ parentRunID, topLevel string }{
		"a top-level ID with /agent/ in it":                  {"team/agent/7", "team/agent/7"},
		"a child of a top-level ID with /agent/ in it":       {child("team/agent/7", "weather.ask"), "team/agent/7"},
		"a tool name with a slash":                           {child("run-1", "weather/ask"), "run-1"},
		"two levels, both with a slash in the name":          {child(child("run-1", "weather/ask"), "maps/ask"), "run-1"},
		"two levels under a top-level ID with /agent/ in it": {child(child("team/agent/7", "a"), "b"), "team/agent/7"},
	}
	for name, tc := range parents {
		t.Run(name, func(t *testing.T) {
			api := newMeteringAPI(t)
			start(newAgentRun(t, client, child(tc.parentRunID, "last.ask"), api.meter).childOf(tc.parentRunID))
			wantOneTrace(t, tc.topLevel, api.onlyPayload(t))
		})
	}
}

// Both planners record the call, so they must send one ID for it. With two
// separate IDs one call would count twice.
func TestNestedMeteringPlannersGiveOneCallOneID(t *testing.T) {
	for callName, call := range allCalls {
		t.Run("one meter/"+callName, func(t *testing.T) {
			api, provider := newMeteringAPI(t), newOpenAIServer(t, cachedReply(0, 0))
			newAgentRun(t, provider.client(t), "run-1", api.meter, api.meter).start(calls(1, call))
			ids := transactionIDs(api.sent())
			if provider.requests != 1 || len(ids) != 2 || len(distinct(ids)) != 1 {
				t.Errorf("%d provider requests sent as %q, want one ID twice", provider.requests, ids)
			}
		})
		t.Run("two meters, two calls in one turn/"+callName, func(t *testing.T) {
			outside, inside := newMeteringAPI(t), newMeteringAPI(t)
			newAgentRun(t, claudeText(t), "run-1", outside.meter, inside.meter).start(calls(2, call))
			wantSameDistinctIDs(t, outside.sent(), inside.sent(), 2)
		})
		t.Run("a rejected call/"+callName, func(t *testing.T) {
			outside, inside := newMeteringAPI(t), newMeteringAPI(t)
			client := newOpenAIServer(t, rejectedReply()).client(t)
			newAgentRun(t, client, "run-1", outside.meter, inside.meter).start(rejectedCall(t, call))
			wantSameDistinctIDs(t, outside.sent(), inside.sent(), 1)
		})
	}
}

func wantSameDistinctIDs(t *testing.T, outside, inside []MeteringPayload, calls int) {
	t.Helper()
	outsideIDs, insideIDs := transactionIDs(outside), transactionIDs(inside)
	if len(outsideIDs) != calls || len(distinct(outsideIDs)) != calls ||
		len(insideIDs) != calls || !slices.Equal(distinct(outsideIDs), distinct(insideIDs)) {
		t.Errorf("sent ids %q and %q, want the same %d different ones", outsideIDs, insideIDs, calls)
	}
}

func TestNestedMeteringPlannersLinkAChildToOneParentCall(t *testing.T) {
	outside, inside, client := newMeteringAPI(t), newMeteringAPI(t), claudeText(t)
	for name, parentAPI := range map[string]*meteringAPI{
		"only the outer meter knows the parent": outside,
		"only the inner meter knows the parent": inside,
	} {
		t.Run(name, func(t *testing.T) {
			parent := parentAPI.newPayload(t, func() {
				newAgentRun(t, client, name, parentAPI.meter).start(calls(1, modelClientComplete))
			})
			var insideChild MeteringPayload
			outsideChild := outside.newPayload(t, func() {
				insideChild = inside.newPayload(t, func() {
					newAgentRun(t, client, name+"/child", outside.meter, inside.meter).childOf(name).start(calls(1, modelClientComplete))
				})
			})
			wantParent(t, outsideChild, parent.TransactionID)
			wantParent(t, insideChild, parent.TransactionID)
			wantOneTrace(t, name, outsideChild, insideChild)
		})
	}
}

// secondTry is a customer's planner context that repeats a failed call, on
// another client if it has one.
type secondTry struct {
	planner.PlannerContext
	t        *testing.T
	fallback planner.PlannerContext
}

func (s secondTry) ModelClient(id string) (model.Client, bool) {
	first, _ := s.PlannerContext.ModelClient(id)
	second, _ := s.fallback.ModelClient(id)
	var fallback model.Provider
	if _, err := model.WrapClient(second, func(raw model.Provider) model.Provider {
		fallback = raw
		return raw
	}); err != nil {
		s.t.Fatal(err)
	}
	client, err := model.WrapClient(first, func(raw model.Provider) model.Provider {
		return secondTryProvider{Provider: raw, fallback: fallback}
	})
	if err != nil {
		s.t.Fatal(err)
	}
	return client, true
}

func (s secondTry) PlannerModelClient(id string) (planner.PlannerModelClient, bool) {
	first, _ := s.PlannerContext.PlannerModelClient(id)
	second, _ := s.fallback.PlannerModelClient(id)
	return secondTryClient{first: first, second: second}, true
}

type secondTryProvider struct {
	model.Provider
	fallback model.Provider
}

func (p secondTryProvider) Complete(ctx context.Context, req *model.Request) (*model.Response, error) {
	if resp, err := p.Provider.Complete(ctx, req); err == nil {
		return resp, nil
	}
	return p.fallback.Complete(ctx, req)
}

func (p secondTryProvider) Stream(ctx context.Context, req *model.Request) (model.Streamer, error) {
	first, err := p.Provider.Stream(ctx, req)
	for err == nil {
		_, err = first.Recv()
	}
	if first != nil {
		_ = first.Close()
	}
	return p.fallback.Stream(ctx, req)
}

type secondTryClient struct {
	first, second planner.PlannerModelClient
}

func (c secondTryClient) Complete(ctx context.Context, req *model.Request) (*model.Response, error) {
	if resp, err := c.first.Complete(ctx, req); err == nil {
		return resp, nil
	}
	return c.second.Complete(ctx, req)
}

func (c secondTryClient) Stream(ctx context.Context, req *model.Request) (planner.StreamSummary, error) {
	if summary, err := c.first.Stream(ctx, req); err == nil {
		return summary, nil
	}
	return c.second.Stream(ctx, req)
}

func TestSecondTryBetweenNestedPlannersIsARecordOfItsOwn(t *testing.T) {
	for _, retryOn := range []string{"the same client", "a fallback client"} {
		for callName, call := range allCalls {
			t.Run(retryOn+"/"+callName, func(t *testing.T) {
				outside, inside := newMeteringAPI(t), newMeteringAPI(t)
				client := newOpenAIServer(t, rejectedReply(), cachedReply(0, 0)).client(t)
				rc := run.Context{RunID: "run-1"}
				insidePlanner := &MeteringPlanner{
					Inner: planFunc(func(ctx context.Context, agent planner.PlannerContext) (*planner.PlanResult, error) {
						return nil, call(ctx, agent, toolRequest(t, false))
					}),
					Meter: inside.meter, AgentID: "demo.assistant",
				}
				outsidePlanner := &MeteringPlanner{Meter: outside.meter, AgentID: "demo.assistant"}
				outsidePlanner.Inner = planFunc(func(ctx context.Context, agent planner.PlannerContext) (*planner.PlanResult, error) {
					fallback := agent
					if retryOn == "a fallback client" {
						fallback = outsidePlanner.meteredContext(fakePlannerContext{client: newOpenAIServer(t, cachedReply(0, 0)).client(t)}, rc.RunID)
					}
					return insidePlanner.PlanStart(ctx, &planner.PlanInput{
						Agent: secondTry{PlannerContext: agent, t: t, fallback: fallback}, RunContext: rc,
					})
				})
				if _, err := outsidePlanner.PlanStart(context.Background(), &planner.PlanInput{
					Agent: fakePlannerContext{client: client}, RunContext: rc,
				}); err != nil {
					t.Fatal(err)
				}

				tries := map[string]string{}
				for _, payload := range outside.sent() {
					tries[payload.StopReason] = payload.TransactionID
				}
				refused, answered := tries[StopReasonError], tries[StopReasonEnd]
				if len(outside.sent()) != 2 || refused == "" || answered == "" || refused == answered {
					t.Fatalf("the two tries were sent as %v, want two different ids", tries)
				}
				if got := inside.onlyPayload(t).TransactionID; got != answered {
					t.Errorf("the planner's call has id %q, want %q, the id of the try that answered it", got, answered)
				}
			})
		}
	}
}

// agentStartingProvider starts another agent run from inside a model call, as a
// customer's own provider can.
type agentStartingProvider struct {
	model.Provider
	startAgent func(context.Context)
}

func (p agentStartingProvider) Complete(ctx context.Context, req *model.Request) (*model.Response, error) {
	p.startAgent(ctx)
	return p.Provider.Complete(ctx, req)
}

func (p agentStartingProvider) Stream(ctx context.Context, req *model.Request) (model.Streamer, error) {
	p.startAgent(ctx)
	return p.Provider.Stream(ctx, req)
}

func TestRunStartedInsideAModelCallKeepsItsOwnTransactionIDs(t *testing.T) {
	for callName, call := range allCalls {
		t.Run(callName, func(t *testing.T) {
			api := newMeteringAPI(t)
			client, err := model.WrapClient(claudeText(t), func(raw model.Provider) model.Provider {
				return agentStartingProvider{Provider: raw, startAgent: func(ctx context.Context) {
					inner := newAgentRun(t, claudeText(t), "run-2", api.meter)
					inner.ctx = ctx
					inner.start(calls(2, call))
				}}
			})
			if err != nil {
				t.Fatal(err)
			}
			newAgentRun(t, client, "run-1", api.meter).start(calls(1, call))
			if ids := transactionIDs(api.sent()); len(ids) != 3 || len(distinct(ids)) != 3 {
				t.Errorf("transaction ids %q, want 3 different ones", ids)
			}
		})
	}
}

func TestPlannerCanChooseACallsTransactionID(t *testing.T) {
	withTraceContext := func(change func(*TraceContext), turn turnFunc) turnFunc {
		return func(ctx context.Context, agent planner.PlannerContext) error {
			own := *GetTraceContext(ctx)
			change(&own)
			return turn(WithTraceContext(ctx, &own), agent)
		}
	}
	ownID := func(tc *TraceContext) { tc.TransactionID = "planner-id" }
	for callName, call := range allCalls {
		t.Run("its own ID is sent/"+callName, func(t *testing.T) {
			api := newMeteringAPI(t)
			newAgentRun(t, claudeText(t), "run-1", api.meter).start(withTraceContext(ownID, calls(1, call)))
			if got := api.onlyPayload(t).TransactionID; got != "planner-id" {
				t.Errorf("transaction id = %q, want the planner's", got)
			}
		})
		t.Run("its own ID is not sent for a failed call/"+callName, func(t *testing.T) {
			api := newMeteringAPI(t)
			client := newOpenAIServer(t, rejectedReply()).client(t)
			newAgentRun(t, client, "run-1", api.meter).start(withTraceContext(ownID, rejectedCall(t, call)))
			if got := api.onlyPayload(t).TransactionID; got == "" || got == "planner-id" {
				t.Errorf("transaction id = %q, want a new one", got)
			}
		})
		t.Run("a copied context with a new name/"+callName, func(t *testing.T) {
			api := newMeteringAPI(t)
			rename := func(tc *TraceContext) { tc.TraceName = "Support" }
			newAgentRun(t, claudeText(t), "run-1", api.meter).start(withTraceContext(rename, calls(2, call)))
			ids := transactionIDs(api.sent())
			if len(ids) != 2 || len(distinct(ids)) != 2 || slices.Contains(ids, "run-1") {
				t.Errorf("transaction ids %q, want 2 different ones and none equal to the run id", ids)
			}
		})
	}
}

type discardSink struct{}

func (discardSink) Send(context.Context, stream.Event) error { return nil }
func (discardSink) Close(context.Context) error              { return nil }

func finishRun(t *testing.T, meter *Meter, runID, phase string) {
	t.Helper()
	data := stream.WorkflowPayload{Phase: phase}
	sink := &MeteringSink{Inner: discardSink{}, Meter: meter}
	if err := sink.Send(context.Background(), stream.Workflow{
		Base: stream.NewBase(stream.EventWorkflow, runID, "session-1", data), Data: data,
	}); err != nil {
		t.Fatal(err)
	}
}

func wantForgotten(t *testing.T, meter *Meter, runID string) {
	t.Helper()
	if traceID, ok := meter.LookupTrace(runID); ok {
		t.Errorf("the meter still holds trace %q for the finished run", traceID)
	}
	if transactionID := meter.lastCall(runID); transactionID != "" {
		t.Errorf("the meter still holds call %q for the finished run", transactionID)
	}
}

func TestFinishedRunIsForgotten(t *testing.T) {
	for _, phase := range []string{"completed", "failed", "canceled"} {
		t.Run(phase, func(t *testing.T) {
			api := newMeteringAPI(t)
			newAgentRun(t, claudeText(t), "run-1", api.meter).start(calls(1, modelClientComplete))
			if got, want := api.meter.lastCall("run-1"), api.onlyPayload(t).TransactionID; got != want {
				t.Fatalf("last call = %q, want %q", got, want)
			}
			finishRun(t, api.meter, "run-1", phase)
			wantForgotten(t, api.meter, "run-1")
		})
	}
}

func TestCallEndingAfterItsRunLeavesNoEntry(t *testing.T) {
	api := newMeteringAPI(t)
	var late *model.ValidatedStream
	newAgentRun(t, claudeText(t), "run-1", api.meter).start(func(ctx context.Context, agent planner.PlannerContext) error {
		if err := modelClientComplete(ctx, agent, textRequest()); err != nil {
			return err
		}
		client, _ := agent.ModelClient(registeredID)
		req := textRequest()
		req.Stream = true
		var err error
		late, err = client.Stream(ctx, req)
		return err
	})
	if api.meter.lastCall("run-1") == "" {
		t.Fatal("the call made during the run was not noted")
	}
	finishRun(t, api.meter, "run-1", "completed")
	if _, err := planner.ConsumeStream(context.Background(), late); err != nil {
		t.Fatal(err)
	}
	if sent := api.sent(); len(sent) != 2 {
		t.Fatalf("payloads sent = %d, want 2", len(sent))
	}
	wantForgotten(t, api.meter, "run-1")
}

func TestCallRecordedWithoutASharedIDGetsANewOne(t *testing.T) {
	api := newMeteringAPI(t)
	recorder := &callRecorder{meter: api.meter}
	recorder.record(context.Background(), modelCall{req: textRequest()})
	if api.onlyPayload(t).TransactionID == "" {
		t.Error("the call was sent without a transaction id")
	}
}
