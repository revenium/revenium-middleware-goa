package revenium

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"sync"
	"testing"

	"goa.design/goa-ai/runtime/agent/model"
	"goa.design/goa-ai/runtime/agent/planner"
	"goa.design/goa-ai/runtime/agent/rawjson"
	"goa.design/goa-ai/runtime/agent/run"
)

// scriptedReply is one answer of a scriptedProvider. A failure is what the call
// ends with, after the early counts if there are any.
type scriptedReply struct {
	input, output         int
	cacheRead, cacheWrite int
	earlyInput            int
	failure               error
	toolNotOffered        bool
}

func (r scriptedReply) usage() model.TokenUsage {
	return model.TokenUsage{
		Model: claudeModel, InputTokens: r.input, OutputTokens: r.output, TotalTokens: r.input + r.output,
		CacheReadTokens: r.cacheRead, CacheWriteTokens: r.cacheWrite,
	}
}

func (r scriptedReply) sentUsage() sentUsage {
	return sentUsage{
		Input: r.input, Output: r.output, Total: r.input + r.output, Read: r.cacheRead, Write: r.cacheWrite,
	}
}

func (r scriptedReply) response() *model.Response {
	var part model.Part = model.TextPart{Text: "Hello"}
	stopReason := "end_turn"
	if r.toolNotOffered {
		part = model.ToolUsePart{ID: "call-1", Name: "not.offered", Input: rawjson.Message(`{}`)}
		stopReason = "tool_use"
	}
	return &model.Response{
		Content: []model.Message{{Role: model.ConversationRoleAssistant, Parts: []model.Part{part}}},
		Usage:   r.usage(), StopReason: stopReason,
	}
}

func (r scriptedReply) stream() *endingStream {
	if r.failure != nil {
		stream := &endingStream{failure: r.failure}
		if r.earlyInput > 0 {
			early := model.TokenUsage{Model: claudeModel, InputTokens: r.earlyInput, TotalTokens: r.earlyInput}
			stream.chunks = []model.Chunk{model.UsageChunk{Usage: early}}
		}
		return stream
	}
	response := r.response()
	stream := &endingStream{stubStream: stubStream{response: response}}
	if !r.toolNotOffered {
		stream.chunks = append(stream.chunks, model.TextChunk{Message: response.Content[0]})
	}
	stream.chunks = append(stream.chunks,
		model.UsageChunk{Usage: response.Usage}, model.StopChunk{Reason: response.StopReason})
	return stream
}

// endingStream is a stubStream that can end with a failure.
type endingStream struct {
	stubStream
	failure error
}

func (s *endingStream) Recv() (model.Chunk, error) {
	chunk, err := s.stubStream.Recv()
	if err == io.EOF && s.failure != nil {
		return nil, s.failure
	}
	return chunk, err
}

// scriptedProvider gives its replies in order, one for each call.
type scriptedProvider struct {
	mu      sync.Mutex
	replies []scriptedReply
}

func scripted(replies ...scriptedReply) *scriptedProvider {
	return &scriptedProvider{replies: slices.Clone(replies)}
}

func (p *scriptedProvider) next() scriptedReply {
	p.mu.Lock()
	defer p.mu.Unlock()
	reply := p.replies[0]
	p.replies = p.replies[1:]
	return reply
}

func (p *scriptedProvider) Complete(context.Context, *model.Request) (*model.Response, error) {
	reply := p.next()
	if reply.failure != nil {
		return nil, reply.failure
	}
	return reply.response(), nil
}

func (p *scriptedProvider) Stream(context.Context, *model.Request) (model.Streamer, error) {
	return p.next().stream(), nil
}

// customerLayer is what a customer's own type between two MeteringPlanners does
// to the model client it is given.
type customerLayer func(model.Provider) model.Provider

type customerContext struct {
	planner.PlannerContext
	t     *testing.T
	layer customerLayer
}

func (c customerContext) ModelClient(id string) (model.Client, bool) {
	metered, _ := c.PlannerContext.ModelClient(id)
	client, err := model.WrapClient(metered, c.layer)
	if err != nil {
		c.t.Fatal(err)
	}
	return client, true
}

func (c customerContext) PlannerModelClient(id string) (planner.PlannerModelClient, bool) {
	client, _ := c.ModelClient(id)
	return fakePlannerContext{client: client}.PlannerModelClient(id)
}

