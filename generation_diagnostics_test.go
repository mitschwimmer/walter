package main

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

func TestGenerationFailureReports(t *testing.T) {
	for _, tc := range []struct {
		name, terminal, reason, finish string
		done, storageFails bool
	}{
		{"length", "{\"choices\":[{\"finish_reason\":\"length\"}]}\n\n", "output_limit_reached", "length", false, false},
		{"missing_done", "", "missing_terminal_marker", "unknown", false, false},
		{"incomplete", "[DONE]\n\n", "incomplete_answer", "unknown", true, false},
		{"bad_json", "SECRET malformed\n\n", "malformed_stream_event", "unknown", false, false},
		{"provider_error", "{\"error\":{\"message\":\"SECRET\"}}\n\n", "upstream_stream_error", "unknown", false, false},
		{"unknown_finish", "{\"choices\":[{\"finish_reason\":\"SECRET\"}]}\n\n", "upstream_finish_reason", "unknown", false, false},
		{"bad_frame", "{\"choices\":[]}\n", "incomplete_sse_frame", "unknown", false, false},
		{"double_failure", "", "missing_terminal_marker", "unknown", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var output bytes.Buffer
			previous := slog.Default()
			slog.SetDefault(slog.New(diagnosticSink(&output)))
			t.Cleanup(func() { slog.SetDefault(previous) })
			a := testApp(t)
			a.cfg.Backend = "openai"
			a.cfg.Quick = map[string]any{"max_tokens": float64(512), "reasoning_budget_tokens": float64(128)}
			a.cfg.MaxOutput = 4096
			c := fixture()
			c.Thinking = "quick"
			if err := a.store.Save("a", c); err != nil {
				t.Fatal(err)
			}
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"SECRET\"}}]}\n\n")
				if tc.storageFails {
					dir := a.store.dir("a")
					if err := os.RemoveAll(dir); err != nil {
						t.Error(err)
					}
					if err := os.WriteFile(dir, []byte("blocked"), 0600); err != nil {
						t.Error(err)
					}
				}
				if tc.terminal != "" {
					io.WriteString(w, "data: "+tc.terminal)
				}
			}))
			defer upstream.Close()
			a.cfg.Endpoint = upstream.URL
			response := request(a, "POST", "/api/conversations/"+c.ID+"/messages", "{\"content\":\"SECRET\"}", "a")
			if response.Code != 200 || !strings.Contains(response.Body.String(), "event: error") {
				t.Fatal(response.Code, response.Body.String())
			}
			wantCode := map[string]string{
				"length": "output_limit_reached", "missing_done": "upstream_connection_failed",
				"incomplete": "upstream_protocol", "bad_json": "upstream_protocol",
				"provider_error": "upstream_stream_error", "unknown_finish": "upstream_protocol",
				"bad_frame": "upstream_connection_failed", "double_failure": "reply_save_failed",
			}[tc.name]
			if !strings.Contains(response.Body.String(), "\"code\":\""+wantCode+"\"") {
				t.Fatal("wrong client error code", response.Body.String())
			}
			if got := strings.Contains(response.Body.String(), "Die bisherige Antwort wurde gespeichert."); got == tc.storageFails {
				t.Fatal("incorrect client persistence claim", response.Body.String())
			}
			if strings.Contains(output.String(), "SECRET") || strings.Contains(output.String(), upstream.URL) {
				t.Fatal("sensitive diagnostic data leaked")
			}
			records := diagnosticRecords(t, &output)
			found := map[string]bool{}
			failures := map[string]bool{}
			summaries := 0
			for _, record := range records {
				if record["request_id"] != response.Header().Get("X-Walter-Request-ID") || record["build"] != response.Header().Get("X-Walter-Build") {
					t.Fatal("lost correlation", record)
				}
				msg := record["msg"].(string)
				switch msg {
				case "auth.completed":
					if record["authenticated"] == true {
						found[msg] = true
					}
				case "storage.completed":
					if record["operation"] == "save_submission" && record["result"] == "success" {
						found["submission"] = true
					}
					if record["operation"] == "save_reply" && record["result"] == "success" {
						found["saved"] = true
					}
				case "inference.planned":
					if record["max_tokens"] != float64(512) || record["reasoning_budget_tokens"] != float64(128) {
						t.Fatal("wrong effective budget", record)
					}
					found[msg] = true
				case "dependency.connected":
					if record["status_code"] == float64(200) {
						found[msg] = true
					}
				case "stream.terminated":
					if record["finish_reason"] != tc.finish || record["terminal_marker"] != tc.done || record["output_bytes"] != float64(6) || record["error_reason"] != tc.reason {
						t.Fatal("incorrect stream evidence", record)
					}
					if _, exists := record["observed_tokens"]; exists {
						t.Fatal("invented token count", record)
					}
					found[msg] = true
				case "operation failed":
					failures[record["operation"].(string)] = true
					if record["operation"] == "generate_reply" && record["error_reason"] != tc.reason {
						t.Fatal("wrong failure reason", record)
					}
				case "request failed":
					summaries++
					persistence := "saved"
					if tc.storageFails {
						persistence = "failed"
					}
					if record["status_code"] != float64(200) || record["outcome"] != "partial" || record["persistence"] != persistence || record["response_bytes"].(float64) <= 0 {
						t.Fatal("wrong final outcome", record)
					}
				default:
					found[msg] = true
				}
			}
			for _, key := range []string{"request routed", "auth.completed", "input.validated", "generation.admitted", "context.checked", "submission", "inference.planned", "dependency.connected", "stream.first_event", "stream.first_output", "stream.terminated", "reply.state", "render.completed", "generation.released"} {
				if !found[key] {
					t.Errorf("missing diagnostic milestone %s", key)
				}
			}
			if !failures["generate_reply"] || failures["save_reply"] != tc.storageFails || found["saved"] == tc.storageFails || summaries != 1 {
				t.Fatal("missing failure or persistence evidence", failures, found, summaries)
			}
		})
	}
}

