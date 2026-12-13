package llm

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestChatJSONStandardResponse(t *testing.T) {
	const key = "test-secret-key-1234567890"
	var calls int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		if r.URL.Path != "/v1/chat/completions" {
			t.Errorf("path = %q", r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer "+key {
			t.Errorf("authorization = %q", got)
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		format, ok := body["response_format"].(map[string]any)
		if !ok || format["type"] != "json_object" {
			t.Errorf("response_format = %#v", body["response_format"])
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"model":"test-model",
			"choices":[{"message":{"content":"{\"items\":[]}"}}],
			"usage":{"prompt_tokens":11,"completion_tokens":7,"total_tokens":18}
		}`))
	}))
	defer server.Close()

	client := NewClient(server.URL+"/v1", key, 2*time.Second)
	resp, err := client.ChatJSON(context.Background(), "test-model", "system", "user", 0.2)
	if err != nil {
		t.Fatalf("ChatJSON: %v", err)
	}
	if resp.Content != `{"items":[]}` {
		t.Fatalf("Content = %q", resp.Content)
	}
	if resp.PromptTokens != 11 || resp.CompletionTokens != 7 || resp.TotalTokens != 18 {
		t.Fatalf("usage = %#v", resp)
	}
	if resp.Model != "test-model" || atomic.LoadInt32(&calls) != 1 {
		t.Fatalf("model=%q calls=%d", resp.Model, calls)
	}
}

func TestChatJSONExtractsMarkdownFence(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"` + "```json" + `\n{\"ok\":true}\n` + "```" + `"}}]}`))
	}))
	defer server.Close()

	client := NewClient(server.URL+"/v1/chat/completions", "", time.Second)
	resp, err := client.ChatJSON(context.Background(), "m", "s", "u", 0)
	if err != nil {
		t.Fatalf("ChatJSON: %v", err)
	}
	if resp.Content != `{"ok":true}` {
		t.Fatalf("Content = %q", resp.Content)
	}
}

func TestChatJSONFallsBackWhenResponseFormatRejected(t *testing.T) {
	var calls int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		call := atomic.AddInt32(&calls, 1)
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		if call == 1 {
			if _, ok := body["response_format"]; !ok {
				t.Error("first request should contain response_format")
			}
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"response_format unsupported"}`))
			return
		}
		if _, ok := body["response_format"]; ok {
			t.Error("fallback request should omit response_format")
		}
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"{\"ok\":1}"}}]}`))
	}))
	defer server.Close()

	client := NewClient(server.URL+"/v1", "", time.Second)
	resp, err := client.ChatJSON(context.Background(), "m", "s", "u", 0)
	if err != nil {
		t.Fatalf("ChatJSON: %v", err)
	}
	if resp.Content != `{"ok":1}` || atomic.LoadInt32(&calls) != 2 {
		t.Fatalf("Content=%q calls=%d", resp.Content, calls)
	}
}

func TestChatJSONRetries429(t *testing.T) {
	var calls int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&calls, 1) == 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":"slow down"}`))
			return
		}
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"{\"ok\":true}"}}]}`))
	}))
	defer server.Close()

	client := NewClient(server.URL+"/v1", "", time.Second)
	client.RetryBackoff = time.Millisecond
	resp, err := client.ChatJSON(context.Background(), "m", "s", "u", 0)
	if err != nil {
		t.Fatalf("ChatJSON: %v", err)
	}
	if resp.Content != `{"ok":true}` || atomic.LoadInt32(&calls) != 2 {
		t.Fatalf("Content=%q calls=%d", resp.Content, calls)
	}
}

func TestChatJSONRedactsAPIKeyInErrors(t *testing.T) {
	const key = "test-secret-key-redact"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":"upstream failed with key ` + key + `"}`))
	}))
	defer server.Close()

	client := NewClient(server.URL+"/v1", key, time.Second)
	client.MaxRetries = 0
	_, err := client.ChatJSON(context.Background(), "m", "s", "u", 0)
	if err == nil {
		t.Fatal("expected error")
	}
	if strings.Contains(err.Error(), key) {
		t.Fatalf("error leaked API key: %v", err)
	}
	if !strings.Contains(err.Error(), MaskSecret(key)) {
		t.Fatalf("error should contain masked key: %v", err)
	}
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != 500 {
		t.Fatalf("expected APIError 500, got %#v", err)
	}
}