// customerProvider replaces one or both ways to call a model.
type customerProvider struct {
	model.Provider
	complete func(context.Context, *model.Request) (*model.Response, error)
	stream   func(context.Context, *model.Request) (model.Streamer, error)
}

func (p customerProvider) Complete(ctx context.Context, req *model.Request) (*model.Response, error) {
	if p.complete == nil {
		return p.Provider.Complete(ctx, req)
	}
	return p.complete(ctx, req)
}

func (p customerProvider) Stream(ctx context.Context, req *model.Request) (model.Streamer, error) {
	if p.stream == nil {
		return p.Provider.Stream(ctx, req)
	}
	return p.stream(ctx, req)
}

func passOn(metered model.Provider) model.Provider { return metered }

func changeStream(change func(model.Streamer) model.Streamer) customerLayer {
	return func(metered model.Provider) model.Provider {
		return customerProvider{Provider: metered, stream: func(ctx context.Context, req *model.Request) (model.Streamer, error) {
			stream, err := metered.Stream(ctx, req)
			if err != nil {
				return nil, err
			}
			return change(stream), nil
		}}
	}
}

// planNested runs one turn of len(layers)+1 nested MeteringPlanners. The first
// layer is the one nearest the provider.
func planNested(t *testing.T, meter *Meter, provider model.Provider, layers []customerLayer, turn turnFunc) error {
	t.Helper()
	rc := run.Context{RunID: "run-1"}
	metered := func(inner planner.Planner) *MeteringPlanner {
		return &MeteringPlanner{Inner: inner, Meter: meter, AgentID: "demo.assistant"}
	}
	var next planner.Planner = planFunc(func(ctx context.Context, agent planner.PlannerContext) (*planner.PlanResult, error) {
		return nil, turn(ctx, agent)
	})
	for _, layer := range slices.Backward(layers) {
		below := metered(next)
		next = planFunc(func(ctx context.Context, agent planner.PlannerContext) (*planner.PlanResult, error) {
			return below.PlanStart(ctx, &planner.PlanInput{
				Agent: customerContext{PlannerContext: agent, t: t, layer: layer}, RunContext: rc,
			})
		})
	}
	_, err := metered(next).PlanStart(context.Background(), &planner.PlanInput{
		Agent: fakePlannerContext{client: stubClient(t, provider)}, RunContext: rc,
	})
	return err
}

const routedID = "routed"

// routedContext has a second client, the one the customer's own client calls.
type routedContext struct {
	fakePlannerContext
	target model.Client
}

func (c routedContext) ModelClient(id string) (model.Client, bool) {
	if id == routedID {
		return c.target, true
	}
	return c.fakePlannerContext.ModelClient(id)
}

// planRouted runs one turn of one MeteringPlanner. The model client the turn
// calls is the customer's own: it is layer around another metered client.
func planRouted(t *testing.T, meter *Meter, provider model.Provider, layer customerLayer, turn turnFunc) error {
	t.Helper()
	var routed model.Provider
	router := customerProvider{
		complete: func(ctx context.Context, req *model.Request) (*model.Response, error) {
			return routed.Complete(ctx, req)
		},
		stream: func(ctx context.Context, req *model.Request) (model.Streamer, error) {
			return routed.Stream(ctx, req)
		},
	}
	metered := &MeteringPlanner{Meter: meter, AgentID: "demo.assistant", Inner: planFunc(
		func(ctx context.Context, agent planner.PlannerContext) (*planner.PlanResult, error) {
			target, _ := agent.ModelClient(routedID)
			routed = layer(checkedProvider{target})
			return nil, turn(ctx, agent)
		})}
	_, err := metered.PlanStart(context.Background(), &planner.PlanInput{
		Agent: routedContext{
			fakePlannerContext: fakePlannerContext{client: stubClient(t, router)}, target: stubClient(t, provider),
		},
		RunContext: run.Context{RunID: "run-1"},
	})
	return err
}

// postponed holds what the customer's code does after the turn.
type postponed struct{ steps []func() }

func (p *postponed) add(step func()) { p.steps = append(p.steps, step) }

// finish also runs the steps that other steps add.
func (p *postponed) finish() {
	for len(p.steps) > 0 {
		step := p.steps[0]
		p.steps = p.steps[1:]
		step()
	}
}

func (p *postponed) close(stream model.Streamer) { p.add(func() { _ = stream.Close() }) }