type privateDiagnosticValue struct{}

func (privateDiagnosticValue) LogValue() slog.Value { return slog.StringValue("SECRET") }

func TestRecorderRedactsBeforeRetention(t *testing.T) {
	var output bytes.Buffer
	f := &requestRecorder{output: diagnosticSink(&output)}
	logger := slog.New(&requestHandler{recorder: f, output: f.output})
	logger.WithGroup("SECRET").With("operation", "SECRET").Debug("inference started",
		"error_kind", privateDiagnosticValue{}, "operation", "SECRET",
		slog.Group("SECRET", slog.String("operation", "save_reply")),
		slog.Group("inference", slog.String("finish_reason", "SECRET")))
	if len(f.records) != 1 {
		t.Fatal("no retained record")
	}
	entry := f.records[0]
	if err := entry.output.Handle(context.Background(), entry.record); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(output.String(), "SECRET") {
		t.Fatal("unsafe retained value or scope", output.String())
	}
}

func TestRecorderProtectsEarlyFailureAndExplicitRetention(t *testing.T) {
	var output bytes.Buffer
	f := &requestRecorder{output: diagnosticSink(&output)}
	logger := slog.New(&requestHandler{recorder: f, output: f.output})
	logger.Error("operation failed", "operation", "generate_reply")
	f.finish(context.Background())
	if output.Len() != 0 {
		t.Fatal("log level alone retained request")
	}

	f = &requestRecorder{output: diagnosticSink(&output)}
	logger = slog.New(&requestHandler{recorder: f, output: f.output})
	for range requestPrefixLimit {
		logger.Debug("request started")
	}
	f.fail("application_error")
	logger.Error("operation failed", "operation", "context_capacity", "error_reason", "invalid_capacity")
	for range 3 {
		logger.Error("operation failed", "operation", "context_capacity", "error_reason", "invalid_capacity")
	}
	for i := range requestTailLimit+10 {
		logger.Debug("stream.progress", "count", i)
	}
	logger.Error("operation failed", "operation", "generate_reply", "error_reason", "missing_terminal_marker")
	f.finish(context.Background())
	records := diagnosticRecords(t, &output)
	early, late := false, false
	last := float64(0)
	for _, record := range records {
		seq, ok := record["sequence"].(float64)
		if !ok || seq <= last {
			t.Fatal("invalid replay sequence", record)
		}
		last = seq
		early = early || record["error_reason"] == "invalid_capacity"
		late = late || record["error_reason"] == "missing_terminal_marker"
	}
	summary := records[len(records)-1]
	if !early || !late || summary["aggregated_records"] != float64(3) || summary["dropped_records"] != float64(10) {
		t.Fatal("lost failure evidence", summary)
	}
}
