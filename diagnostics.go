package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/url"
	"os"
	"slices"
	"strings"
	"syscall"
	"time"

	"golang.org/x/oauth2"
)

// Only static operational vocabulary is retained. Numeric metadata is never
// derived by serializing arbitrary application payloads or configuration.
var diagnosticMessages = strings.Split("request started|request routed|request rejected|authentication rejected|request completed|operation failed|inference started|inference completed|reply persisted|auth.completed|input.validated|generation.admitted|generation.released|storage.started|storage.completed|context.checked|inference.planned|dependency.started|dependency.connected|dependency.completed|stream.first_event|stream.first_output|stream.phase_changed|stream.progress|stream.terminated|reply.state|response.event|render.completed|service.starting|configuration.validated|oidc.discovery_completed|storage.recovery_completed|service.listening|service.shutdown_started|service.shutdown_completed|http.server_error", "|")

var diagnosticNumericKeys = strings.Fields("status_code errno request_bytes response_bytes duration_ms input_bytes history_bytes history_limit_bytes message_count session_count flow_count group_count active_count capacity input_tokens max_tokens reasoning_budget_tokens timeout_ms payload_bytes event_count stream_bytes output_bytes reasoning_bytes output_fragments observed_tokens completion_tokens prompt_tokens prefill_total prefill_processed elapsed_ms first_event_ms first_output_ms snapshots progress_events render_ms render_count input_limit_bytes output_limit_bytes event_limit_bytes file_bytes record_count temperature top_p top_k min_p presence_penalty repeat_penalty generation_timeout_ms metadata_timeout_ms write_timeout_ms body_limit_bytes count dropped_records aggregated_records")
var diagnosticBoolKeys = strings.Fields("timeout authenticated authorized csrf_valid origin_valid available accepted fallback terminal_marker finish_observed first_output_observed first_event_observed headers_committed enable_thinking preserve_thinking count_known capacity_known write_ok flush_ok durable")

var diagnosticEnums = map[string][]string{
	"operation_reason": strings.Fields("storage_read storage_decode storage_encode storage_mkdir storage_create storage_chmod storage_write storage_sync storage_close storage_rename storage_dir_sync storage_remove storage_cleanup write_failed flush_failed response_encoding invalid_configuration invalid_oidc_identity transport_error"),
	"operation": strings.Fields("load_configuration discover_oidc_provider recover_conversations listen_http shutdown_http list_conversations create_conversation access_conversation render_conversation save_submission save_reply generate_reply complete_response recover_request exchange_oidc_code verify_oidc_identity context_capacity count_input get_conversation delete_conversation load_conversation save_conversation list_conversation recover_conversation render_markdown deliver_start deliver_snapshot deliver_progress deliver_error deliver_done close_response cleanup_storage test_request"),
	"error_kind": strings.Fields("internal unknown cancelled deadline_exceeded permission_denied not_found disk_full transport upstream_http upstream_protocol upstream_limit upstream_error local_limit validation persistence rendering downstream oidc configuration"),
	"error_reason": strings.Fields("unknown cancelled deadline_exceeded permission_denied not_found disk_full connection_refused connection_reset broken_pipe short_write unexpected_eof transport_error timeout upstream_http_status oidc_http_status malformed_json malformed_stream_event missing_terminal_marker incomplete_sse_frame sse_event_too_large sse_read_failed unexpected_content_type incomplete_answer output_limit_reached upstream_content_filter upstream_finish_reason upstream_stream_error invalid_utf8 local_output_limit encode_payload create_request invalid_capacity invalid_token_count metadata_endpoint_unavailable invalid_stored_id invalid_id storage_read storage_decode storage_encode storage_mkdir storage_create storage_chmod storage_write storage_sync storage_close storage_rename storage_dir_sync storage_remove storage_cleanup render_failed write_failed flush_failed deadline_setup_failed response_encoding invalid_configuration invalid_oidc_identity"),
	"failure_reason": strings.Fields("application_error http_error panic cancelled deadline_exceeded response_write response_flush response_encoding late_work unknown"),
	"phase": strings.Fields("prepare connect response_headers consume_stream prefill thinking answer finalize render write flush metadata persistence cleanup decode auth verify startup"),
	"backend": strings.Fields("llamacpp openai"),
	"mode": strings.Fields("quick thoughtful"),
	"dependency": strings.Fields("inference oidc"),
	"content_type": strings.Fields("text/event-stream application/json other missing"),
	"finish_reason": strings.Fields("stop length content_filter tool_calls function_call unknown"),
	"outcome": strings.Fields("complete partial failed cancelled rejected pending unknown"),
	"persistence": strings.Fields("saved failed not_required not_attempted"),
	"delivery": strings.Fields("complete failed interrupted unknown"),
	"result": strings.Fields("success failed rejected skipped fallback unknown"),
	"decision": strings.Fields("accepted rejected unavailable not_supported model_changed empty_history incomplete_history count_unknown capacity_unknown"),
	"event": strings.Fields("start snapshot progress error done"),
	"filesystem_operation": strings.Fields("open read write mkdir mkdirall chmod sync close rename remove readdir stat lstat"),
	"http_operation": strings.Fields("Get Post Put Delete Head Patch Options GET POST PUT DELETE HEAD PATCH OPTIONS"),
	"method": strings.Fields("GET HEAD POST PUT DELETE CONNECT OPTIONS TRACE PATCH unknown"),
	"reasoning_effort": strings.Fields("none minimal low medium high xhigh unknown"),
	"route": strings.Split("GET /api/site|GET /healthz|GET /auth/login|GET /auth/callback|POST /auth/logout|GET /api/session|GET /api/conversations|POST /api/conversations|GET /api/conversations/{id}|DELETE /api/conversations/{id}|POST /api/conversations/{id}/messages|GET /|unmatched", "|"),
	"auth_reason": strings.Fields("cookie_missing cookie_invalid session_expired session_unknown csrf_invalid login_flows_full login_state_invalid login_flow_missing login_flow_expired token_exchange_failed identity_missing identity_invalid groups_invalid groups_denied sessions_full"),
	"rejection_reason": strings.Fields("origin_invalid invalid_json invalid_thinking invalid_content generation_active conversation_missing history_too_large model_changed context_full"),
}