type closeWith struct {
	model.Streamer
	close func()
}

func (s closeWith) Close() error {
	s.close()
	return nil
}

func (p *postponed) closeLate() customerLayer {
	return changeStream(func(stream model.Streamer) model.Streamer {
		return closeWith{stream, func() { p.close(stream) }}
	})
}

func readToEnd(stream model.Streamer) error {
	for {
		if _, err := stream.Recv(); err != nil {
			return err
		}
	}
}

// answerFrom reads the metered stream and then answers with the fallback's.
func answerFrom(fallback model.Provider, closeMetered func(model.Streamer)) customerLayer {
	return func(metered model.Provider) model.Provider {
		return customerProvider{Provider: metered, stream: func(ctx context.Context, req *model.Request) (model.Streamer, error) {
			stream, err := metered.Stream(ctx, req)
			if err != nil {
				return nil, err
			}
			_ = readToEnd(stream)
			closeMetered(stream)
			return fallback.Stream(ctx, req)
		}}
	}
}

// failAfterBackup makes the metered call, then calls the backup, which is
// refused, and fails with what report makes of the two errors.
func failAfterBackup(backup model.Provider, report func(primary, backup error) error) customerLayer {
	return func(metered model.Provider) model.Provider {
		return customerProvider{
			complete: func(ctx context.Context, req *model.Request) (*model.Response, error) {
				_, primaryErr := metered.Complete(ctx, req)
				_, backupErr := backup.Complete(ctx, req)
				return nil, report(primaryErr, backupErr)
			},
			stream: func(ctx context.Context, req *model.Request) (model.Streamer, error) {
				var failures [2]error
				for i, provider := range []model.Provider{metered, backup} {
					stream, err := provider.Stream(ctx, req)
					if err != nil {
						return nil, err
					}
					failures[i] = readToEnd(stream)
					_ = stream.Close()
				}
				return &endingStream{failure: report(failures[0], failures[1])}, nil
			},
		}
	}
}

// answerBefore answers with the fallback's stream after the first few chunks of
// the metered one, which goes on after the turn.
func (p *postponed) answerBefore(fallback model.Provider, chunksRead int) customerLayer {
	return func(metered model.Provider) model.Provider {
		return customerProvider{Provider: metered, stream: func(ctx context.Context, req *model.Request) (model.Streamer, error) {
			stream, err := metered.Stream(ctx, req)
			if err != nil {
				return nil, err
			}
			for range chunksRead {
				if _, err := stream.Recv(); err != nil {
					return nil, err
				}
			}
			p.add(func() {
				_ = readToEnd(stream)
				_ = stream.Close()
			})
			return fallback.Stream(ctx, req)
		}}
	}
}

// twoMeteredStreams makes two metered calls and answers with one of them.
func twoMeteredStreams(answer int, closeStream func(model.Streamer)) customerLayer {
	return func(metered model.Provider) model.Provider {
		return customerProvider{Provider: metered, stream: func(ctx context.Context, req *model.Request) (model.Streamer, error) {
			var streams [2]model.Streamer
			for i := range streams {
				stream, err := metered.Stream(ctx, req)
				if err != nil {
					return nil, err
				}
				streams[i] = stream
			}
			unused := streams[1-answer]
			_ = readToEnd(unused)
			closeStream(unused)
			return closeWith{streams[answer], func() { closeStream(streams[answer]) }}, nil
		}}
	}
}

// twoMeteredCalls makes two metered calls and answers with the second.
func twoMeteredCalls(metered model.Provider) model.Provider {
	return customerProvider{
		complete: func(ctx context.Context, req *model.Request) (*model.Response, error) {
			if _, err := metered.Complete(ctx, req); err != nil {
				return nil, err
			}
			return metered.Complete(ctx, req)
		},
		stream: twoMeteredStreams(1, closeNow)(metered).Stream,
	}
}

// closingUnread opens a metered stream, closes it before reading any of it, and
// then calls next.
func closingUnread(metered, next model.Provider) model.Provider {
	return customerProvider{Provider: next, stream: func(ctx context.Context, req *model.Request) (model.Streamer, error) {
		stream, err := metered.Stream(ctx, req)
		if err != nil {
			return nil, err
		}
		_ = stream.Close()
		return next.Stream(ctx, req)
	}}
}

