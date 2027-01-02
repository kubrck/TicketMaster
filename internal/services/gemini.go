package services

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// geminiClient calls Gemini through its OpenAI-style API.
type geminiClient struct {
	url, key string
}

type aiMessage struct {
	Role       string `json:"role"`
	Content    string `json:"content"`
	ToolCallID string `json:"tool_call_id,omitempty"`
}

type aiToolCall struct {
	ID       string `json:"id"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"` // JSON in a string
	} `json:"function"`
}

type aiAnswer struct {
	raw                 json.RawMessage // goes back as it came: Gemini signs its tool calls and checks them
	text                string
	toolCalls           []aiToolCall
	refused             bool
	tokensIn, tokensOut int
}

// complete asks for the next message. The free tier is sometimes overloaded, so a 5xx gets one more try.
func (c *geminiClient) complete(ctx context.Context, messages []any) (*aiAnswer, error) {
	body, err := json.Marshal(map[string]any{
		"model":            assistantModel,
		"messages":         messages,
		"tools":            json.RawMessage(assistantTools),
		"reasoning_effort": "low",
		"max_tokens":       2000,
	})
	if err != nil {
		return nil, err
	}
	status, data, err := c.post(ctx, body)
	if err == nil && status >= 500 {
		select {
		case <-time.After(500 * time.Millisecond):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		status, data, err = c.post(ctx, body)
	}
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("gemini answered %d: %.300s", status, data)
	}

	var response struct {
		Choices []struct {
			FinishReason string          `json:"finish_reason"`
			Message      json.RawMessage `json:"message"`
		} `json:"choices"`
		Usage struct {
			PromptTokens     int `json:"prompt_tokens"`
			CompletionTokens int `json:"completion_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(data, &response); err != nil {
		return nil, fmt.Errorf("gemini's answer: %w", err)
	}
	if len(response.Choices) == 0 {
		return nil, fmt.Errorf("gemini gave no answer: %.300s", data)
	}
	choice := response.Choices[0]
	answer := &aiAnswer{
		raw:       choice.Message,
		refused:   strings.HasPrefix(choice.FinishReason, "content_filter"),
		tokensIn:  response.Usage.PromptTokens,
		tokensOut: response.Usage.CompletionTokens,
	}
	var message struct {
		Content   string       `json:"content"`
		ToolCalls []aiToolCall `json:"tool_calls"`
	}
	if len(choice.Message) > 0 { // a refusal can come without one
		if err := json.Unmarshal(choice.Message, &message); err != nil {
			return nil, fmt.Errorf("gemini's message: %w", err)
		}
	}
	answer.text, answer.toolCalls = message.Content, message.ToolCalls
	return answer, nil
}

func (c *geminiClient) post(ctx context.Context, body []byte) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.key)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return resp.StatusCode, data, err
}