func knownDiagnosticValue(key, value string) bool {
	return slices.Contains(diagnosticEnums[key], value)
}

func safeEnum(key, value string) string {
	if knownDiagnosticValue(key, value) {
		return value
	}
	return "unknown"
}

type diagnosticError struct {
	kind, reason, phase string
	cause error
}

func (e *diagnosticError) Error() string { return e.reason }
func (e *diagnosticError) Unwrap() error { return e.cause }

func diagnose(kind, reason, phase string, cause error) error {
	return &diagnosticError{kind: kind, reason: reason, phase: phase, cause: cause}
}

type errorClassification struct {
	kind, reason, phase string
}

func classifyError(err error) errorClassification {
	c := errorClassification{kind: "internal", reason: "unknown"}
	var detail *diagnosticError
	if errors.As(err, &detail) {
		c = errorClassification{kind: safeEnum("error_kind", detail.kind), reason: safeEnum("error_reason", detail.reason), phase: safeEnum("phase", detail.phase)}
	}
	switch {
	case errors.Is(err, context.Canceled):
		c.kind, c.reason = "cancelled", "cancelled"
	case errors.Is(err, context.DeadlineExceeded):
		c.kind, c.reason = "deadline_exceeded", "deadline_exceeded"
	case errors.Is(err, os.ErrPermission):
		c.kind, c.reason = "permission_denied", "permission_denied"
	case errors.Is(err, os.ErrNotExist):
		c.kind, c.reason = "not_found", "not_found"
	case errors.Is(err, syscall.ENOSPC):
		c.kind, c.reason = "disk_full", "disk_full"
	case errors.Is(err, syscall.ECONNREFUSED):
		c.kind, c.reason = "transport", "connection_refused"
	case errors.Is(err, syscall.ECONNRESET):
		c.kind, c.reason = "transport", "connection_reset"
	case errors.Is(err, syscall.EPIPE), errors.Is(err, io.ErrClosedPipe):
		c.kind, c.reason = "transport", "broken_pipe"
	case errors.Is(err, io.ErrShortWrite):
		c.kind, c.reason = "transport", "short_write"
	case errors.Is(err, io.ErrUnexpectedEOF):
		c.kind, c.reason = "transport", "unexpected_eof"
	default:
		var upstream *upstreamStatusError
		var tokenErr *oauth2.RetrieveError
		var netErr net.Error
		var syntax *json.SyntaxError
		var badType *json.UnmarshalTypeError
		switch {
		case errors.As(err, &upstream):
			c.kind, c.reason = "upstream_http", "upstream_http_status"
		case errors.As(err, &tokenErr):
			c.kind, c.reason = "oidc", "oidc_http_status"
		case errors.As(err, &netErr) && netErr.Timeout():
			c.kind, c.reason = "deadline_exceeded", "timeout"
		case detail == nil && (errors.As(err, &syntax) || errors.As(err, &badType)):
			c.kind, c.reason = "validation", "malformed_json"
		case detail == nil && errors.As(err, &netErr):
			c.kind, c.reason = "transport", "transport_error"
		}
	}
	return c
}

// All callers, including startup, use the same safe vocabulary. External
// Error() strings, response bodies, URLs and arbitrary provider codes are excluded.
func logFailure(ctx context.Context, operation string, err error) {
	logFailureSince(ctx, operation, err, time.Time{})
}

func logFailureSince(ctx context.Context, operation string, err error, started time.Time) {
	markRequestFailure(ctx, "application_error")
	c := classifyError(err)
	attrs := []slog.Attr{slog.String("operation", safeEnum("operation", operation)), slog.String("error_kind", c.kind), slog.String("error_reason", c.reason)}
	var detail *diagnosticError
	if errors.As(err, &detail) && knownDiagnosticValue("operation_reason", detail.reason) {
		attrs = append(attrs, slog.String("operation_reason", detail.reason))
	}
	if c.phase != "" {
		attrs = append(attrs, slog.String("phase", c.phase))
	}
	if !started.IsZero() {
		attrs = append(attrs, slog.Int64("duration_ms", time.Since(started).Milliseconds()))
	}
	var pathErr *os.PathError
	if errors.As(err, &pathErr) {
		attrs = append(attrs, slog.String("filesystem_operation", pathErr.Op))
	}
	var errno syscall.Errno
	if errors.As(err, &errno) {
		attrs = append(attrs, slog.Int("errno", int(errno)))
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		attrs = append(attrs, slog.String("http_operation", urlErr.Op))
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		attrs = append(attrs, slog.Bool("timeout", netErr.Timeout()))
	}
	var upstream *upstreamStatusError
	if errors.As(err, &upstream) {
		attrs = append(attrs, slog.Int("status_code", upstream.status))
	}
	var tokenErr *oauth2.RetrieveError
	if errors.As(err, &tokenErr) && tokenErr.Response != nil {
		attrs = append(attrs, slog.Int("status_code", tokenErr.Response.StatusCode))
	}
	requestLogger(ctx).LogAttrs(ctx, slog.LevelError, "operation failed", redactAttrs(attrs)...)
}

func elapsedMS(start time.Time) int64 { return time.Since(start).Milliseconds() }
