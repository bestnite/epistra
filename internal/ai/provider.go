package ai

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/url"
	"strings"
	"unicode/utf8"

	"github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"
	"github.com/openai/openai-go/v3"
	openaioption "github.com/openai/openai-go/v3/option"
	"github.com/openai/openai-go/v3/shared"

	"mail/internal/reader"
)

const anthropicSummaryMaxTokens = 8192

// generationPrompt is the protocol-neutral prompt handed to a provider adapter.
type generationPrompt struct {
	System string
	User   string
}

func classifyProviderError(ctx context.Context, err error, resp *http.Response) string {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return "timeout"
	}
	if errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
		return "unavailable"
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return "timeout"
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return "upstream"
	}
	var openaiErr *openai.Error
	if errors.As(err, &openaiErr) {
		return "upstream"
	}
	var anthropicErr *anthropic.Error
	if errors.As(err, &anthropicErr) {
		return "upstream"
	}
	if resp != nil && resp.StatusCode >= 400 {
		return "upstream"
	}
	var syntaxErr *json.SyntaxError
	if errors.As(err, &syntaxErr) {
		return "invalid_response"
	}
	var typeErr *json.UnmarshalTypeError
	if errors.As(err, &typeErr) {
		return "invalid_response"
	}
	return "invalid_response"
}

func cleanGeneratedText(raw string, maxRunes int) (string, bool) {
	text := strings.TrimSpace(raw)
	if strings.HasPrefix(text, "```") {
		if idx := strings.IndexByte(text, '\n'); idx >= 0 {
			text = text[idx+1:]
		}
		text = strings.TrimSpace(text)
		if strings.HasSuffix(text, "```") {
			text = strings.TrimSpace(strings.TrimSuffix(text, "```"))
		}
	}
	runes := []rune(text)
	truncated := false
	if len(runes) > maxRunes {
		text = string(runes[:maxRunes])
		truncated = true
	}
	return strings.TrimSpace(text), truncated
}

// generateSummary calls the configured model provider and returns
// (summary, empty) on success or ("", errorCode) on failure. errorCode is safe
// to expose to the client and never contains the upstream body or credentials.
func (s *Service) generateSummary(ctx context.Context, provider *providerConfig, content *reader.PlainContent) (string, string) {
	prompt := buildSummaryPrompt(provider, content)
	return s.generateText(ctx, provider, prompt, maxSummaryOutputRunes)
}

// generateText calls the configured provider with a protocol-neutral prompt
// and returns cleaned text or a stable client-safe failure code.
func (s *Service) generateText(ctx context.Context, provider *providerConfig, prompt generationPrompt, maxOutputRunes int) (string, string) {
	var raw, code string
	if provider.Provider == ProviderAnthropic {
		raw, code = s.generateAnthropicText(ctx, provider, prompt)
	} else {
		raw, code = s.generateOpenAIText(ctx, provider, prompt)
	}
	if code != "" {
		return "", code
	}
	text, truncated := cleanGeneratedText(raw, maxOutputRunes)
	if truncated {
		return "", "truncated"
	}
	if text == "" || !utf8.ValidString(text) {
		return "", "invalid_response"
	}
	return text, ""
}

func (s *Service) generateOpenAIText(ctx context.Context, provider *providerConfig, prompt generationPrompt) (string, string) {
	var httpResp *http.Response
	client := openai.NewClient(
		openaioption.WithBaseURL(provider.BaseURL),
		openaioption.WithHTTPClient(s.client),
		openaioption.WithMaxRetries(0),
		openaioption.WithAPIKey(provider.APIKey),
		openaioption.WithResponseInto(&httpResp),
	)
	params := openai.ChatCompletionNewParams{
		Model: openai.ChatModel(provider.Model),
		Messages: []openai.ChatCompletionMessageParamUnion{
			openai.SystemMessage(prompt.System),
			openai.UserMessage(prompt.User),
		},
	}
	if provider.Thinking != "default" {
		params.ReasoningEffort = shared.ReasoningEffort(provider.Thinking)
	}
	completion, err := client.Chat.Completions.New(ctx, params)
	if err != nil {
		return "", classifyProviderError(ctx, err, httpResp)
	}
	if completion == nil || len(completion.Choices) == 0 {
		return "", "invalid_response"
	}
	switch completion.Choices[0].FinishReason {
	case "length":
		return "", "truncated"
	case "content_filter":
		return "", "invalid_response"
	}
	return completion.Choices[0].Message.Content, ""
}

func (s *Service) generateAnthropicText(ctx context.Context, provider *providerConfig, prompt generationPrompt) (string, string) {
	var httpResp *http.Response
	client := anthropic.NewClient(
		option.WithoutEnvironmentDefaults(),
		option.WithBaseURL(provider.BaseURL),
		option.WithHTTPClient(s.client),
		option.WithMaxRetries(0),
		option.WithAPIKey(provider.APIKey),
		option.WithResponseInto(&httpResp),
	)
	params := anthropic.MessageNewParams{
		Model:     anthropic.Model(provider.Model),
		MaxTokens: anthropicSummaryMaxTokens,
		System:    []anthropic.TextBlockParam{{Text: prompt.System}},
		Messages: []anthropic.MessageParam{
			anthropic.NewUserMessage(anthropic.NewTextBlock(prompt.User)),
		},
	}
	switch provider.Thinking {
	case "default":
		// Leave the protocol parameter unset so the provider/model default applies.
	case "none":
		disabled := anthropic.NewThinkingConfigDisabledParam()
		params.Thinking = anthropic.ThinkingConfigParamUnion{OfDisabled: &disabled}
	default:
		params.Thinking = anthropic.ThinkingConfigParamUnion{
			OfAdaptive: &anthropic.ThinkingConfigAdaptiveParam{},
		}
		params.OutputConfig = anthropic.OutputConfigParam{
			Effort: anthropic.OutputConfigEffort(provider.Thinking),
		}
	}
	message, err := client.Messages.New(ctx, params)
	if err != nil {
		return "", classifyProviderError(ctx, err, httpResp)
	}
	if message == nil {
		return "", "invalid_response"
	}
	switch message.StopReason {
	case anthropic.StopReasonMaxTokens:
		return "", "truncated"
	case anthropic.StopReasonRefusal:
		return "", "invalid_response"
	}
	var parts []string
	for _, block := range message.Content {
		if block.Type == "text" && block.Text != "" {
			parts = append(parts, block.Text)
		}
	}
	return strings.Join(parts, "\n"), ""
}
