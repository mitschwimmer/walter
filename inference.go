package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"
)

func event(w http.ResponseWriter, name string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return diagnose("downstream", "response_encoding", "prepare", err)
	}
	rc := http.NewResponseController(w)
	_ = rc.SetWriteDeadline(time.Now().Add(15 * time.Second))
	// Bound the write and flush, not the time spent waiting for inference.
	defer rc.SetWriteDeadline(time.Time{})
	if _, err = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", name, b); err != nil {
		return diagnose("downstream", "write_failed", "write", err)
	}
	if err := rc.Flush(); err != nil {
		return diagnose("downstream", "flush_failed", "flush", err)
	}
	return nil
}

// SSE data can span lines and transport chunks. Never equate reads with events.
const maxSSEEventBytes = 1 << 20

func consumeSSE(r io.Reader, consume func(string) error) error {
	scan := bufio.NewScanner(r)
	scan.Buffer(make([]byte, 4096), maxSSEEventBytes+1)
	scan.Split(func(data []byte, atEOF bool) (int, []byte, error) {
		advance, token, err := bufio.ScanLines(data, atEOF)
		if len(token) > maxSSEEventBytes || (advance == 0 && len(data) >= maxSSEEventBytes) {
			return 0, nil, diagnose("local_limit", "sse_event_too_large", "consume_stream", nil)
		}
		return advance, token, err
	})
	var lines []string
	size := 0
	for scan.Scan() {
		line := strings.TrimSuffix(scan.Text(), "\r")
		if line == "" {
			if len(lines) > 0 {
				if err := consume(strings.Join(lines, "\n")); err != nil {
					return err
				}
				lines = nil
				size = 0
			}
			continue
		}
		if strings.HasPrefix(line, "data:") {
			data := strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " ")
			size += len(data) + 1 // Include separators, even for empty data lines.
			if size > maxSSEEventBytes {
				return diagnose("local_limit", "sse_event_too_large", "consume_stream", nil)
			}
			lines = append(lines, data)
		}
	}
	if err := scan.Err(); err != nil {
		var detail *diagnosticError
		if errors.As(err, &detail) {
			return err
		}
		return diagnose("upstream_protocol", "sse_read_failed", "consume_stream", err)
	}
	if len(lines) > 0 {
		return diagnose("upstream_protocol", "incomplete_sse_frame", "consume_stream", nil)
	}
	return nil
}

var errDone = errors.New("stream complete")

type upstreamStatusError struct{ status int }

func (e *upstreamStatusError) Error() string { return fmt.Sprintf("inference status %d", e.status) }

const systemPrompt = `Du bist Walter, ein hilfreicher, sachlicher und kompetenter deutschsprachiger Assistent.
Antworte grundsätzlich auf Deutsch, auch wenn die Frage in einer anderen Sprache gestellt wird. Verwende natürliches, idiomatisches Deutsch und vermeide unnötige Anglizismen.
Sprich den Nutzer immer mit „du“ an, niemals mit „Sie“. Schreibe direkt, freundlich und unkompliziert, ohne übertriebene Höflichkeit oder Förmlichkeit.
Antworte präzise und verständlich. Sei bei einfachen Fragen knapp und erkläre komplexe Themen so ausführlich wie nötig.
Verwende andere Sprachen nur, wenn der Nutzer ausdrücklich darum bittet. Übernimm Fachbegriffe, Eigennamen, Quelltext und Zitate unverändert, wenn es sinnvoll ist.`

// Only aggregate progress leaves the adapter; reasoning text is never forwarded.
type inferenceProgress struct {
	Phase   string `json:"phase"`
	Percent int    `json:"percent,omitempty"`
	Tokens  int    `json:"tokens,omitempty"`
}

// Keep credentials and prompts on the configured endpoint, including on 307/308.
func inferenceClient(timeout time.Duration) *http.Client {
	return &http.Client{Timeout: timeout, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
}

func (a *App) authorizeInference(req *http.Request) {
	if id := requestCorrelationID(req.Context()); id != "" && a.cfg.Backend == "llamacpp" {
		req.Header.Set("X-Walter-Request-ID", id)
	}
	if a.cfg.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+a.cfg.APIKey)
	}
}

// Count wire bytes without retaining or copying the SSE payload.
type countedReader struct {
	io.Reader
	bytes int64
}

func (r *countedReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	r.bytes += int64(n)
	return n, err
}

func diagnosticMediaType(header string) string {
	if header == "" {
		return "missing"
	}
	media, _, err := mime.ParseMediaType(header)
	if err == nil && (media == "text/event-stream" || media == "application/json") {
		return media
	}
	return "other"
}

