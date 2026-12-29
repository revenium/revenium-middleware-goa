package revenium

import (
	"regexp"
	"strings"

	"goa.design/goa-ai/runtime/agent/model"
)

var openAIModelName = regexp.MustCompile(`^(openai$|(openai/)?(ft:)?(gpt-|chatgpt-|codex-|o[0-9]))`)

type tokenCounts struct {
	input int
	total int
}

// meteredTokens returns the counts the metering API expects. For OpenAI calls
// the input count includes cache reads and leaves out cache writes.
func meteredTokens(provider, modelName string, usage model.TokenUsage) tokenCounts {
	if !isOpenAICall(provider, modelName) || usage.CacheReadTokens+usage.CacheWriteTokens == 0 {
		return tokenCounts{input: usage.InputTokens, total: usage.InputTokens + usage.OutputTokens}
	}
	prompt := openAIPromptTokens(usage)
	return tokenCounts{
		input: max(0, prompt-usage.CacheWriteTokens),
		total: prompt + usage.OutputTokens,
	}
}

// goa-ai before v0.91.0 leaves cache tokens inside InputTokens and later
// versions take them out. OpenAI's total holds the whole prompt in both.
func openAIPromptTokens(usage model.TokenUsage) int {
	return max(usage.InputTokens, usage.TotalTokens-usage.OutputTokens)
}

func isOpenAICall(provider, modelName string) bool {
	provider, modelName = strings.ToLower(provider), strings.ToLower(modelName)
	switch {
	case strings.Contains(provider, "bedrock"):
		return false
	case strings.Contains(modelName, "claude"), strings.Contains(modelName, "grok"):
		return false
	case strings.Contains(provider, "openai"):
		return true
	default:
		return openAIModelName.MatchString(modelName)
	}
}

// rejectedUsage returns the token counts goa-ai kept for a failed call. An
// error can carry counts that are all zero, which is the same as no counts.
func rejectedUsage(err error) (model.TokenUsage, bool) {
	usage := model.UsageFromError(err)
	if usage == nil {
		return model.TokenUsage{}, false
	}
	hasCounts := usage.InputTokens > 0 || usage.OutputTokens > 0 ||
		usage.CacheReadTokens > 0 || usage.CacheWriteTokens > 0
	return *usage, hasCounts
}
