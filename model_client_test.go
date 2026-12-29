package revenium

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	anthropicsdk "github.com/anthropics/anthropic-sdk-go"
	anthropicoption "github.com/anthropics/anthropic-sdk-go/option"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime"
	openaisdk "github.com/openai/openai-go/v3"
	openaioption "github.com/openai/openai-go/v3/option"

	"goa.design/goa-ai/features/model/anthropic"
	"goa.design/goa-ai/features/model/bedrock"
	"goa.design/goa-ai/features/model/openai"
	"goa.design/goa-ai/runtime/agent/api"
	"goa.design/goa-ai/runtime/agent/engine"
	"goa.design/goa-ai/runtime/agent/model"
	"goa.design/goa-ai/runtime/agent/planner"
	"goa.design/goa-ai/runtime/agent/rawjson"
	"goa.design/goa-ai/runtime/agent/run"
	"goa.design/goa-ai/runtime/agent/runtime"
	storageinmem "goa.design/goa-ai/runtime/agent/storage/inmem"
	"goa.design/goa-ai/runtime/agent/tools"
)

const (
	openAIModel    = "gpt-6.1-sol"
	claudeModel    = "claude-sonnet-4-5"
	registeredID   = "openai"
	textItem       = `{"id":"m1","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"Hello","annotations":[],"logprobs":[]}]}`
	brokenToolItem = `{"id":"f1","type":"function_call","call_id":"call-1","name":"weather_lookup","status":"completed","arguments":"{\"city\":"}`
	searchItem     = `{"id":"s1","type":"tool_search_call","call_id":"search-1","execution":"client","status":"completed","arguments":{"query":"weather"}}`
)

type sentUsage struct {
	Input, Output, Total, Read, Write int
}

func usageOf(p MeteringPayload) sentUsage {
	return sentUsage{p.InputTokenCount, p.OutputTokenCount, p.TotalTokenCount, p.CacheReadTokenCount, p.CacheCreationTokenCount}
}

// clientCall makes one model call the way a planner would.
type clientCall func(context.Context, planner.PlannerContext, *model.Request) error

func modelClientComplete(ctx context.Context, agent planner.PlannerContext, req *model.Request) error {
	client, _ := agent.ModelClient(registeredID)
	_, err := client.Complete(ctx, req)
	return err
}

func modelClientStream(ctx context.Context, agent planner.PlannerContext, req *model.Request) error {
	client, _ := agent.ModelClient(registeredID)
	req.Stream = true
	stream, err := client.Stream(ctx, req)
	if err != nil {
		return err
	}
	_, err = planner.ConsumeStream(ctx, stream)
	return err
}

func plannerClientComplete(ctx context.Context, agent planner.PlannerContext, req *model.Request) error {
	client, _ := agent.PlannerModelClient(registeredID)
	_, err := client.Complete(ctx, req)
	return err
}

func plannerClientStream(ctx context.Context, agent planner.PlannerContext, req *model.Request) error {
	client, _ := agent.PlannerModelClient(registeredID)
	req.Stream = true
	_, err := client.Stream(ctx, req)
	return err
}

var (
	completeCalls = map[string]clientCall{
		"ModelClient complete":        modelClientComplete,
		"PlannerModelClient complete": plannerClientComplete,
	}
	streamCalls = map[string]clientCall{
		"ModelClient stream":        modelClientStream,
		"PlannerModelClient stream": plannerClientStream,
	}
	allCalls = map[string]clientCall{
		"ModelClient complete":        modelClientComplete,
		"PlannerModelClient complete": plannerClientComplete,
		"ModelClient stream":          modelClientStream,
		"PlannerModelClient stream":   plannerClientStream,
	}
)

// fakePlannerContext hands out goa-ai clients. Its planner client follows
// goa-ai's own: Complete delegates, Stream drains through ConsumeStream.
type fakePlannerContext struct {
	planner.PlannerContext
	client model.Client
}

func (f fakePlannerContext) ModelClient(string) (model.Client, bool) { return f.client, true }

func (f fakePlannerContext) PlannerModelClient(string) (planner.PlannerModelClient, bool) {
	return fakePlannerClient(f), true
}

type fakePlannerClient fakePlannerContext

func (f fakePlannerClient) Complete(ctx context.Context, req *model.Request) (*model.Response, error) {
	return f.client.Complete(ctx, req)
}

func (f fakePlannerClient) Stream(ctx context.Context, req *model.Request) (planner.StreamSummary, error) {
	stream, err := f.client.Stream(ctx, req)
	if err != nil {
		return planner.StreamSummary{}, err
	}
	return planner.ConsumeStream(ctx, stream)
}

type planFunc func(context.Context, planner.PlannerContext) (*planner.PlanResult, error)

func (f planFunc) PlanStart(ctx context.Context, in *planner.PlanInput) (*planner.PlanResult, error) {
	return f(ctx, in.Agent)
}

func (f planFunc) PlanResume(ctx context.Context, in *planner.PlanResumeInput) (*planner.PlanResult, error) {
	return f(ctx, in.Agent)
}