// checkedProvider puts goa-ai's own check of a reply above a provider.
type checkedProvider struct{ client model.Client }

func (p checkedProvider) Complete(ctx context.Context, req *model.Request) (*model.Response, error) {
	return p.client.Complete(ctx, req)
}

func (p checkedProvider) Stream(ctx context.Context, req *model.Request) (model.Streamer, error) {
	stream, err := p.client.Stream(ctx, req)
	if err != nil {
		return nil, err
	}
	return stream, nil
}

func closeNow(stream model.Streamer) { _ = stream.Close() }

func refusedReply(input, output int) scriptedReply {
	return scriptedReply{input: input, output: output}.refused()
}

func (r scriptedReply) refused() scriptedReply {
	r.failure = model.RetainUsage(errors.New("refused"), r.usage())
	return r
}

func withOwnTransactionID(id string, turn turnFunc) turnFunc {
	return func(ctx context.Context, agent planner.PlannerContext) error {
		own := *GetTraceContext(ctx)
		own.TransactionID = id
		return turn(WithTraceContext(ctx, &own), agent)
	}
}

func wantIDs(t *testing.T, api *meteringAPI, payloads, different int) {
	t.Helper()
	ids := transactionIDs(api.sent())
	if len(ids) != payloads || len(distinct(ids)) != different || slices.Contains(ids, "") {
		t.Errorf("sent ids %q, want %d payloads with %d different ids", ids, payloads, different)
	}
	if last := api.meter.lastCall("run-1"); !slices.Contains(ids, last) {
		t.Errorf("a child run would name call %q as its parent, which is not one of the sent ids %q", last, ids)
	}
}

// wantCountsByCall checks that the payloads with one ID all have the counts of
// one call, and that each wanted call has an ID.
func wantCountsByCall(t *testing.T, api *meteringAPI, want ...scriptedReply) {
	t.Helper()
	countsByID := map[string]sentUsage{}
	for _, payload := range api.sent() {
		counts, seen := countsByID[payload.TransactionID]
		if seen && counts != usageOf(payload) {
			t.Errorf("id %q was sent with counts %+v and %+v", payload.TransactionID, counts, usageOf(payload))
		}
		countsByID[payload.TransactionID] = usageOf(payload)
	}
	sent := slices.Collect(maps.Values(countsByID))
	for _, reply := range want {
		if !slices.Contains(sent, reply.sentUsage()) {
			t.Errorf("sent counts %+v, want one id with %+v", sent, reply.sentUsage())
		}
	}
}

