package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// These are fresh counts of retained messages, not the previous generation's
// KV cache (which also contains discarded reasoning). Each mode can render a
// different chat template. Unknown counts must never disable a mode.
type contextUsage struct {
	Capacity   int  `json:"capacity"`
	Quick      *int `json:"quick,omitempty"`
	Thoughtful *int `json:"thoughtful,omitempty"`
}

func conversationMessages(c *Conversation) []map[string]string {
	messages := []map[string]string{{"role": "system", "content": systemPrompt}}
	for _, m := range c.Messages {
		if m.Role == "user" || (m.Role == "assistant" && m.Status == "complete") {
			messages = append(messages, map[string]string{"role": m.Role, "content": m.Content})
		}
	}
	return messages
}

func (a *App) inferencePayload(c *Conversation, messages []map[string]string, mode string) map[string]any {
	payload := map[string]any{"model": c.Model, "messages": messages, "stream": true, "max_tokens": a.cfg.MaxOutput}
	if a.cfg.Backend != "openai" {
		payload["reasoning_format"] = "deepseek"
		payload["return_progress"] = true
		payload["timings_per_token"] = true
	}
	settings := a.cfg.Quick
	if mode == "thoughtful" {
		settings = a.cfg.Thoughtful
	}
	for k, v := range settings {
		payload[k] = v
	}
	return payload
}

// Keep auxiliary requests on the configured model endpoint, including a reverse
// proxy's base path. Do not assume an arbitrary OpenAI-compatible endpoint also
// exposes llama.cpp metadata.
func (a *App) logInferencePlan(ctx context.Context, payload map[string]any, mode string, messages int) {
	attrs := []slog.Attr{
		slog.String("backend", a.cfg.Backend), slog.String("mode", mode),
		slog.Int("message_count", messages), slog.Int64("generation_timeout_ms", a.cfg.GenerationTimeout.Milliseconds()),
		slog.Int("output_limit_bytes", 1<<20), slog.Int("event_limit_bytes", maxSSEEventBytes),
	}
	for _, key := range []string{"max_tokens", "reasoning_budget_tokens", "temperature", "top_p", "top_k", "min_p", "presence_penalty", "repeat_penalty"} {
		switch v := payload[key].(type) {
		case int:
			attrs = append(attrs, slog.Int(key, v))
		case float64:
			attrs = append(attrs, slog.Float64(key, v))
		}
	}
	if effort, ok := payload["reasoning_effort"].(string); ok {
		attrs = append(attrs, slog.String("reasoning_effort", safeEnum("reasoning_effort", effort)))
	}
	if settings, ok := payload["chat_template_kwargs"].(map[string]any); ok {
		if effort, ok := settings["reasoning_effort"].(string); ok {
			attrs = append(attrs, slog.String("reasoning_effort", safeEnum("reasoning_effort", effort)))
		}
		for _, key := range []string{"enable_thinking", "preserve_thinking"} {
			if value, ok := settings[key].(bool); ok {
				attrs = append(attrs, slog.Bool(key, value))
			}
		}
	}
	requestLogger(ctx).LogAttrs(ctx, slog.LevelDebug, "inference.planned", attrs...)
}

func (a *App) contextURL(resource, model string) (string, error) {
	if a.cfg.Backend == "openai" {
		return "", diagnose("configuration", "metadata_endpoint_unavailable", "metadata", nil)
	}
	u, err := url.Parse(a.cfg.Endpoint)
	if err != nil || u.Host == "" || !strings.HasSuffix(u.Path, "/chat/completions") {
		return "", diagnose("configuration", "metadata_endpoint_unavailable", "metadata", nil)
	}
	if resource == "props" {
		u.Path = strings.TrimSuffix(strings.TrimSuffix(u.Path, "/chat/completions"), "/v1") + "/props"
	} else {
		u.Path += "/input_tokens"
	}
	u.RawPath = ""
	query := u.Query()
	query.Set("model", model)
	u.RawQuery = query.Encode()
	return u.String(), nil
}

