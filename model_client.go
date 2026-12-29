package revenium

import (
	"context"
	"encoding/json"
	"strings"

	"goa.design/goa-ai/runtime/agent/model"
)

// meteringProvider is goa-ai provider middleware that captures LLM completion
// metrics. It sits below goa-ai's own output check, so it can still see
// the counts of a reply that check refuses.
type meteringProvider struct {
	inner    model.Provider
	counter  model.TokenCounter
	recorder *callRecorder
}

func (p *meteringProvider) Complete(ctx context.Context, req *model.Request) (*model.Response, error) {
	ctx, call := p.recorder.begin(ctx, modelCall{req: req})
	resp, err := p.inner.Complete(ctx, req)
	if err != nil {
		p.recorder.recordRejected(ctx, call, err)
		return nil, err
	}
	if resp == nil {
		return nil, nil
	}

	call.usage = resp.Usage
	call.stopReason = resp.StopReason
	call.content = resp.Content
	p.recorder.record(ctx, call)
	return resp, nil
}

// CountTokens keeps token counting available: goa-ai drops it from a client
// whose middleware does not provide it.
func (p *meteringProvider) CountTokens(ctx context.Context, req *model.Request) (model.TokenCount, error) {
	return p.counter.CountTokens(ctx, req)
}

func (p *meteringProvider) Stream(ctx context.Context, req *model.Request) (model.Streamer, error) {
	ctx, call := p.recorder.begin(ctx, modelCall{req: req, streamed: true})
	streamer, err := p.inner.Stream(ctx, req)
	if err != nil || streamer == nil {
		return streamer, err
	}
	call.shared.setOpenStream(true)
	return &meteringStreamer{
		inner:    streamer,
		recorder: p.recorder,
		ctx:      ctx,
		call:     call,
	}, nil
}

// meteringStreamer wraps a model.Streamer to capture usage on close.
type meteringStreamer struct {
	inner        model.Streamer
	recorder     *callRecorder
	ctx          context.Context
	call         modelCall
	responseText strings.Builder
	closed       bool
}

func (s *meteringStreamer) Recv() (model.Chunk, error) {
	chunk, err := s.inner.Recv()
	switch c := chunk.(type) {
	case model.UsageChunk:
		s.addUsage(c.Usage)
	case model.StopChunk:
		s.call.stopReason = c.Reason
	case model.TextChunk:
		if s.recorder.capturePrompts {
			s.responseText.WriteString(extractMessageText(&c.Message))
		}
	}
	if usage, ok := rejectedUsage(err); ok {
		s.call.usage = usage
		s.call.refusal = err
		s.call.shared.observe(usage, err)
	}
	return chunk, err
}

func (s *meteringStreamer) addUsage(delta model.TokenUsage) {
	usage := &s.call.usage
	usage.InputTokens += delta.InputTokens
	usage.OutputTokens += delta.OutputTokens
	usage.TotalTokens += delta.TotalTokens
	usage.CacheReadTokens += delta.CacheReadTokens
	usage.CacheWriteTokens += delta.CacheWriteTokens
	usage.Model = delta.Model
	usage.ModelClass = delta.ModelClass
	if s.hasTokens() {
		s.call.shared.observe(*usage, s.call.refusal)
	}
}

func (s *meteringStreamer) hasTokens() bool {
	return s.call.usage.InputTokens > 0 || s.call.usage.OutputTokens > 0
}

func (s *meteringStreamer) Response() *model.Response {
	return s.inner.Response()
}

func (s *meteringStreamer) Close() error {
	err := s.inner.Close()
	if s.closed {
		return err
	}
	s.closed = true
	s.call.shared.setOpenStream(false)
	if s.call.refusal != nil || s.hasTokens() {
		s.call.content = assistantText(s.responseText.String())
		s.recorder.record(s.ctx, s.call)
	}
	return err
}

// assistantText wraps streamed text in the message form of a complete reply.
func assistantText(text string) []model.Message {
	return []model.Message{{
		Role:  model.ConversationRoleAssistant,
		Parts: []model.Part{model.TextPart{Text: text}},
	}}
}

// extractMessageText returns the concatenated text content of a message.
func extractMessageText(msg *model.Message) string {
	var b strings.Builder
	for _, p := range msg.Parts {
		if tp, ok := p.(model.TextPart); ok {
			b.WriteString(tp.Text)
		}
	}
	return b.String()
}

// inputMessage is a simplified representation of a conversation message
// for JSON serialization into the inputMessages payload field.
type inputMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// populatePromptFields extracts prompt data from the model request and response
// and sets the corresponding fields on the metering payload.
func populatePromptFields(payload *MeteringPayload, req *model.Request, responseContent []model.Message) {
	if req == nil {
		return
	}

	var systemParts []string
	var inputMsgs []inputMessage

	for _, msg := range req.Messages {
		text := extractMessageText(msg)
		if text == "" {
			continue
		}
		if msg.Role == model.ConversationRoleSystem {
			systemParts = append(systemParts, text)
		} else {
			inputMsgs = append(inputMsgs, inputMessage{
				Role:    string(msg.Role),
				Content: text,
			})
		}
	}

	if len(systemParts) > 0 {
		payload.SystemPrompt = strings.Join(systemParts, "\n")
	}

	if len(inputMsgs) > 0 {
		if data, err := json.Marshal(inputMsgs); err == nil {
			payload.InputMessages = string(data)
		}
	}

	if len(responseContent) > 0 {
		var parts []string
		for i := range responseContent {
			if t := extractMessageText(&responseContent[i]); t != "" {
				parts = append(parts, t)
			}
		}
		if len(parts) > 0 {
			payload.OutputResponse = strings.Join(parts, "\n")
		}
	}
}