// meteringAPI is a local metering endpoint that keeps every payload it gets.
type meteringAPI struct {
	meter    *Meter
	mu       sync.Mutex
	payloads []MeteringPayload
}

func newMeteringAPI(t *testing.T) *meteringAPI {
	t.Helper()
	received := &meteringAPI{}
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		var payload MeteringPayload
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Errorf("decode metering payload: %v", err)
		}
		received.mu.Lock()
		defer received.mu.Unlock()
		received.payloads = append(received.payloads, payload)
	}))
	t.Cleanup(srv.Close)
	meter, err := NewMeter(WithAPIKey("hak_test"), WithBaseURL(srv.URL))
	if err != nil {
		t.Fatal(err)
	}
	received.meter = meter
	return received
}

func (a *meteringAPI) sent() []MeteringPayload {
	a.meter.Flush()
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.payloads
}

func (a *meteringAPI) onlyPayload(t *testing.T) MeteringPayload {
	t.Helper()
	sent := a.sent()
	if len(sent) != 1 {
		t.Fatalf("payloads sent = %d, want 1: %+v", len(sent), sent)
	}
	return sent[0]
}

func (a *meteringAPI) wantNoPayload(t *testing.T) {
	t.Helper()
	if sent := a.sent(); len(sent) != 0 {
		t.Fatalf("payloads sent = %d, want 0: %+v", len(sent), sent)
	}
}

// plan runs one planner turn through MeteringPlanner and returns its error.
func (a *meteringAPI) plan(ctx context.Context, provider string, client model.Client, turn func(context.Context, planner.PlannerContext) error) error {
	metered := &MeteringPlanner{
		Inner: planFunc(func(ctx context.Context, agent planner.PlannerContext) (*planner.PlanResult, error) {
			return nil, turn(ctx, agent)
		}),
		Meter: a.meter, AgentID: "demo.assistant", Provider: provider,
	}
	_, err := metered.PlanStart(ctx, &planner.PlanInput{
		Agent: fakePlannerContext{client: client}, RunContext: run.Context{RunID: "run-1"},
	})
	return err
}

func (a *meteringAPI) planCall(provider string, client model.Client, call clientCall, req *model.Request) error {
	return a.plan(context.Background(), provider, client, func(ctx context.Context, agent planner.PlannerContext) error {
		return call(ctx, agent, req)
	})
}

func textRequest() *model.Request {
	return &model.Request{
		ModelClass: model.ModelClassDefault,
		MaxTokens:  1000,
		Messages: []*model.Message{{
			Role:  model.ConversationRoleUser,
			Parts: []model.Part{model.TextPart{Text: "Forecast for Paris"}},
		}},
	}
}

func toolRequest(t *testing.T, deferred bool) *model.Request {
	t.Helper()
	input, err := model.AdvertisedToolInputFromSchema(rawjson.Message(
		`{"type":"object","properties":{"city":{"type":"string"}},"required":["city"],"additionalProperties":false}`))
	if err != nil {
		t.Fatal(err)
	}
	req := textRequest()
	req.Tools = []*model.ToolDefinition{{
		Name:        "weather.lookup",
		Description: "Weather forecasts for a city.",
		Search:      tools.NewSearchDocument("weather lookup forecasts for a city"),
		Deferred:    deferred,
		Input:       input,
	}}
	return req
}

type openAIReply struct {
	model        string
	input, read  int
	write, total int
	output       int
	items        string
}

func cachedReply(read, write int) openAIReply {
	return openAIReply{model: openAIModel, input: 2000, read: read, write: write, output: 100, total: 2100, items: textItem}
}

func (r openAIReply) json() string {
	return fmt.Sprintf(`{"id":"r1","object":"response","model":%q,"status":"completed",`+
		`"usage":{"input_tokens":%d,"input_tokens_details":{"cached_tokens":%d,"cache_write_tokens":%d},`+
		`"output_tokens":%d,"output_tokens_details":{"reasoning_tokens":0},"total_tokens":%d},"output":[%s]}`,
		r.model, r.input, r.read, r.write, r.output, r.total, r.items)
}

// openAIServer is a local Responses API. It gives its replies in order and
// answers 429 once they run out.
type openAIServer struct {
	url      string
	mu       sync.Mutex
	replies  []openAIReply
	requests int
}

func newOpenAIServer(t *testing.T, replies ...openAIReply) *openAIServer {
	t.Helper()
	server := &openAIServer{replies: replies}
	srv := httptest.NewServer(server)
	t.Cleanup(srv.Close)
	server.url = srv.URL
	return server
}

