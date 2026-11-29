package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	requestRecordLimit = 128
	requestPrefixLimit = 32
	requestEvidenceLimit = 16
	requestTailLimit = requestRecordLimit - requestPrefixLimit - requestEvidenceLimit
	diagnosticAttrLimit = 32
	diagnosticGroupDepth = 4
)

type requestLogKey struct{}

func requestLogger(ctx context.Context) *slog.Logger {
	if logger, ok := ctx.Value(requestLogKey{}).(*slog.Logger); ok {
		return logger
	}
	return slog.Default()
}

func recorderFrom(ctx context.Context) *requestRecorder {
	if h, ok := requestLogger(ctx).Handler().(*requestHandler); ok {
		return h.recorder
	}
	return nil
}

func markRequestFailure(ctx context.Context, reason string) {
	if f := recorderFrom(ctx); f != nil {
		f.fail(reason)
	}
}

func requestCorrelationID(ctx context.Context) string {
	if f := recorderFrom(ctx); f != nil {
		return f.id
	}
	return ""
}

// An application can complete successfully even when a dependency or delivery
// failed. Track these dimensions independently from retention.
func requestOutcome(ctx context.Context, application, persistence, delivery string) {
	if f := recorderFrom(ctx); f != nil {
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.closed {
			return
		}
		if application != "" {
			f.application = safeEnum("outcome", application)
		}
		if persistence != "" {
			f.persistence = safeEnum("persistence", persistence)
		}
		if delivery != "" {
			f.delivery = safeEnum("delivery", delivery)
		}
	}
}

type retainedRecord struct {
	record slog.Record
	output slog.Handler
	seq    int
	key    string
}

// Request work must be joined before finalization. Late calls report a
// correlated lifecycle defect once without reopening the recording.
type requestRecorder struct {
	mu       sync.Mutex
	id       string
	output   slog.Handler
	records  []retainedRecord // bounded prefix followed by rolling tail
	evidence []retainedRecord // bounded distinct error evidence
	failures []string
	seq, dropped, aggregated int
	closed, lateReported bool
	status int
	bytes int64
	elapsed time.Duration
	headersCommitted bool
	application, persistence, delivery, responseReason string
}

type requestHandler struct {
	recorder *requestRecorder
	output   slog.Handler
	depth, scopedAttrs int
}

func (h *requestHandler) Enabled(_ context.Context, level slog.Level) bool {
	return level >= slog.LevelDebug
}

func (h *requestHandler) Handle(ctx context.Context, record slog.Record) error {
	record = redactRecordBudget(record, diagnosticAttrLimit-h.scopedAttrs, h.depth)
	f := h.recorder
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		if f.lateReported {
			return nil
		}
		f.lateReported = true
		late := slog.NewRecord(time.Now(), slog.LevelError, "late request event", 0)
		late.AddAttrs(slog.String("failure_reason", "late_work"))
		return f.output.Handle(context.WithoutCancel(ctx), late)
	}

	f.seq++
	record.AddAttrs(slog.Int("sequence", f.seq))
	entry := retainedRecord{record: record.Clone(), output: h.output, seq: f.seq}
	// The initial context is always protected. After that, keep important
	// failure evidence separately from high-frequency diagnostic progress.
	if len(f.records) < requestPrefixLimit {
		f.records = append(f.records, entry)
		return nil
	}
	if record.Level >= slog.LevelError {
		entry.key = evidenceKey(record)
		for _, existing := range f.evidence {
			if existing.key == entry.key {
				f.aggregated++
				return nil
			}
		}
		if len(f.evidence) == requestEvidenceLimit {
			// Preserve the first half, roll the more recent distinct failures.
			copy(f.evidence[requestEvidenceLimit/2:], f.evidence[requestEvidenceLimit/2+1:])
			f.evidence[len(f.evidence)-1] = entry
			f.dropped++
		} else {
			f.evidence = append(f.evidence, entry)
		}
		return nil
	}
	if len(f.records) == requestPrefixLimit+requestTailLimit {
		copy(f.records[requestPrefixLimit:], f.records[requestPrefixLimit+1:])
		f.records[len(f.records)-1] = entry
		f.dropped++
		return nil
	}
	f.records = append(f.records, entry)
	return nil
}

func evidenceKey(record slog.Record) string {
	key := record.Message
	record.Attrs(func(attr slog.Attr) bool {
		switch attr.Key {
		case "operation", "phase", "error_kind", "error_reason", "status_code":
			key += "|" + attr.Key + "=" + attr.Value.String()
		}
		return true
	})
	return key
}