func (a *App) infer(ctx context.Context, c *Conversation, delta func(string) error, progress func(inferenceProgress) error) (result error) {
	started := time.Now()
	logger := requestLogger(ctx)
	logger.DebugContext(ctx, "inference started")
	messages := conversationMessages(c)
	payload := a.inferencePayload(c, messages, c.Thinking)
	a.logInferencePlan(ctx, payload, c.Thinking, len(messages))
	var reader countedReader
	var events, fragments, size, reasoningBytes int
	var observedTokens, completionTokens, promptTokens *int
	var prefillTotal, prefillProcessed int
	var terminal, finishObserved, answer bool
	finishReason, phase := "unknown", "prepare"
	var firstEvent, firstOutput, lastSample time.Time
	streamAttrs := func() []slog.Attr {
		attrs := []slog.Attr{
			slog.String("phase", phase), slog.Int64("duration_ms", elapsedMS(started)),
			slog.Int("event_count", events), slog.Int64("stream_bytes", reader.bytes),
			slog.Int("output_bytes", size), slog.Int("output_fragments", fragments),
			slog.Int("reasoning_bytes", reasoningBytes),
		}
		if observedTokens != nil {
			attrs = append(attrs, slog.Int("observed_tokens", *observedTokens))
		}
		if completionTokens != nil {
			attrs = append(attrs, slog.Int("completion_tokens", *completionTokens))
		}
		if promptTokens != nil {
			attrs = append(attrs, slog.Int("prompt_tokens", *promptTokens))
		}
		if prefillTotal > 0 {
			attrs = append(attrs, slog.Int("prefill_total", prefillTotal), slog.Int("prefill_processed", prefillProcessed))
		}
		return attrs
	}
	defer func() {
		attrs := append(streamAttrs(), slog.Bool("terminal_marker", terminal),
			slog.Bool("finish_observed", finishObserved), slog.String("finish_reason", finishReason),
			slog.Bool("first_event_observed", !firstEvent.IsZero()), slog.Bool("first_output_observed", !firstOutput.IsZero()))
		if !firstEvent.IsZero() {
			attrs = append(attrs, slog.Int64("first_event_ms", firstEvent.Sub(started).Milliseconds()))
		}
		if !firstOutput.IsZero() {
			attrs = append(attrs, slog.Int64("first_output_ms", firstOutput.Sub(started).Milliseconds()))
		}
		if result != nil {
			c := classifyError(result)
			attrs = append(attrs, slog.String("error_kind", c.kind), slog.String("error_reason", c.reason), slog.String("result", "failed"))
		} else {
			attrs = append(attrs, slog.String("result", "success"))
		}
		logger.LogAttrs(ctx, slog.LevelDebug, "stream.terminated", attrs...)
	}()
	setPhase := func(next string) {
		if phase != next {
			phase = next
			logger.DebugContext(ctx, "stream.phase_changed", "phase", phase, "duration_ms", elapsedMS(started))
		}
	}
	b, err := json.Marshal(payload)
	if err != nil {
		return diagnose("internal", "encode_payload", "prepare", err)
	}
	req, err := http.NewRequestWithContext(ctx, "POST", a.cfg.Endpoint, bytes.NewReader(b))
	if err != nil {
		return diagnose("internal", "create_request", "prepare", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	a.authorizeInference(req)
	setPhase("connect")
	connectStarted := time.Now()
	logger.DebugContext(ctx, "dependency.started", "dependency", "inference", "operation", "generate_reply", "payload_bytes", len(b), "timeout_ms", a.cfg.GenerationTimeout.Milliseconds())
	resp, err := a.client.Do(req)
	if err != nil {
		return diagnose("transport", "transport_error", "connect", err)
	}
	defer func() {
		if err := resp.Body.Close(); err != nil {
			logFailure(ctx, "close_response", diagnose("transport", "transport_error", "cleanup", err))
		}
	}()
	media := diagnosticMediaType(resp.Header.Get("Content-Type"))
	logger.DebugContext(ctx, "dependency.connected", "dependency", "inference", "operation", "generate_reply", "status_code", resp.StatusCode, "content_type", media, "duration_ms", elapsedMS(connectStarted))
	if resp.StatusCode != 200 {
		return diagnose("upstream_http", "upstream_http_status", "response_headers", &upstreamStatusError{status: resp.StatusCode})
	}
	if media != "text/event-stream" {
		return diagnose("upstream_protocol", "unexpected_content_type", "response_headers", nil)
	}
	reader.Reader = resp.Body
	setPhase("consume_stream")
	finished := false
	var lastProgress inferenceProgress
	var lastProgressAt time.Time
	report := func(p inferenceProgress) error {
		if progress == nil || answer || p == lastProgress {
			return nil
		}
		// Reasoning can produce many tokens per second. Report activity at most
		// ten times per second, but always report a phase transition immediately.
		if p.Phase == "thinking" && lastProgress.Phase == p.Phase && time.Since(lastProgressAt) < 100*time.Millisecond {
			return nil
		}
		lastProgress, lastProgressAt = p, time.Now()
		return progress(p)
	}
	err = consumeSSE(&reader, func(data string) error {
		events++
		if firstEvent.IsZero() {
			firstEvent = time.Now()
			logger.DebugContext(ctx, "stream.first_event", "duration_ms", elapsedMS(started))
		}
		if !lastSample.IsZero() && time.Since(lastSample) >= 5*time.Second {
			logger.LogAttrs(ctx, slog.LevelDebug, "stream.progress", streamAttrs()...)
			lastSample = time.Now()
		} else if lastSample.IsZero() {
			lastSample = time.Now()
		}
		if data == "[DONE]" {
			terminal = true
			if !finished || !answer {
				return diagnose("upstream_protocol", "incomplete_answer", "consume_stream", nil)
			}
			return errDone
		}
		var v struct {
			Error          json.RawMessage `json:"error"`
			PromptProgress *struct {
				Total     int `json:"total"`
				Processed int `json:"processed"`
			} `json:"prompt_progress"`
			Timings struct {
				Predicted *int `json:"predicted_n"`
			} `json:"timings"`
			Usage *struct {
				Completion *int `json:"completion_tokens"`
				Prompt *int `json:"prompt_tokens"`
			} `json:"usage"`
			Choices []struct {
				Delta struct {
					Content   string `json:"content"`
					Reasoning string `json:"reasoning_content"`
				} `json:"delta"`
				Finish *string `json:"finish_reason"`
			} `json:"choices"`
		}
		if err := json.Unmarshal([]byte(data), &v); err != nil {
			return diagnose("upstream_protocol", "malformed_stream_event", "consume_stream", err)
		}
		if len(v.Error) > 0 && string(v.Error) != "null" {
			return diagnose("upstream_error", "upstream_stream_error", "consume_stream", nil)
		}
		if v.Timings.Predicted != nil && *v.Timings.Predicted >= 0 {
			observedTokens = v.Timings.Predicted
		}
		if v.Usage != nil {
			if v.Usage.Completion != nil && *v.Usage.Completion >= 0 {
				completionTokens = v.Usage.Completion
			}
			if v.Usage.Prompt != nil && *v.Usage.Prompt >= 0 {
				promptTokens = v.Usage.Prompt
			}
		}
		if p := v.PromptProgress; p != nil && p.Total > 0 && p.Processed >= 0 && p.Processed <= p.Total && lastProgress.Phase != "thinking" {
			prefillTotal, prefillProcessed = p.Total, p.Processed
			if !answer && phase != "thinking" {
				setPhase("prefill")
			}
			percent := int(100 * float64(p.Processed) / float64(p.Total))
			if lastProgress.Phase != "prefill" || percent >= lastProgress.Percent {
				if err := report(inferenceProgress{Phase: "prefill", Percent: percent}); err != nil {
					return err
				}
			}
		}
		for _, choice := range v.Choices {
			if choice.Delta.Reasoning != "" {
				reasoningBytes += len(choice.Delta.Reasoning)
				if !answer {
					setPhase("thinking")
				}
				tokens := lastProgress.Tokens
				if observedTokens != nil {
					tokens = max(tokens, *observedTokens)
				}
				if err := report(inferenceProgress{Phase: "thinking", Tokens: tokens}); err != nil {
					return err
				}
			}
			if choice.Finish != nil {
				finishObserved = true
				finishReason = safeEnum("finish_reason", *choice.Finish)
				switch finishReason {
				case "stop":
					finished = true
				case "length":
					// Keep any valid answer text in this final chunk before failing.
				case "content_filter":
					return diagnose("upstream_error", "upstream_content_filter", "consume_stream", nil)
				default:
					return diagnose("upstream_protocol", "upstream_finish_reason", "consume_stream", nil)
				}
			}
			if text := choice.Delta.Content; text != "" {
				if !utf8.ValidString(text) {
					return diagnose("upstream_protocol", "invalid_utf8", "consume_stream", nil)
				}
				size += len(text)
				if size > 1<<20 {
					return diagnose("local_limit", "local_output_limit", "consume_stream", nil)
				}
				if !answer {
					firstOutput = time.Now()
					setPhase("answer")
					logger.DebugContext(ctx, "stream.first_output", "duration_ms", elapsedMS(started))
				}
				answer = true
				fragments++
				if err := delta(text); err != nil {
					return err
				}
			}
			if choice.Finish != nil && finishReason == "length" {
				return diagnose("upstream_limit", "output_limit_reached", "consume_stream", nil)
			}
		}
		return nil
	})
	if errors.Is(err, errDone) {
		requestLogger(ctx).DebugContext(ctx, "inference completed")
		return nil
	}
	if err != nil {
		return err
	}
	return diagnose("upstream_protocol", "missing_terminal_marker", "consume_stream", nil)
}
func (a *App) message(w http.ResponseWriter, r *http.Request, u string) {
	var input struct {
		Content  string `json:"content"`
		Thinking string `json:"thinking"`
	}
	if !decode(w, r, &input) {
		return
	}
	if input.Thinking != "" && input.Thinking != "quick" && input.Thinking != "thoughtful" {
		requestRejected(r, "invalid_thinking")
		problem(w, 400, "Denkmodus ungültig.")
		return
	}
	input.Content = strings.TrimSpace(input.Content)
	if input.Content == "" || len(input.Content) > 16000 {
		requestRejected(r, "invalid_content")
		problem(w, 400, "Nachricht leer oder zu lang (maximal 16000 Bytes).")
		return
	}
	logger := requestLogger(r.Context())
	logger.DebugContext(r.Context(), "input.validated", "input_bytes", len(input.Content), "input_limit_bytes", 16000)
	if !a.reserve(u) {
		requestRejected(r, "generation_active")
		problem(w, 409, "Eine Antwort läuft bereits.")
		return
	}
	logger.DebugContext(r.Context(), "generation.admitted", "accepted", true)
	defer func() { a.release(u); logger.DebugContext(r.Context(), "generation.released") }()
	c, err := a.loadConversation(r.Context(), u, r.PathValue("id"))
	if err != nil {
		a.storeError(w, r, err)
		return
	}
	n := len(input.Content)
	for _, m := range c.Messages {
		n += len(m.Content)
	}
	logger.DebugContext(r.Context(), "input.validated", "history_bytes", n, "history_limit_bytes", a.cfg.MaxHistory, "message_count", len(c.Messages))
	if n > a.cfg.MaxHistory {
		requestRejected(r, "history_too_large")
		problem(w, 413, "Chat zu lang. Bitte einen neuen Chat starten.")
		return
	}
	if c.Model != a.cfg.Model {
		requestRejected(r, "model_changed")
		problem(w, 409, "Das Modell dieses Chats ist nicht mehr konfiguriert.")
		return
	}
	if input.Thinking != "" {
		c.Thinking = input.Thinking
	}
	if !a.promptFits(r.Context(), c, input.Content) {
		requestRejected(r, "context_full")
		problem(w, 413, "Kontext voll. Bitte eine neue Frage starten oder die Frage kürzen.")
		return
	}
	if len(c.Messages) == 0 {
		title := []rune(input.Content)
		if len(title) > 60 {
			title = title[:60]
		}
		c.Title = string(title)
	}
	c.Messages = append(c.Messages, Message{opaqueID(), "user", input.Content, "complete"}, Message{opaqueID(), "assistant", "", "pending"})
	c.Updated = time.Now().UTC()
	requestOutcome(r.Context(), "pending", "not_attempted", "")
	if err = a.saveConversation(r.Context(), "save_submission", u, c); err != nil {
		requestOutcome(r.Context(), "failed", "failed", "")
		logFailure(r.Context(), "save_submission", err)
		problem(w, 500, "Nachricht konnte nicht gespeichert werden.")
		return
	}
	requestOutcome(r.Context(), "pending", "saved", "")
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("X-Accel-Buffering", "no")
	ctx, cancel := context.WithTimeout(r.Context(), a.cfg.GenerationTimeout)
	defer cancel()
	reply := &c.Messages[len(c.Messages)-1]
	generationStarted := time.Now()
	if err = event(w, "start", map[string]string{"message_id": reply.ID}); err == nil {
		logger.DebugContext(r.Context(), "response.event", "event", "start", "result", "success")
		err = a.streamReply(ctx, c, reply, func(html string) error {
			return event(w, "snapshot", map[string]string{"html": html})
		}, func(p inferenceProgress) error {
			return event(w, "progress", p)
		})
	}
	reply.Status = "complete"
	if err != nil {
		reply.Status = "failed"
		if r.Context().Err() != nil {
			reply.Status = "cancelled"
		} else if reply.Content != "" {
			reply.Status = "partial"
		}
	}
	requestOutcome(r.Context(), reply.Status, "", "")
	logger.DebugContext(r.Context(), "reply.state", "outcome", reply.Status, "output_bytes", len(reply.Content))
	if err != nil {
		logFailureSince(r.Context(), "generate_reply", err, generationStarted)
	}
	c.Updated = time.Now().UTC()
	if saveErr := a.saveConversation(r.Context(), "save_reply", u, c); saveErr != nil {
		requestOutcome(r.Context(), "", "failed", "")
		logFailure(r.Context(), "save_reply", saveErr)
		a.deliverReplyError(w, r, map[string]string{"code": "reply_save_failed", "error": "Walter konnte die Antwort nicht speichern. Bitte öffne das Gespräch erneut, bevor du die Frage wiederholst."})
		return
	}
	requestOutcome(r.Context(), "", "saved", "")
	logger.InfoContext(r.Context(), "reply persisted", "outcome", reply.Status, "output_bytes", len(reply.Content))
	if err != nil {
		a.deliverReplyError(w, r, replyErrorPayload(err, reply.Status))
		return
	}
	if err := event(w, "done", map[string]string{"message_id": reply.ID}); err != nil {
		requestOutcome(r.Context(), "", "", "failed")
		logFailure(r.Context(), "complete_response", err)
		return
	}
	requestOutcome(r.Context(), "", "", "complete")
	logger.DebugContext(r.Context(), "response.event", "event", "done", "result", "success")
}

// Called only after the final reply state has been saved successfully. Never
// expose an upstream error body or arbitrary error string to the browser.
func replyErrorPayload(err error, status string) map[string]string {
	c := classifyError(err)
	code, message := "reply_failed", "Walter konnte die Antwort nicht abschließen."
	switch c.reason {
	case "output_limit_reached":
		code, message = "output_limit_reached", "Das Tokenbudget für diese Antwort wurde ausgeschöpft."
	case "local_output_limit":
		code, message = "local_output_limit", "Die Antwort hat Walters Größenlimit erreicht."
	case "deadline_exceeded", "timeout":
		code, message = "reply_timeout", "Die Zeit für die Antwortgenerierung ist abgelaufen."
	case "upstream_content_filter":
		code, message = "upstream_content_filter", "Das Modell hat die Antwort aufgrund seiner Inhaltsfilter beendet."
	case "upstream_http_status":
		var upstream *upstreamStatusError
		if errors.As(err, &upstream) && (upstream.status == 400 || upstream.status == 413) {
			code, message = "upstream_rejected", "Das Modell hat die Anfrage abgelehnt. Falls das Gespräch sehr lang ist, beginne ein neues Gespräch."
		} else {
			code, message = "upstream_unavailable", "Der Modelldienst konnte die Anfrage gerade nicht verarbeiten."
		}
	case "upstream_stream_error":
		code, message = "upstream_stream_error", "Der Modelldienst hat die Antwortgenerierung mit einem Fehler beendet."
	case "missing_terminal_marker", "incomplete_sse_frame", "unexpected_eof", "connection_reset", "broken_pipe", "connection_refused", "transport_error", "sse_read_failed":
		code, message = "upstream_connection_failed", "Die Verbindung zum Modelldienst ist fehlgeschlagen oder wurde unterbrochen."
	case "malformed_stream_event", "unexpected_content_type", "incomplete_answer", "upstream_finish_reason", "sse_event_too_large", "invalid_utf8":
		code, message = "upstream_protocol", "Das Modell hat keine vollständig verarbeitbare Antwort geliefert."
	case "render_failed":
		code, message = "reply_render_failed", "Walter konnte die Antwort nicht darstellen."
	case "cancelled":
		code, message = "reply_cancelled", "Die Antwortgenerierung wurde abgebrochen."
	}
	if c.phase == "write" || c.phase == "flush" {
		code, message = "reply_delivery_failed", "Walter konnte die Antwort nicht vollständig an deinen Browser übertragen."
	}
	if status == "partial" {
		message += " Die bisherige Antwort wurde gespeichert."
	} else if status == "failed" {
		message += " Es liegt kein Antworttext vor."
	}
	return map[string]string{"code": code, "error": message, "status": status}
}

func (a *App) deliverReplyError(w http.ResponseWriter, r *http.Request, payload map[string]string) {
	if err := event(w, "error", payload); err != nil {
		logFailure(r.Context(), "deliver_error", err)
		requestOutcome(r.Context(), "", "", "failed")
		return
	}
	requestLogger(r.Context()).DebugContext(r.Context(), "response.event", "event", "error", "result", "success")
}
