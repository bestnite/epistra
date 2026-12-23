package ai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"unicode/utf8"

	"mail/internal/reader"
)

const maxUpstreamResponseBytes = 1 << 20

type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type chatRequest struct {
	Model       string        `json:"model"`
	Messages    []chatMessage `json:"messages"`
	Temperature float64       `json:"temperature"`
	Stream      bool          `json:"stream"`
}

type chatResponse struct {
	Choices []struct {
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
	} `json:"choices"`
}

func classifyError(ctx context.Context, err error) string {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return "timeout"
	}
	if errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
		return "unavailable"
	}
	var netErr interface{ Timeout() bool }
	if errors.As(err, &netErr) && netErr.Timeout() {
		return "timeout"
	}
	return "upstream"
}

func cleanSummaryText(raw string) string {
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
	if len(runes) > maxSummaryOutputRunes {
		text = string(runes[:maxSummaryOutputRunes])
	}
	return strings.TrimSpace(text)
}

// generateSummary calls the configured OpenAI-compatible chat completions
// endpoint and returns (summary, empty) on success or ("", errorCode) on
// failure. errorCode is safe to expose to the client and never contains the
// upstream response body or credentials.
func (s *Service) generateSummary(ctx context.Context, provider *providerConfig, content *reader.PlainContent) (string, string) {
	messages, err := buildSummaryMessages(provider, content)
	if err != nil {
		return "", "invalid"
	}
	payload, err := json.Marshal(chatRequest{
		Model:       provider.Model,
		Messages:    messages,
		Temperature: 0,
		Stream:      false,
	})
	if err != nil {
		return "", "invalid"
	}
	endpoint := strings.TrimRight(provider.BaseURL, "/") + "/chat/completions"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return "", "upstream"
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if provider.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+provider.APIKey)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return "", classifyError(ctx, err)
	}
	defer resp.Body.Close()
	limited := io.LimitReader(resp.Body, maxUpstreamResponseBytes)
	body, readErr := io.ReadAll(limited)
	if readErr != nil {
		return "", classifyError(ctx, readErr)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", "upstream"
	}
	var parsed chatResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return "", "invalid_response"
	}
	if len(parsed.Choices) == 0 {
		return "", "invalid_response"
	}
	text := cleanSummaryText(parsed.Choices[0].Message.Content)
	if text == "" || !utf8.ValidString(text) {
		return "", "invalid_response"
	}
	return text, ""
}