func TestNestedPlannersSendOneIDForEachStreamedCall(t *testing.T) {
	answer, otherAnswer := scriptedReply{input: 500, output: 100}, scriptedReply{input: 700, output: 50}
	refused := refusedReply(300, 20)
	refusedByCheck := scriptedReply{input: 400, output: 30, toolNotOffered: true}

	cases := map[string]struct {
		metered      []scriptedReply
		layers       func(*postponed) []customerLayer
		ownID        bool
		turnFails    bool
		payloads     int
		differentIDs int
	}{
		"closed late": {
			metered:  []scriptedReply{answer},
			layers:   func(later *postponed) []customerLayer { return []customerLayer{later.closeLate()} },
			payloads: 2, differentIDs: 1,
		},
		"never closed": {
			metered: []scriptedReply{answer},
			layers: func(*postponed) []customerLayer {
				return []customerLayer{changeStream(func(stream model.Streamer) model.Streamer {
					return closeWith{stream, func() {}}
				})}
			},
			payloads: 1, differentIDs: 1,
		},
		"closed late, planner's own ID": {
			metered: []scriptedReply{answer}, ownID: true,
			layers:   func(later *postponed) []customerLayer { return []customerLayer{later.closeLate()} },
			payloads: 2, differentIDs: 1,
		},
		"refused, closed late": {
			metered: []scriptedReply{refused}, turnFails: true,
			layers:   func(later *postponed) []customerLayer { return []customerLayer{later.closeLate()} },
			payloads: 2, differentIDs: 1,
		},
		"refused, then answered by an unmetered client": {
			metered: []scriptedReply{refused},
			layers: func(*postponed) []customerLayer {
				return []customerLayer{answerFrom(scripted(answer), closeNow)}
			},
			payloads: 2, differentIDs: 2,
		},
		"refused and closed late, then answered by an unmetered client": {
			metered: []scriptedReply{refused},
			layers: func(later *postponed) []customerLayer {
				return []customerLayer{answerFrom(scripted(answer), later.close)}
			},
			payloads: 2, differentIDs: 2,
		},
		"refused, then answered by an unmetered client, planner's own ID": {
			metered: []scriptedReply{refused}, ownID: true,
			layers: func(*postponed) []customerLayer {
				return []customerLayer{answerFrom(scripted(answer), closeNow)}
			},
			payloads: 2, differentIDs: 2,
		},
		"refused, then refused by an unmetered client with equal counts": {
			metered: []scriptedReply{refused}, turnFails: true,
			layers: func(*postponed) []customerLayer {
				return []customerLayer{answerFrom(scripted(refusedReply(300, 20)), closeNow)}
			},
			payloads: 2, differentIDs: 2,
		},
		"answer dropped, then refused by an unmetered client": {
			metered: []scriptedReply{answer}, turnFails: true,
			layers: func(*postponed) []customerLayer {
				return []customerLayer{answerFrom(scripted(refused), closeNow)}
			},
			payloads: 2, differentIDs: 2,
		},
		"refused by goa-ai's check between the planners": {
			metered: []scriptedReply{refusedByCheck}, turnFails: true,
			layers: func(*postponed) []customerLayer {
				return []customerLayer{func(metered model.Provider) model.Provider {
					return checkedProvider{stubClient(t, metered)}
				}}
			},
			payloads: 2, differentIDs: 1,
		},
		"refused by goa-ai's check between the planners, closed late": {
			metered: []scriptedReply{refusedByCheck}, turnFails: true,
			layers: func(later *postponed) []customerLayer {
				return []customerLayer{func(metered model.Provider) model.Provider {
					return checkedProvider{stubClient(t, later.closeLate()(metered))}
				}}
			},
			payloads: 2, differentIDs: 1,
		},
		"an answer, then a refused call, the answer is used": {
			metered: []scriptedReply{answer, refused},
			layers: func(*postponed) []customerLayer {
				return []customerLayer{twoMeteredStreams(0, closeNow)}
			},
			payloads: 3, differentIDs: 2,
		},
		"an answer, then a refused call, the answer is used, both closed late": {
			metered: []scriptedReply{answer, refused},
			layers: func(later *postponed) []customerLayer {
				return []customerLayer{twoMeteredStreams(0, later.close)}
			},
			payloads: 3, differentIDs: 2,
		},
		"two answers, both closed late": {
			metered: []scriptedReply{answer, otherAnswer},
			layers: func(later *postponed) []customerLayer {
				return []customerLayer{twoMeteredStreams(1, later.close)}
			},
			payloads: 3, differentIDs: 2,
		},
		"customer's own counts first, metered stream read later": {
			metered: []scriptedReply{answer},
			layers: func(later *postponed) []customerLayer {
				return []customerLayer{later.answerBefore(scripted(answer), 0)}
			},
			payloads: 2, differentIDs: 1,
		},
		"customer's own counts, a newer metered stream closed unread, the older one read later": {
			metered: []scriptedReply{answer, otherAnswer},
			layers: func(later *postponed) []customerLayer {
				return []customerLayer{func(metered model.Provider) model.Provider {
					return later.answerBefore(closingUnread(metered, scripted(answer)), 0)(metered)
				}}
			},
			payloads: 2, differentIDs: 1,
		},
		"three planners, closed late nearest the provider": {
			metered:  []scriptedReply{answer},
			layers:   func(later *postponed) []customerLayer { return []customerLayer{later.closeLate(), passOn} },
			payloads: 3, differentIDs: 1,
		},
		"three planners, closed late nearest the planner": {
			metered:  []scriptedReply{answer},
			layers:   func(later *postponed) []customerLayer { return []customerLayer{passOn, later.closeLate()} },
			payloads: 3, differentIDs: 1,
		},
		"three planners, closed late at both places": {
			metered: []scriptedReply{answer},
			layers: func(later *postponed) []customerLayer {
				return []customerLayer{later.closeLate(), later.closeLate()}
			},
			payloads: 3, differentIDs: 1,
		},
	}
	for name, tc := range cases {
		for callName, call := range streamCalls {
			t.Run(name+"/"+callName, func(t *testing.T) {
				api, later := newMeteringAPI(t), &postponed{}
				turn := calls(1, call)
				if tc.ownID {
					turn = withOwnTransactionID("planner-id", turn)
				}
				err := planNested(t, api.meter, scripted(tc.metered...), tc.layers(later), turn)
				if (err != nil) != tc.turnFails {
					t.Errorf("planner got error %v, want one: %t", err, tc.turnFails)
				}
				later.finish()
				wantIDs(t, api, tc.payloads, tc.differentIDs)
			})
		}
	}
}