func (s *openAIServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests++
	var body struct{ Stream bool }
	_ = json.NewDecoder(r.Body).Decode(&body)
	if len(s.replies) == 0 {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"error":{"message":"slow down","type":"rate_limit_error","code":"rate_limit_exceeded"}}`)
		return
	}
	reply := s.replies[0]
	s.replies = s.replies[1:]
	if !body.Stream {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, reply.json())
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	_, _ = fmt.Fprintf(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"sequence_number\":1,\"response\":%s}\n\n", reply.json())
}

func (s *openAIServer) client(t *testing.T) model.Client {
	t.Helper()
	sdk := openaisdk.NewClient(openaioption.WithAPIKey("k"), openaioption.WithBaseURL(s.url), openaioption.WithMaxRetries(0))
	client, err := openai.New(openai.Options{Client: &sdk.Responses, DefaultModel: openAIModel})
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func TestOpenAICallsSendCacheWritesApartAndLeaveCacheReadsInInput(t *testing.T) {
	cases := []struct {
		name        string
		read, write int
		want        sentUsage
	}{
		{"written to cache", 0, 1500, sentUsage{Input: 500, Output: 100, Total: 2100, Write: 1500}},
		{"read from cache", 1500, 0, sentUsage{Input: 2000, Output: 100, Total: 2100, Read: 1500}},
		{"read and written", 600, 900, sentUsage{Input: 1100, Output: 100, Total: 2100, Read: 600, Write: 900}},
		{"no cache", 0, 0, sentUsage{Input: 2000, Output: 100, Total: 2100}},
	}
	for _, tc := range cases {
		for callName, call := range allCalls {
			for _, provider := range []string{"", "openai", "OpenAI", "azure-openai"} {
				t.Run(fmt.Sprintf("%s/%s/provider=%s", tc.name, callName, provider), func(t *testing.T) {
					api := newMeteringAPI(t)
					client := newOpenAIServer(t, cachedReply(tc.read, tc.write)).client(t)
					if err := api.planCall(provider, client, call, textRequest()); err != nil {
						t.Fatal(err)
					}
					sent := api.onlyPayload(t)
					if got := usageOf(sent); got != tc.want {
						t.Errorf("sent %+v, want %+v", got, tc.want)
					}
					if sent.Model != openAIModel || sent.StopReason != StopReasonEnd {
						t.Errorf("sent model %q and stop reason %q", sent.Model, sent.StopReason)
					}
				})
			}
		}
	}
}

func TestOpenAIZeroTotalKeepsInputAsTheWholePrompt(t *testing.T) {
	reply := cachedReply(600, 900)
	reply.total = 0
	for callName, call := range allCalls {
		t.Run(callName, func(t *testing.T) {
			api := newMeteringAPI(t)
			if err := api.planCall("", newOpenAIServer(t, reply).client(t), call, textRequest()); err != nil {
				t.Fatal(err)
			}
			want := sentUsage{Input: 1100, Output: 100, Total: 2100, Read: 600, Write: 900}
			if got := usageOf(api.onlyPayload(t)); got != want {
				t.Errorf("sent %+v, want %+v", got, want)
			}
		})
	}
}

func TestReturnedModelNameDecidesWhetherACallIsOpenAI(t *testing.T) {
	reply := cachedReply(0, 900)
	reply.model = "mistral-large"
	for callName, call := range allCalls {
		t.Run(callName, func(t *testing.T) {
			api := newMeteringAPI(t)
			if err := api.planCall("", newOpenAIServer(t, reply).client(t), call, textRequest()); err != nil {
				t.Fatal(err)
			}
			want := sentUsage{Input: 2000, Output: 100, Total: 2100, Write: 900}
			if got := usageOf(api.onlyPayload(t)); got != want {
				t.Errorf("sent %+v, want %+v", got, want)
			}
		})
	}
}

func TestToolSearchRoundsSendOnePayloadWithSummedCounts(t *testing.T) {
	first, second := cachedReply(0, 1500), cachedReply(1500, 0)
	first.items = searchItem
	otherModel := second
	otherModel.model = "gpt-6.1-sol-mini"
	want := sentUsage{Input: 2500, Output: 200, Total: 4200, Read: 1500, Write: 1500}
	cases := []struct {
		name      string
		second    openAIReply
		wantModel string
	}{
		{"one model", second, openAIModel},
		{"two models leave the registered id as the name", otherModel, registeredID},
	}
	for _, tc := range cases {
		for callName, call := range allCalls {
			t.Run(tc.name+"/"+callName, func(t *testing.T) {
				api := newMeteringAPI(t)
				client := newOpenAIServer(t, first, tc.second).client(t)
				if err := api.planCall("", client, call, toolRequest(t, true)); err != nil {
					t.Fatal(err)
				}
				sent := api.onlyPayload(t)
				if got := usageOf(sent); got != want {
					t.Errorf("sent %+v, want %+v", got, want)
				}
				if sent.Model != tc.wantModel {
					t.Errorf("sent model %q, want %q", sent.Model, tc.wantModel)
				}
			})
		}
	}
}

func TestMeteredTokens(t *testing.T) {
	cached := model.TokenUsage{InputTokens: 2000, OutputTokens: 100, TotalTokens: 2100, CacheWriteTokens: 1500}
	asOpenAI := tokenCounts{input: 500, total: 2100}
	asReceived := tokenCounts{input: 2000, total: 2100}
	cases := []struct {
		name, provider, model string
		usage                 model.TokenUsage
		want                  tokenCounts
	}{
		{"cache reads reported outside input", "openai", openAIModel,
			model.TokenUsage{InputTokens: 500, OutputTokens: 100, TotalTokens: 2100, CacheReadTokens: 1500}, tokenCounts{2000, 2100}},
		{"cache writes reported outside input", "openai", openAIModel,
			model.TokenUsage{InputTokens: 500, OutputTokens: 100, TotalTokens: 2100, CacheWriteTokens: 1500}, asOpenAI},
		{"grok total holds tokens missing from output", "OpenAI", "grok-4",
			model.TokenUsage{InputTokens: 2000, OutputTokens: 100, TotalTokens: 2400, CacheReadTokens: 1500}, asReceived},
		{"more written than the prompt holds", "openai", openAIModel,
			model.TokenUsage{InputTokens: 2000, OutputTokens: 100, TotalTokens: 2100, CacheWriteTokens: 2500}, tokenCounts{0, 2100}},
		{"another vendor", "unknown", "mistral-large",
			model.TokenUsage{InputTokens: 2000, OutputTokens: 100, TotalTokens: 2100, CacheWriteTokens: 900}, asReceived},
		{"registered id is the word openai", "unknown", "openai", cached, asOpenAI},
		{"vendor prefix", "unknown", "openai/gpt-6.1-sol", cached, asOpenAI},
		{"fine tuned", "unknown", "ft:gpt-6.1-sol:acme", cached, asOpenAI},
		{"reasoning model", "unknown", "o4-mini", cached, asOpenAI},
		{"upper case name", "unknown", "GPT-6.1-Sol", cached, asOpenAI},
		{"upper case provider", "Azure-OpenAI", "my-deployment", cached, asOpenAI},
		{"name that only starts with openai", "unknown", "openai-compatible", cached, asReceived},
		{"openai model on bedrock", "Bedrock", "openai.gpt-oss-120b", cached, asReceived},
		{"openai model on bedrock, provider unset", "unknown", "openai.gpt-oss-120b", cached, asReceived},
		{"bedrock comes before openai", "bedrock-openai", openAIModel, cached, asReceived},
		{"claude under an openai provider", "OpenAI", "Claude-Sonnet-4-5", cached, asReceived},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := meteredTokens(tc.provider, tc.model, tc.usage); got != tc.want {
				t.Errorf("got %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestMapStopReason(t *testing.T) {
	for reason, want := range map[string]string{
		"stop":              StopReasonEnd,
		"tool_calls":        StopReasonEnd,
		"content_filter":    StopReasonEnd,
		"length":            StopReasonTokenLimit,
		"max_tokens":        StopReasonTokenLimit,
		"max_output_tokens": StopReasonTokenLimit,
		"incomplete":        StopReasonTokenLimit,
		"cancelled":         StopReasonCancelled,
	} {
		if got := MapStopReason(reason); got != want {
			t.Errorf("MapStopReason(%q) = %q, want %q", reason, got, want)
		}
	}
}

func claudeUsage(output int) string {
	return fmt.Sprintf(`{"input_tokens":500,"output_tokens":%d,"cache_read_input_tokens":600,"cache_creation_input_tokens":900}`, output)
}

type sseWriter struct{ w http.ResponseWriter }

func (s sseWriter) send(name, data string) {
	_, _ = fmt.Fprintf(s.w, "event: %s\ndata: %s\n\n", name, data)
	s.w.(http.Flusher).Flush()
}

func (s sseWriter) messageStart() {
	s.send("message_start", `{"type":"message_start","message":{"id":"m","type":"message","role":"assistant","model":"`+claudeModel+`","content":[],"usage":`+claudeUsage(1)+`}}`)
}

func (s sseWriter) messageEnd(stopReason string) {
	s.send("content_block_stop", `{"type":"content_block_stop","index":0}`)
	s.send("message_delta", `{"type":"message_delta","delta":{"stop_reason":"`+stopReason+`"},"usage":`+claudeUsage(100)+`}`)
	s.send("message_stop", `{"type":"message_stop"}`)
}

func serveClaudeText(w http.ResponseWriter, r *http.Request) {
	var body struct{ Stream bool }
	_ = json.NewDecoder(r.Body).Decode(&body)
	if !body.Stream {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"m","type":"message","role":"assistant","model":"`+claudeModel+`","stop_reason":"end_turn","content":[{"type":"text","text":"Hello"}],"usage":`+claudeUsage(100)+`}`)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	events := sseWriter{w}
	events.messageStart()
	events.send("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`)
	events.send("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Hello"}}`)
	events.messageEnd("end_turn")
}

func serveClaudeStreamWithToolNotOffered(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/event-stream")
	events := sseWriter{w}
	events.messageStart()
	events.send("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"call-1","name":"not_offered","input":{}}}`)
	events.messageEnd("tool_use")
}

