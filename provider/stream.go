package provider

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

type streamDelta struct {
	Choices []struct {
		Delta struct {
			Content          string                `json:"content"`
			ReasoningContent string                `json:"reasoning_content"`
			Reasoning        string                `json:"reasoning"`
			ToolCalls        []streamDeltaToolCall `json:"tool_calls"`
		} `json:"delta"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage *Usage `json:"usage,omitempty"`
}

type streamDeltaToolCall struct {
	Index    int    `json:"index"`
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type streamAccumulator struct {
	content      string
	reasoning    string
	toolCalls    []ToolCall
	finishReason string
	usage        *Usage
}

func (a *streamAccumulator) mergeToolCalls(deltas []streamDeltaToolCall) {
	for _, d := range deltas {
		for len(a.toolCalls) <= d.Index {
			a.toolCalls = append(a.toolCalls, ToolCall{})
		}
		tc := &a.toolCalls[d.Index]
		if tc.ID == "" && d.ID != "" {
			tc.ID = d.ID
		}
		if tc.Type == "" && d.Type != "" {
			tc.Type = d.Type
		}
		if tc.Function.Name == "" && d.Function.Name != "" {
			tc.Function.Name = d.Function.Name
		}
		tc.Function.Arguments += d.Function.Arguments
	}
}

func (a *streamAccumulator) progressSnapshot() []StreamToolCallProgress {
	if len(a.toolCalls) == 0 {
		return nil
	}
	out := make([]StreamToolCallProgress, 0, len(a.toolCalls))
	for i, tc := range a.toolCalls {
		out = append(out, StreamToolCallProgress{Index: i, ID: tc.ID, Name: tc.Function.Name, Args: tc.Function.Arguments})
	}
	return out
}

func (mc *ModelClient) ChatStream(ctx context.Context, messages []Message, tools []ToolSchema, onChunk func(StreamChunk), opts ...ChatOption) (*ChatResponse, error) {
	o := chatOptions{
		MaxTokens: 0,
	}
	if p, ok := mc.provider.(*VLLMProvider); ok {
		o.Temperature = p.Temperature
		o.MaxTokens = p.MaxTokens
	}
	if p, ok := mc.provider.(*OllamaProvider); ok {
		o.Temperature = p.Temperature
		o.MaxTokens = p.MaxTokens
	}
	if p, ok := mc.provider.(*SGLangProvider); ok && p.MaxTokens > 0 {
		o.MaxTokens = p.MaxTokens
	}
	if p, ok := mc.provider.(*DeepSeekProvider); ok && p.MaxTokens > 0 {
		o.MaxTokens = p.MaxTokens
	}
	for _, opt := range opts {
		opt(&o)
	}

	req := chatRequest{
		Model:               mc.modelName(),
		Messages:            messages,
		Temperature:         temperaturePtr(o.Temperature),
		MaxTokens:           maxTokensPtr(o.MaxTokens),
		Stream:              true,
		temperatureExplicit: o.TemperatureExplicit,
	}
	if len(tools) > 0 {
		req.Tools = tools
		req.ToolChoice = "auto"
	}
	mc.provider.ConfigureRequest(&req)
	mc.applySampling(&req)
	dropStreamOnlyFields(&req)

	body, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("marshal request: %w", err)
	}

	policy := defaultRetryPolicy()
	var resp *http.Response
	for attempt := 0; ; attempt++ {
		var reqErr error
		resp, reqErr = mc.doRequest(ctx, body)
		if reqErr != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if mc.isTokenError(reqErr.Error()) || IsRequestBodyLimitError(reqErr.Error()) {
				return nil, reqErr
			}
			if attempt >= policy.MaxRetries {
				return nil, exhausted(reqErr)
			}
			if werr := sleepWithContext(ctx, retryDelay(attempt, nil, policy, time.Now())); werr != nil {
				return nil, werr
			}
			continue
		}
		if resp.StatusCode != 200 {
			respBody, _ := io.ReadAll(resp.Body)
			retryHeader := resp.Header
			resp.Body.Close()
			errText := string(respBody)
			if mc.isTokenError(errText) || IsRequestBodyLimitError(errText) {
				return &ChatResponse{Error: fmt.Sprintf("API error: %d - %s", resp.StatusCode, errText)}, nil
			}
			if isNonRetryableStatus(resp.StatusCode) {
				return &ChatResponse{Error: fmt.Sprintf("API error: %d - %s", resp.StatusCode, errText)}, nil
			}
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if attempt < policy.MaxRetries {
				if werr := sleepWithContext(ctx, retryDelay(attempt, retryHeader, policy, time.Now())); werr != nil {
					return nil, werr
				}
				continue
			}
			return &ChatResponse{Error: fmt.Sprintf("API error: %d - %s", resp.StatusCode, errText)}, nil
		}
		break
	}
	if resp == nil {
		return &ChatResponse{Error: "max retries exceeded"}, nil
	}
	defer resp.Body.Close()

	return mc.readStream(ctx, resp.Body, onChunk)
}

func (mc *ModelClient) readStream(ctx context.Context, body io.Reader, onChunk func(StreamChunk)) (*ChatResponse, error) {
	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 64*1024), 1024*1024)

	var acc streamAccumulator
	finished := false
	for scanner.Scan() {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		line := strings.TrimSpace(scanner.Text())
		if line == "" || !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "[DONE]" {
			finished = true
			break
		}
		var delta streamDelta
		if err := json.Unmarshal([]byte(data), &delta); err != nil {
			return nil, fmt.Errorf("unmarshal stream chunk: %w", err)
		}
		if len(delta.Choices) == 0 {
			if delta.Usage != nil {
				acc.usage = delta.Usage
			}
			continue
		}
		ch := delta.Choices[0]
		acc.content += ch.Delta.Content
		reason := ch.Delta.ReasoningContent
		if reason == "" {
			reason = ch.Delta.Reasoning
		}
		acc.reasoning += reason
		acc.mergeToolCalls(ch.Delta.ToolCalls)
		if ch.FinishReason != "" {
			acc.finishReason = ch.FinishReason
			finished = true
		}
		if delta.Usage != nil {
			acc.usage = delta.Usage
		}
		if onChunk != nil && (ch.Delta.Content != "" || reason != "" || len(ch.Delta.ToolCalls) > 0) {
			onChunk(StreamChunk{Content: acc.content, ReasoningContent: acc.reasoning, ToolCalls: acc.progressSnapshot()})
		}
	}
	if err := scanner.Err(); err != nil && !finished {
		return nil, fmt.Errorf("read stream: %w", err)
	}
	if !finished {
		if acc.content == "" && acc.reasoning == "" && len(acc.toolCalls) == 0 {
			return nil, fmt.Errorf("stream ended unexpectedly")
		}
		return nil, fmt.Errorf("stream ended without finish_reason (connection dropped mid-response); partial result discarded")
	}
	return &ChatResponse{
		Content:          acc.content,
		ReasoningContent: acc.reasoning,
		ToolCalls:        acc.toolCalls,
		FinishReason:     acc.finishReason,
		Usage:            acc.usage,
	}, nil
}