// An unmetered client answers while the metered stream is still open. The
// metered call is another call, but that is only certain once it is refused.
func TestMeteredStreamThatEndsAfterAnUnmeteredAnswer(t *testing.T) {
	refusedEarlyCounts := refusedReply(300, 20)
	refusedEarlyCounts.earlyInput = 300
	outcomes := map[string]struct {
		metered      scriptedReply
		chunksRead   int
		differentIDs int
	}{
		"refused with no early counts": {metered: refusedReply(300, 20), differentIDs: 2},
		"refused after early counts":   {metered: refusedEarlyCounts, chunksRead: 1, differentIDs: 2},
		"answered":                     {metered: scriptedReply{input: 500, output: 100}, differentIDs: 1},
	}
	for name, tc := range outcomes {
		for callName, call := range streamCalls {
			for _, ownID := range []bool{false, true} {
				turn := calls(1, call)
				suffix := "/" + callName
				if ownID {
					turn = withOwnTransactionID("planner-id", turn)
					suffix += "/planner's own ID"
				}
				play := func(t *testing.T, layersAbove ...customerLayer) *meteringAPI {
					t.Helper()
					api, later := newMeteringAPI(t), &postponed{}
					unmetered := scripted(scriptedReply{input: 700, output: 50})
					layers := append(layersAbove, later.answerBefore(unmetered, tc.chunksRead))
					if err := planNested(t, api.meter, scripted(tc.metered), layers, turn); err != nil {
						t.Fatal(err)
					}
					later.finish()
					return api
				}
				t.Run("two planners/"+name+suffix, func(t *testing.T) {
					wantIDs(t, play(t), 2, tc.differentIDs)
				})
				t.Run("three planners/"+name+suffix, func(t *testing.T) {
					wantIDs(t, play(t, passOn), 3, tc.differentIDs)
				})
			}
		}
	}
}

func TestRefusedCallAnsweredByAnUnmeteredClientIsARecordOfItsOwn(t *testing.T) {
	for callName, call := range allCalls {
		t.Run(callName, func(t *testing.T) {
			api := newMeteringAPI(t)
			unmetered := fakePlannerContext{client: stubClient(t, scripted(scriptedReply{input: 700, output: 50}))}
			rc := run.Context{RunID: "run-1"}
			inside := &MeteringPlanner{Meter: api.meter, AgentID: "demo.assistant", Inner: planFunc(
				func(ctx context.Context, agent planner.PlannerContext) (*planner.PlanResult, error) {
					return nil, call(ctx, agent, textRequest())
				})}
			outside := &MeteringPlanner{Meter: api.meter, AgentID: "demo.assistant", Inner: planFunc(
				func(ctx context.Context, agent planner.PlannerContext) (*planner.PlanResult, error) {
					return inside.PlanStart(ctx, &planner.PlanInput{
						Agent: secondTry{PlannerContext: agent, t: t, fallback: unmetered}, RunContext: rc,
					})
				})}
			if _, err := outside.PlanStart(context.Background(), &planner.PlanInput{
				Agent: fakePlannerContext{client: stubClient(t, scripted(refusedReply(300, 20)))}, RunContext: rc,
			}); err != nil {
				t.Fatal(err)
			}
			wantIDs(t, api, 2, 2)
		})
	}
}