func serveClaudeStreamThatHangs(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/event-stream")
	sseWriter{w}.messageStart()
	<-r.Context().Done()
}

func claudeClient(t *testing.T, serve http.HandlerFunc) model.Client {
	t.Helper()
	srv := httptest.NewServer(serve)
	t.Cleanup(srv.Close)
	sdk := anthropicsdk.NewClient(anthropicoption.WithAPIKey("k"), anthropicoption.WithBaseURL(srv.URL), anthropicoption.WithMaxRetries(0))
	client, err := anthropic.New(&sdk.Messages, anthropic.Options{DefaultModel: claudeModel, MaxTokens: 1000})
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func TestClaudeCallsKeepProviderCounts(t *testing.T) {
	want := sentUsage{Input: 500, Output: 100, Total: 600, Read: 600, Write: 900}
	for _, provider := range []string{"Anthropic", "", "OpenAI"} {
		for callName, call := range allCalls {
			t.Run(fmt.Sprintf("provider=%s/%s", provider, callName), func(t *testing.T) {
				api := newMeteringAPI(t)
				if err := api.planCall(provider, claudeClient(t, serveClaudeText), call, textRequest()); err != nil {
					t.Fatal(err)
				}
				sent := api.onlyPayload(t)
				if got := usageOf(sent); got != want {
					t.Errorf("sent %+v, want %+v", got, want)
				}
				if sent.Model != claudeModel {
					t.Errorf("sent model %q, want %q", sent.Model, claudeModel)
				}
			})
		}
	}
}

func TestBedrockCallsKeepProviderCounts(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"output":{"message":{"role":"assistant","content":[{"text":"Hello"}]}},"stopReason":"end_turn","metrics":{"latencyMs":1},`+
			`"usage":{"inputTokens":500,"outputTokens":100,"totalTokens":2100,"cacheReadInputTokens":600,"cacheWriteInputTokens":900}}`)
	}))
	defer srv.Close()
	sdk := bedrockruntime.New(bedrockruntime.Options{
		Region: "us-east-1", BaseEndpoint: aws.String(srv.URL),
		Credentials: credentials.NewStaticCredentialsProvider("a", "b", ""),
	})
	client, err := bedrock.New(sdk, bedrock.Options{Runtime: sdk, DefaultModel: "us.amazon.nova-pro-v1:0", MaxTokens: 1000})
	if err != nil {
		t.Fatal(err)
	}
	want := sentUsage{Input: 500, Output: 100, Total: 600, Read: 600, Write: 900}
	for callName, call := range completeCalls {
		t.Run(callName, func(t *testing.T) {
			api := newMeteringAPI(t)
			if err := api.planCall("Bedrock", client, call, textRequest()); err != nil {
				t.Fatal(err)
			}
			if got := usageOf(api.onlyPayload(t)); got != want {
				t.Errorf("sent %+v, want %+v", got, want)
			}
		})
	}
}

func TestRejectedOpenAIReplyIsRecordedOnceAsAnError(t *testing.T) {
	reply := cachedReply(0, 1500)
	reply.items = brokenToolItem
	want := sentUsage{Input: 500, Output: 100, Total: 2100, Write: 1500}
	for callName, call := range allCalls {
		t.Run(callName, func(t *testing.T) {
			api := newMeteringAPI(t)
			err := api.planCall("", newOpenAIServer(t, reply).client(t), call, toolRequest(t, false))
			if !model.IsStreamValidationError(err) {
				t.Errorf("planner got error %v, want goa-ai's output rejection", err)
			}
			sent := api.onlyPayload(t)
			if got := usageOf(sent); got != want {
				t.Errorf("sent %+v, want %+v", got, want)
			}
			if sent.StopReason != StopReasonError {
				t.Errorf("sent stop reason %q, want %q", sent.StopReason, StopReasonError)
			}
		})
	}
}

// Claude reports counts at the start of a stream and again with the rejection,
// so adding them up or sending twice would show here.
func TestRejectedClaudeStreamIsRecordedOnceAsAnError(t *testing.T) {
	want := sentUsage{Input: 500, Output: 100, Total: 600, Read: 600, Write: 900}
	receiveAgainAndCloseTwice := func(ctx context.Context, agent planner.PlannerContext, req *model.Request) error {
		client, _ := agent.ModelClient(registeredID)
		req.Stream = true
		stream, err := client.Stream(ctx, req)
		if err != nil {
			return err
		}
		for err == nil {
			_, err = stream.Recv()
		}
		_, _ = stream.Recv()
		_ = stream.Close()
		_ = stream.Close()
		return err
	}
	calls := map[string]clientCall{
		"ModelClient, received again and closed twice": receiveAgainAndCloseTwice,
		"PlannerModelClient":                           plannerClientStream,
	}
	for callName, call := range calls {
		t.Run(callName, func(t *testing.T) {
			api := newMeteringAPI(t)
			err := api.planCall("Anthropic", claudeClient(t, serveClaudeStreamWithToolNotOffered), call, toolRequest(t, false))
			if _, rejected := model.UnadvertisedToolName(err); !rejected {
				t.Errorf("planner got error %v, want the tool name rejection", err)
			}
			sent := api.onlyPayload(t)
			if got := usageOf(sent); got != want {
				t.Errorf("sent %+v, want %+v", got, want)
			}
			if sent.StopReason != StopReasonError {
				t.Errorf("sent stop reason %q, want %q", sent.StopReason, StopReasonError)
			}
		})
	}
}

func TestSearchCallRefusedBeforeAnyReplySendsNothing(t *testing.T) {
	for callName, call := range allCalls {
		t.Run(callName, func(t *testing.T) {
			api := newMeteringAPI(t)
			err := api.planCall("", newOpenAIServer(t).client(t), call, toolRequest(t, true))
			if !errors.Is(err, model.ErrRateLimited) {
				t.Errorf("planner got error %v, want a rate limit", err)
			}
			if model.UsageFromError(err) == nil {
				t.Error("goa-ai attached no counts, so this case no longer covers counts that are all zero")
			}
			api.wantNoPayload(t)
		})
	}
}

func TestRejectedCallAndItsRetryHaveDifferentTransactionIDs(t *testing.T) {
	rejected := cachedReply(0, 1500)
	rejected.items = brokenToolItem
	for callName, call := range allCalls {
		t.Run(callName, func(t *testing.T) {
			api := newMeteringAPI(t)
			client := newOpenAIServer(t, rejected, cachedReply(1500, 0)).client(t)
			err := api.plan(context.Background(), "", client, func(ctx context.Context, agent planner.PlannerContext) error {
				if err := call(ctx, agent, toolRequest(t, false)); err == nil {
					t.Error("the first call was not rejected")
				}
				return call(ctx, agent, toolRequest(t, false))
			})
			if err != nil {
				t.Fatal(err)
			}
			sent := api.sent()
			if len(sent) != 2 {
				t.Fatalf("payloads sent = %d, want 2", len(sent))
			}
			if sent[0].TransactionID == "" || sent[1].TransactionID == "" || sent[0].TransactionID == sent[1].TransactionID {
				t.Errorf("transaction ids %q and %q, want two different ones", sent[0].TransactionID, sent[1].TransactionID)
			}
			if sent[0].TraceID == "" || sent[0].TraceID != sent[1].TraceID {
				t.Errorf("trace ids %q and %q, want one shared id", sent[0].TraceID, sent[1].TraceID)
			}
		})
	}
}

// cancelAfterUsage cancels the call as soon as the provider reports counts.
type cancelAfterUsage struct {
	model.Provider
	cancel context.CancelFunc
}

type cancelAfterUsageStream struct {
	model.Streamer
	cancel context.CancelFunc
}

func (p cancelAfterUsage) Stream(ctx context.Context, req *model.Request) (model.Streamer, error) {
	stream, err := p.Provider.Stream(ctx, req)
	return cancelAfterUsageStream{stream, p.cancel}, err
}

func (s cancelAfterUsageStream) Recv() (model.Chunk, error) {
	chunk, err := s.Streamer.Recv()
	if _, ok := chunk.(model.UsageChunk); ok {
		s.cancel()
	}
	return chunk, err
}

func TestCancelledClaudeStreamIsRecordedOnlyThroughModelClient(t *testing.T) {
	cancelled := func(t *testing.T, call clientCall) *meteringAPI {
		t.Helper()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		client, err := model.WrapClient(claudeClient(t, serveClaudeStreamThatHangs), func(raw model.Provider) model.Provider {
			return cancelAfterUsage{raw, cancel}
		})
		if err != nil {
			t.Fatal(err)
		}
		api := newMeteringAPI(t)
		err = api.plan(ctx, "Anthropic", client, func(ctx context.Context, agent planner.PlannerContext) error {
			return call(ctx, agent, textRequest())
		})
		if !errors.Is(err, context.Canceled) {
			t.Errorf("planner got error %v, want a cancellation", err)
		}
		return api
	}
	t.Run("ModelClient", func(t *testing.T) {
		want := sentUsage{Input: 500, Output: 1, Total: 501, Read: 600, Write: 900}
		if got := usageOf(cancelled(t, modelClientStream).onlyPayload(t)); got != want {
			t.Errorf("sent %+v, want %+v", got, want)
		}
	})
	t.Run("PlannerModelClient", func(t *testing.T) {
		cancelled(t, plannerClientStream).wantNoPayload(t)
	})
}

// stubProvider returns fixed results for the cases no real adapter produces.
type stubProvider struct {
	response  *model.Response
	stream    model.Streamer
	streamErr error
}

func (p stubProvider) Complete(context.Context, *model.Request) (*model.Response, error) {
	return p.response, nil
}

func (p stubProvider) Stream(context.Context, *model.Request) (model.Streamer, error) {
	return p.stream, p.streamErr
}

type stubStream struct {
	chunks   []model.Chunk
	response *model.Response
	closes   int
}

func (s *stubStream) Recv() (model.Chunk, error) {
	if len(s.chunks) == 0 {
		return nil, io.EOF
	}
	chunk := s.chunks[0]
	s.chunks = s.chunks[1:]
	return chunk, nil
}

func (s *stubStream) Response() *model.Response { return s.response }

func (s *stubStream) Close() error {
	s.closes++
	return nil
}

func stubClient(t *testing.T, provider model.Provider) model.Client {
	t.Helper()
	client, err := model.NewClient(provider)
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func TestReplyRefusedOnlyByTheOuterCheck(t *testing.T) {
	refused := func() stubProvider {
		usage := model.TokenUsage{Model: claudeModel, InputTokens: 500, OutputTokens: 100, TotalTokens: 600}
		message := model.Message{
			Role:  model.ConversationRoleAssistant,
			Parts: []model.Part{model.ToolUsePart{ID: "call-1", Name: "not.offered", Input: rawjson.Message(`{}`)}},
		}
		response := &model.Response{Content: []model.Message{message}, Usage: usage, StopReason: "tool_use"}
		return stubProvider{response: response, stream: &stubStream{
			chunks:   []model.Chunk{model.UsageChunk{Usage: usage}, model.StopChunk{Reason: "tool_use"}},
			response: response,
		}}
	}
	want := map[string]string{
		"ModelClient complete":        StopReasonEnd,
		"ModelClient stream":          StopReasonEnd,
		"PlannerModelClient complete": StopReasonError,
		"PlannerModelClient stream":   StopReasonError,
	}
	for callName, call := range allCalls {
		t.Run(callName, func(t *testing.T) {
			api := newMeteringAPI(t)
			if err := api.planCall("Anthropic", stubClient(t, refused()), call, textRequest()); err == nil {
				t.Error("planner got no error, want goa-ai's rejection")
			}
			sent := api.onlyPayload(t)
			if got, wantUsage := usageOf(sent), (sentUsage{Input: 500, Output: 100, Total: 600}); got != wantUsage {
				t.Errorf("sent %+v, want %+v", got, wantUsage)
			}
			if sent.StopReason != want[callName] {
				t.Errorf("sent stop reason %q, want %q", sent.StopReason, want[callName])
			}
		})
	}
}

func TestStreamerClosedTwiceSendsOnePayload(t *testing.T) {
	api := newMeteringAPI(t)
	provider := &meteringProvider{
		inner: stubProvider{stream: &stubStream{chunks: []model.Chunk{
			model.UsageChunk{Usage: model.TokenUsage{InputTokens: 500, OutputTokens: 100}},
		}}},
		recorder: &callRecorder{meter: api.meter, provider: "Anthropic"},
	}
	stream, err := provider.Stream(context.Background(), textRequest())
	if err != nil {
		t.Fatal(err)
	}
	for err == nil {
		_, err = stream.Recv()
	}
	for range 2 {
		if err := stream.Close(); err != nil {
			t.Fatal(err)
		}
	}
	api.onlyPayload(t)
}

func TestNilStreamGivesThePlannerAnError(t *testing.T) {
	for callName, call := range streamCalls {
		t.Run(callName, func(t *testing.T) {
			api := newMeteringAPI(t)
			if err := api.planCall("", stubClient(t, stubProvider{}), call, textRequest()); err == nil {
				t.Error("planner got no error for a nil stream")
			}
			api.wantNoPayload(t)
		})
	}
}

func TestStreamReturnedWithAnErrorIsClosed(t *testing.T) {
	broken := errors.New("connection refused")
	for callName, call := range streamCalls {
		t.Run(callName, func(t *testing.T) {
			api := newMeteringAPI(t)
			stream := &stubStream{}
			err := api.planCall("", stubClient(t, stubProvider{stream: stream, streamErr: broken}), call, textRequest())
			if !errors.Is(err, broken) {
				t.Errorf("planner got error %v, want %v", err, broken)
			}
			if stream.closes != 1 {
				t.Errorf("stream closed %d times, want 1", stream.closes)
			}
			api.wantNoPayload(t)
		})
	}
}

type countingProvider struct{ stubProvider }

func (countingProvider) CountTokens(context.Context, *model.Request) (model.TokenCount, error) {
	return model.TokenCount{InputTokens: 42, Model: claudeModel, ModelClass: model.ModelClassDefault, Exact: true}, nil
}

func TestTokenCountingStaysAvailable(t *testing.T) {
	count := func(client model.Client) (model.TokenCount, error) {
		agent := &meteringPlannerContext{PlannerContext: fakePlannerContext{client: client}, meter: newMeteringAPI(t).meter}
		metered, _ := agent.ModelClient(registeredID)
		return metered.CountTokens(context.Background(), textRequest())
	}
	got, err := count(stubClient(t, countingProvider{}))
	if err != nil || got.InputTokens != 42 {
		t.Errorf("CountTokens = %+v, %v, want the provider's 42", got, err)
	}
	if _, err := count(stubClient(t, stubProvider{})); !errors.Is(err, model.ErrTokenCountingUnsupported) {
		t.Errorf("CountTokens error = %v, want %v", err, model.ErrTokenCountingUnsupported)
	}
}

func TestClientThatCannotBeWrappedIsReturnedUnmetered(t *testing.T) {
	type foreignClient struct{ model.Client }
	foreign := &foreignClient{newOpenAIServer(t).client(t)}
	agent := &meteringPlannerContext{PlannerContext: fakePlannerContext{client: foreign}, meter: newMeteringAPI(t).meter}
	if got, ok := agent.ModelClient(registeredID); !ok || got != model.Client(foreign) {
		t.Errorf("ModelClient = %v, %v, want the original client", got, ok)
	}
}

func TestBothClientsCapturePromptsOnlyWhenAsked(t *testing.T) {
	for callName, call := range allCalls {
		for _, capture := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/capture=%t", callName, capture), func(t *testing.T) {
				api := newMeteringAPI(t)
				metered := &MeteringPlanner{
					Inner: planFunc(func(ctx context.Context, agent planner.PlannerContext) (*planner.PlanResult, error) {
						return nil, call(ctx, agent, textRequest())
					}),
					Meter: api.meter, AgentID: "demo.assistant", CapturePrompts: capture,
				}
				if _, err := metered.PlanResume(context.Background(), &planner.PlanResumeInput{
					Agent: fakePlannerContext{client: claudeClient(t, serveClaudeText)},
				}); err != nil {
					t.Fatal(err)
				}
				wantInput, wantOutput := "", ""
				if capture {
					wantInput, wantOutput = `[{"role":"user","content":"Forecast for Paris"}]`, "Hello"
				}
				sent := api.onlyPayload(t)
				if sent.InputMessages != wantInput || sent.OutputResponse != wantOutput {
					t.Errorf("sent input %q and output %q, want %q and %q", sent.InputMessages, sent.OutputResponse, wantInput, wantOutput)
				}
			})
		}
	}
}

// goa-ai's own planner context shows a call that both wrappers would record,
// which a fake context cannot.
func TestEachProviderRequestIsRecordedOnceInARealRun(t *testing.T) {
	provider := newOpenAIServer(t, cachedReply(0, 1500), cachedReply(1500, 0))
	received := newMeteringAPI(t)
	rt := runtime.New(storageinmem.New())
	if err := rt.RegisterModel(registeredID, provider.client(t)); err != nil {
		t.Fatal(err)
	}
	definition := runtime.NewAgentDefinition(
		runtime.AgentRoute{ID: "demo.assistant", WorkflowName: "demo.workflow", DefaultTaskQueue: "demo"},
		nil, nil, nil, nil, nil, nil)
	err := rt.RegisterAgent(context.Background(), runtime.AgentRegistration{
		Definition: definition,
		Planner: &MeteringPlanner{
			Inner: planFunc(func(ctx context.Context, agent planner.PlannerContext) (*planner.PlanResult, error) {
				if err := modelClientComplete(ctx, agent, textRequest()); err != nil {
					return nil, err
				}
				client, _ := agent.PlannerModelClient(registeredID)
				req := textRequest()
				req.Stream = true
				summary, err := client.Stream(ctx, req)
				if err != nil {
					return nil, err
				}
				return &planner.PlanResult{FinalResponse: summary.FinalResponse()}, nil
			}),
			Meter: received.meter, AgentID: "demo.assistant",
		},
		WorkflowHandler: func(wfCtx engine.WorkflowContext, input *api.RunInput) (*api.RunOutput, error) {
			return rt.ExecuteWorkflow(wfCtx, input)
		},
		PlanActivityName: "demo.plan", ResumeActivityName: "demo.resume", ExecuteToolActivity: "demo.execute",
	})
	if err != nil {
		t.Fatal(err)
	}
	client, err := rt.ClientFor(definition)
	if err != nil {
		t.Fatal(err)
	}
	output, err := client.OneShotRun(context.Background(), textRequest().Messages)
	if err != nil {
		t.Fatal(err)
	}

	sent := received.sent()
	if len(sent) != provider.requests || len(sent) != 2 {
		t.Fatalf("payloads sent = %d for %d provider requests, want 2 for 2", len(sent), provider.requests)
	}
	want := map[bool]sentUsage{
		false: {Input: 500, Output: 100, Total: 2100, Write: 1500},
		true:  {Input: 2000, Output: 100, Total: 2100, Read: 1500},
	}
	for _, payload := range sent {
		if got := usageOf(payload); got != want[payload.IsStreamed] {
			t.Errorf("streamed %t: sent %+v, want %+v", payload.IsStreamed, got, want[payload.IsStreamed])
		}
		if output.RunID == "" || payload.TraceID != output.RunID {
			t.Errorf("trace id = %q, want the run's id %q", payload.TraceID, output.RunID)
		}
	}
	if sent[0].TransactionID == "" || sent[0].TransactionID == sent[1].TransactionID {
		t.Errorf("transaction ids %q and %q, want two different ones", sent[0].TransactionID, sent[1].TransactionID)
	}
}