func (h *requestHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	budget := diagnosticAttrLimit - h.scopedAttrs
	safe := redactAttrsBudget(attrs, &budget, h.depth)
	return &requestHandler{
		recorder: h.recorder, output: h.output.WithAttrs(safe),
		depth: h.depth, scopedAttrs: diagnosticAttrLimit - budget,
	}
}

func (h *requestHandler) WithGroup(name string) slog.Handler {
	if name == "" || h.depth >= diagnosticGroupDepth {
		return h
	}
	return &requestHandler{
		recorder: h.recorder, output: h.output.WithGroup(safeGroup(name)),
		depth: h.depth + 1, scopedAttrs: h.scopedAttrs,
	}
}

func (f *requestRecorder) fail(reason string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return
	}
	f.failLocked(reason)
}

func (f *requestRecorder) failLocked(reason string) {
	reason = safeEnum("failure_reason", reason)
	if !slices.Contains(f.failures, reason) {
		f.failures = append(f.failures, reason)
	}
}

func (f *requestRecorder) responseFailed(reason string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return
	}
	f.failLocked(reason)
	f.delivery = "failed"
	if f.responseReason == "" {
		f.responseReason = classifyError(err).reason
	}
}

func (f *requestRecorder) finish(ctx context.Context) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return
	}
	f.closed = true
	defer func() { f.records = nil; f.evidence = nil; f.failures = nil }()
	if len(f.failures) == 0 {
		return
	}

	ctx = context.WithoutCancel(ctx)
	entries := append(f.records, f.evidence...)
	slices.SortFunc(entries, func(a, b retainedRecord) int { return a.seq - b.seq })
	for _, entry := range entries {
		// JSON/Text handlers filter in Enabled, not Handle.
		_ = entry.output.Handle(ctx, entry.record)
	}
	application := f.application
	if slices.Contains(f.failures, "panic") {
		application = "failed"
	}
	if application == "" {
		switch {
		case slices.Contains(f.failures, "panic"):
			application = "failed"
		case slices.Contains(f.failures, "cancelled"):
			application = "cancelled"
		case slices.Contains(f.failures, "deadline_exceeded"):
			application = "failed"
		case f.status >= 400 && f.status < 500:
			application = "rejected"
		case f.status >= 500:
			application = "failed"
		default:
			application = "unknown"
		}
	}
	persistence := f.persistence
	if persistence == "" {
		persistence = "not_required"
	}
	delivery := f.delivery
	if delivery == "" {
		switch {
		case slices.Contains(f.failures, "panic") || slices.Contains(f.failures, "cancelled") || slices.Contains(f.failures, "deadline_exceeded"):
			delivery = "interrupted"
		case f.status == 0:
			delivery = "unknown"
		default:
			delivery = "complete"
		}
	}
	summary := slog.NewRecord(time.Now(), slog.LevelError, "request failed", 0)
	summary.AddAttrs(
		slog.Int("sequence", f.seq+1), slog.String("failure_reason", strings.Join(f.failures, ",")),
		slog.String("outcome", application), slog.String("persistence", persistence), slog.String("delivery", delivery),
		slog.Int64("duration_ms", f.elapsed.Milliseconds()), slog.Int64("response_bytes", f.bytes),
		slog.Bool("headers_committed", f.headersCommitted), slog.Int("dropped_records", f.dropped),
		slog.Int("aggregated_records", f.aggregated),
	)
	if f.status != 0 {
		summary.AddAttrs(slog.Int("status_code", f.status))
	}
	if f.responseReason != "" {
		summary.AddAttrs(slog.String("response_error_reason", safeEnum("error_reason", f.responseReason)))
	}
	_ = f.output.Handle(ctx, summary)
}

// Retain only fixed event names and bounded, allowlisted values before buffering.
func redactRecord(record slog.Record) slog.Record {
	return redactRecordBudget(record, diagnosticAttrLimit, 0)
}

func redactRecordBudget(record slog.Record, budget, depth int) slog.Record {
	message := record.Message
	if !slices.Contains(diagnosticMessages, message) {
		message = "diagnostic event"
	}
	safe := slog.NewRecord(record.Time, record.Level, message, record.PC)
	attrs := make([]slog.Attr, 0, min(record.NumAttrs(), diagnosticAttrLimit))
	record.Attrs(func(attr slog.Attr) bool {
		attrs = append(attrs, attr)
		return len(attrs) < diagnosticAttrLimit
	})
	safe.AddAttrs(redactAttrsBudget(attrs, &budget, depth)...)
	return safe
}

func redactAttrs(attrs []slog.Attr) []slog.Attr {
	budget := diagnosticAttrLimit
	return redactAttrsBudget(attrs, &budget, 0)
}