func TestRefusedCallAndItsRefusedBackupAreTwoRecordsWhenBothErrorsAreReported(t *testing.T) {
	const countsKept = "backup's counts kept around the metered call's error"
	reports := map[string]func(primary, backup error) error{
		"joined":  func(primary, backup error) error { return errors.Join(backup, primary) },
		"wrapped": func(primary, backup error) error { return fmt.Errorf("fallback: %w (primary: %w)", backup, primary) },
		countsKept: func(primary, backup error) error {
			return model.RetainUsage(fmt.Errorf("fallback: %v, after primary: %w", backup, primary), *model.UsageFromError(backup))
		},
	}
	for name, report := range reports {
		primary := refusedReply(300, 20)
		backups := map[string]scriptedReply{"": refusedReply(700, 50)}
		// With equal counts the last report is a known limit: one record.
		if name != countsKept {
			backups["/equal counts"] = refusedReply(300, 20)
		}
		for counts, backup := range backups {
			for callName, call := range allCalls {
				check := func(t *testing.T, api *meteringAPI, err error) {
					t.Helper()
					if err == nil {
						t.Error("planner got no error for two refused calls")
					}
					wantIDs(t, api, 2, 2)
					wantCountsByCall(t, api, primary, backup)
					for _, payload := range api.sent() {
						if got := usageOf(payload); got != primary.sentUsage() && got != backup.sentUsage() {
							t.Errorf("sent counts %+v, which neither call had", got)
						}
					}
				}
				t.Run(name+"/"+callName+counts, func(t *testing.T) {
					api, layer := newMeteringAPI(t), failAfterBackup(scripted(backup), report)
					check(t, api, planNested(t, api.meter, scripted(primary), []customerLayer{layer}, calls(1, call)))
				})
				t.Run("one planner/"+name+"/"+callName+counts, func(t *testing.T) {
					api, layer := newMeteringAPI(t), failAfterBackup(scripted(backup), report)
					check(t, api, planRouted(t, api.meter, scripted(primary), layer, calls(1, call)))
				})
			}
		}
	}
}

func TestDroppedAnswerAndARefusedCallWithOtherCountsAreTwoRecords(t *testing.T) {
	answer := scriptedReply{input: 300, output: 20, cacheRead: 40, cacheWrite: 60}
	refusals := map[string]scriptedReply{
		"other output":       {input: 300, output: 21, cacheRead: 40, cacheWrite: 60},
		"other cache reads":  {input: 300, output: 20, cacheRead: 41, cacheWrite: 60},
		"other cache writes": {input: 300, output: 20, cacheRead: 40, cacheWrite: 61},
	}
	onlyBackup := func(_, backup error) error { return backup }
	for name, reply := range refusals {
		for callName, call := range allCalls {
			t.Run(name+"/"+callName, func(t *testing.T) {
				api := newMeteringAPI(t)
				layer := failAfterBackup(scripted(reply.refused()), onlyBackup)
				if err := planNested(t, api.meter, scripted(answer), []customerLayer{layer}, calls(1, call)); err == nil {
					t.Error("planner got no error for a refused call")
				}
				wantIDs(t, api, 2, 2)
				wantCountsByCall(t, api, answer, reply)
			})
		}
	}
}

func TestNestedPlannersSendTheUsedAnswersCountsWithItsID(t *testing.T) {
	dropped, used := scriptedReply{input: 500, output: 100}, scriptedReply{input: 700, output: 50}
	for callName, call := range allCalls {
		t.Run(callName, func(t *testing.T) {
			api := newMeteringAPI(t)
			if err := planNested(t, api.meter, scripted(dropped, used), []customerLayer{twoMeteredCalls}, calls(1, call)); err != nil {
				t.Fatal(err)
			}
			wantIDs(t, api, 3, 2)
			wantCountsByCall(t, api, dropped, used)
		})
	}
}

func TestSlowMeteredCallEndingAfterAnUnmeteredAnswerIsARecordOfItsOwn(t *testing.T) {
	for callName, call := range completeCalls {
		t.Run(callName, func(t *testing.T) {
			api := newMeteringAPI(t)
			unmetered, metered := scripted(scriptedReply{input: 700, output: 50}), scripted(scriptedReply{input: 500, output: 100})
			started, answered, ended := make(chan struct{}), make(chan struct{}), make(chan struct{})
			slow := customerProvider{Provider: metered, complete: func(ctx context.Context, req *model.Request) (*model.Response, error) {
				close(started)
				<-answered
				return metered.Complete(ctx, req)
			}}
			impatient := func(metered model.Provider) model.Provider {
				return customerProvider{Provider: metered, complete: func(ctx context.Context, req *model.Request) (*model.Response, error) {
					go func() {
						defer close(ended)
						_, _ = metered.Complete(ctx, req)
					}()
					<-started
					return unmetered.Complete(ctx, req)
				}}
			}
			err := planNested(t, api.meter, slow, []customerLayer{impatient}, calls(1, call))
			close(answered)
			<-ended
			if err != nil {
				t.Fatal(err)
			}
			wantIDs(t, api, 2, 2)
		})
	}
}