func (a *App) contextJSON(ctx context.Context, resource, model string, body any, result any) (outErr error) {
	operation := "count_input"
	if resource == "props" {
		operation = "context_capacity"
	}
	started := time.Now()
	logger := requestLogger(ctx)
	logger.DebugContext(ctx, "dependency.started", "dependency", "inference", "operation", operation)
	defer func() {
		result := "success"
		if outErr != nil {
			result = "failed"
		}
		logger.DebugContext(ctx, "dependency.completed", "dependency", "inference", "operation", operation, "duration_ms", elapsedMS(started), "result", result)
	}()
	endpoint, err := a.contextURL(resource, model)
	if err != nil {
		return err
	}
	method := http.MethodGet
	var data []byte
	if body != nil {
		method = http.MethodPost
		data, err = json.Marshal(body)
		if err != nil {
			return err
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	a.authorizeInference(req)
	response, err := a.client.Do(req)
	if err != nil {
		return diagnose("transport", "transport_error", "metadata", err)
	}
	defer response.Body.Close()
	logger.DebugContext(ctx, "dependency.connected", "dependency", "inference", "operation", operation, "status_code", response.StatusCode, "content_type", diagnosticMediaType(response.Header.Get("Content-Type")), "duration_ms", elapsedMS(started))
	if response.StatusCode != http.StatusOK {
		return &upstreamStatusError{status: response.StatusCode}
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, 2<<20)).Decode(result); err != nil {
		return diagnose("upstream_protocol", "malformed_json", "metadata", err)
	}
	return nil
}

func (a *App) contextCapacity(ctx context.Context, model string) int {
	var props struct {
		Settings struct {
			Capacity int `json:"n_ctx"`
		} `json:"default_generation_settings"`
	}
	if a.cfg.Backend == "openai" {
		return 0
	}
	if err := a.contextJSON(ctx, "props", model, nil, &props); err != nil {
		logFailure(ctx, "context_capacity", err)
		return 0
	}
	if props.Settings.Capacity <= 0 {
		logFailure(ctx, "context_capacity", diagnose("upstream_protocol", "invalid_capacity", "metadata", nil))
		return 0
	}
	requestLogger(ctx).DebugContext(ctx, "context.checked", "operation", "context_capacity", "capacity", props.Settings.Capacity, "capacity_known", true)
	return props.Settings.Capacity
}

func (a *App) countInput(ctx context.Context, c *Conversation, messages []map[string]string, mode string) *int {
	var count struct {
		Tokens *int `json:"input_tokens"`
	}
	if err := a.contextJSON(ctx, "input_tokens", c.Model, a.inferencePayload(c, messages, mode), &count); err != nil {
		logFailure(ctx, "count_input", err)
		return nil
	}
	if count.Tokens == nil || *count.Tokens <= 0 {
		logFailure(ctx, "count_input", diagnose("upstream_protocol", "invalid_token_count", "metadata", nil))
		return nil
	}
	requestLogger(ctx).DebugContext(ctx, "context.checked", "operation", "count_input", "mode", mode, "input_tokens", *count.Tokens, "count_known", true)
	return count.Tokens
}

func (a *App) conversationContext(ctx context.Context, c *Conversation) *contextUsage {
	if c.Model != a.cfg.Model || len(c.Messages) == 0 {
		return nil
	}
	last := c.Messages[len(c.Messages)-1]
	if last.Role != "assistant" || last.Status != "complete" {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	capacity := a.contextCapacity(ctx, c.Model)
	if capacity == 0 {
		return nil
	}
	// Include the next turn's framing, but no draft text. An empty user turn
	// also prevents the template from treating the last answer as a prefill.
	messages := append(conversationMessages(c), map[string]string{"role": "user", "content": ""})
	usage := &contextUsage{Capacity: capacity}
	usage.Quick = a.countInput(ctx, c, messages, "quick")
	usage.Thoughtful = a.countInput(ctx, c, messages, "thoughtful")
	return usage
}

func (a *App) promptFits(ctx context.Context, c *Conversation, question string) bool {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	capacity := a.contextCapacity(ctx, c.Model)
	if capacity == 0 {
		decision := "capacity_unknown"
		if a.cfg.Backend == "openai" {
			decision = "not_supported"
		}
		requestLogger(ctx).DebugContext(ctx, "context.checked", "decision", decision, "accepted", true, "fallback", a.cfg.Backend != "openai")
		return true
	}
	messages := append(conversationMessages(c), map[string]string{"role": "user", "content": question})
	count := a.countInput(ctx, c, messages, c.Thinking)
	// Require space for at least one output token. The configured maximum is
	// an upper bound, not a compulsory reservation for every answer.
	accepted := count == nil || *count < capacity
	attrs := []slog.Attr{slog.Int("capacity", capacity), slog.Bool("accepted", accepted), slog.Bool("count_known", count != nil), slog.Bool("fallback", count == nil)}
	if count != nil {
		attrs = append(attrs, slog.Int("input_tokens", *count))
	}
	requestLogger(ctx).LogAttrs(ctx, slog.LevelDebug, "context.checked", attrs...)
	return accepted
}