func redactAttrsBudget(attrs []slog.Attr, budget *int, depth int) []slog.Attr {
	safe := make([]slog.Attr, 0, min(len(attrs), *budget))
	for _, attr := range attrs {
		if *budget == 0 {
			break
		}
		*budget = *budget - 1
		value := attr.Value.Resolve()
		if value.Kind() == slog.KindGroup {
			if depth < diagnosticGroupDepth && (attr.Key == "" || safeGroup(attr.Key) == attr.Key) {
				group := redactAttrsBudget(value.Group(), budget, depth+1)
				if len(group) != 0 {
					safe = append(safe, slog.Attr{Key: attr.Key, Value: slog.GroupValue(group...)})
				}
			}
			continue
		}
		switch {
		case slices.Contains(diagnosticNumericKeys, attr.Key):
			switch value.Kind() {
			case slog.KindInt64, slog.KindUint64, slog.KindFloat64:
				safe = append(safe, slog.Attr{Key: attr.Key, Value: value})
			}
		case slices.Contains(diagnosticBoolKeys, attr.Key):
			if value.Kind() == slog.KindBool {
				safe = append(safe, slog.Bool(attr.Key, value.Bool()))
			}
		case value.Kind() == slog.KindString && knownDiagnosticValue(attr.Key, value.String()):
			safe = append(safe, slog.String(attr.Key, value.String()))
		}
	}
	return safe
}

func safeGroup(name string) string {
	if slices.Contains([]string{"inference", "storage", "upstream", "diagnostic", "request", "response", "context", "auth"}, name) {
		return name
	}
	return "diagnostic"
}

// Unwrap keeps ResponseController deadlines available. FlushError observes
// streaming failures; Write observes failures after a successful status too.
type recordedResponse struct {
	http.ResponseWriter
	recorder *requestRecorder
	status   int
	bytes    int64
}

func (w *recordedResponse) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *recordedResponse) WriteHeader(status int) {
	if w.status == 0 && (status >= 200 || status == http.StatusSwitchingProtocols) {
		w.status = status
		if status >= 400 {
			w.recorder.fail("http_error")
		}
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *recordedResponse) Write(data []byte) (int, error) {
	if w.status == 0 {
		w.WriteHeader(http.StatusOK)
	}
	n, err := w.ResponseWriter.Write(data)
	w.bytes += int64(n)
	if err == nil && n != len(data) {
		err = io.ErrShortWrite
	}
	if err != nil {
		w.recorder.responseFailed("response_write", err)
	}
	return n, err
}

func (w *recordedResponse) FlushError() error {
	if w.status == 0 {
		w.WriteHeader(http.StatusOK)
	}
	err := http.NewResponseController(w.ResponseWriter).Flush()
	if err != nil {
		w.recorder.responseFailed("response_flush", err)
	}
	return err
}

func (w *recordedResponse) Flush() { _ = w.FlushError() }

func recordRequests(next http.Handler, output slog.Handler) http.Handler {
	build := buildRevision()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started := time.Now()
		id := opaqueID()
		w.Header().Set("X-Walter-Request-ID", id)
		w.Header().Set("X-Walter-Build", build)
		output := output.WithAttrs([]slog.Attr{slog.String("request_id", id), slog.String("build", build)})
		recorder := &requestRecorder{id: id, output: output}
		logger := slog.New(&requestHandler{recorder: recorder, output: output})
		ctx := context.WithValue(r.Context(), requestLogKey{}, logger)
		response := &recordedResponse{ResponseWriter: w, recorder: recorder}
		defer func() {
			panicValue := recover()
			if panicValue != nil {
				recorder.fail("panic")
			}
			if err := ctx.Err(); err != nil {
				reason := "cancelled"
				if errors.Is(err, context.DeadlineExceeded) {
					reason = "deadline_exceeded"
				}
				recorder.fail(reason)
			}
			status := response.status
			if status == 0 && panicValue == nil && ctx.Err() == nil {
				status = http.StatusOK
			}
			elapsed := time.Since(started)
			recorder.mu.Lock()
			recorder.status, recorder.bytes, recorder.elapsed = status, response.bytes, elapsed
			recorder.headersCommitted = response.status != 0
			recorder.mu.Unlock()
			logger.DebugContext(ctx, "request completed", "status_code", status, "response_bytes", response.bytes, "duration_ms", elapsed.Milliseconds())
			recorder.finish(ctx)
			// Preserve net/http's recovery policy, including ErrAbortHandler.
			if panicValue != nil {
				panic(panicValue)
			}
		}()
		logger.DebugContext(ctx, "request started", "method", safeEnum("method", r.Method), "request_bytes", r.ContentLength)
		next.ServeHTTP(response, r.WithContext(ctx))
	})
}

var _ http.Flusher = (*recordedResponse)(nil)