// uncomparableError panics when it is compared with ==, as an error returned by
// value can when it holds a decoded reply.
type uncomparableError struct {
	body  any
	cause error
}

func (e uncomparableError) Error() string { return "refused" }
func (e uncomparableError) Unwrap() error { return e.cause }

// uncomparableJoinedError is the same for an error that wraps two others.
type uncomparableJoinedError struct {
	body          any
	first, second error
}

func (e uncomparableJoinedError) Error() string   { return "refused" }
func (e uncomparableJoinedError) Unwrap() []error { return []error{e.first, e.second} }

func TestRefusalThatCannotBeComparedIsRecordedOnce(t *testing.T) {
	body := map[string]any{"code": 1}
	withCounts := refusedReply(300, 20).failure
	failures := map[string]error{
		"wraps one error":  uncomparableError{body: body, cause: withCounts},
		"wraps two errors": uncomparableJoinedError{body: body, first: errors.New("connection closed"), second: withCounts},
	}
	for name, failure := range failures {
		for callName, call := range allCalls {
			t.Run(name+"/"+callName, func(t *testing.T) {
				api := newMeteringAPI(t)
				refused := scripted(scriptedReply{failure: failure})
				if err := planNested(t, api.meter, refused, []customerLayer{passOn}, calls(1, call)); err == nil {
					t.Error("planner got no error for a refused call")
				}
				wantIDs(t, api, 2, 1)
			})
		}
	}
}

// copiedStream is read from a channel that a goroutine of the customer fills.
type copiedStream struct {
	model.Streamer
	received chan receivedChunk
}

type receivedChunk struct {
	chunk model.Chunk
	err   error
}

func (s copiedStream) Recv() (model.Chunk, error) {
	next := <-s.received
	return next.chunk, next.err
}

func (s copiedStream) Close() error { return nil }

func copyInBackground(background *sync.WaitGroup) customerLayer {
	return changeStream(func(stream model.Streamer) model.Streamer {
		copied := copiedStream{Streamer: stream, received: make(chan receivedChunk, 1)}
		background.Go(func() {
			defer func() { _ = stream.Close() }()
			for {
				chunk, err := stream.Recv()
				copied.received <- receivedChunk{chunk, err}
				if err != nil {
					return
				}
			}
		})
		return copied
	})
}

func closeInBackground(background *sync.WaitGroup) customerLayer {
	return changeStream(func(stream model.Streamer) model.Streamer {
		return closeWith{stream, func() { background.Go(func() { _ = stream.Close() }) }}
	})
}

func TestStreamClosedInTheBackgroundHasOneID(t *testing.T) {
	const times = 200
	layers := map[string]func(*sync.WaitGroup) []customerLayer{
		"closed by a goroutine": func(background *sync.WaitGroup) []customerLayer {
			return []customerLayer{closeInBackground(background)}
		},
		"copied by a goroutine": func(background *sync.WaitGroup) []customerLayer {
			return []customerLayer{copyInBackground(background)}
		},
		"three planners, copied by a goroutine at both places": func(background *sync.WaitGroup) []customerLayer {
			return []customerLayer{copyInBackground(background), copyInBackground(background)}
		},
	}
	for name, between := range layers {
		for callName, call := range streamCalls {
			t.Run(name+"/"+callName, func(t *testing.T) {
				api := newMeteringAPI(t)
				var background sync.WaitGroup
				planners := len(between(&background)) + 1
				for i := range times {
					provider := scripted(scriptedReply{input: i + 1, output: 1})
					if err := planNested(t, api.meter, provider, between(&background), calls(1, call)); err != nil {
						t.Fatal(err)
					}
					background.Wait()
					api.meter.Flush()
				}
				idsByCall := map[int][]string{}
				for _, payload := range api.sent() {
					idsByCall[payload.InputTokenCount] = append(idsByCall[payload.InputTokenCount], payload.TransactionID)
				}
				wrong := 0
				for i := range times {
					if ids := idsByCall[i+1]; len(ids) != planners || len(distinct(ids)) != 1 {
						wrong++
					}
				}
				if wrong > 0 {
					t.Errorf("%d of %d calls were not sent %d times with one id", wrong, times, planners)
				}
			})
		}
	}
}
