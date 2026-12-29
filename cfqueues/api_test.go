package cfqueues

import (
	"context"
	"encoding/base64"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestAPIErrorFatal(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		status int
		want   bool
	}{
		{name: "unauthorized", status: http.StatusUnauthorized, want: true},
		{name: "forbidden", status: http.StatusForbidden, want: true},
		{name: "not found", status: http.StatusNotFound, want: true},
		{name: "bad request", status: http.StatusBadRequest},
		{name: "rate limited", status: http.StatusTooManyRequests},
		{name: "internal", status: http.StatusInternalServerError},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			err := &APIError{StatusCode: tt.status}
			if got := err.Fatal(); got != tt.want {
				t.Errorf("Fatal() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestAPIErrorRetryable(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		status int
		want   bool
	}{
		{name: "rate limited", status: http.StatusTooManyRequests, want: true},
		{name: "internal", status: http.StatusInternalServerError, want: true},
		{name: "bad gateway", status: http.StatusBadGateway, want: true},
		{name: "unavailable", status: http.StatusServiceUnavailable, want: true},
		{name: "gateway timeout", status: http.StatusGatewayTimeout, want: true},
		{name: "bad request", status: http.StatusBadRequest},
		{name: "unauthorized", status: http.StatusUnauthorized},
		{name: "not found", status: http.StatusNotFound},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			err := &APIError{StatusCode: tt.status}
			if got := err.retryable(); got != tt.want {
				t.Errorf("retryable() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestParseRetryAfter(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	tests := []struct {
		name  string
		value string
		want  time.Duration
	}{
		{name: "seconds", value: "5", want: 5 * time.Second},
		{name: "zero", value: "0"},
		{name: "negative", value: "-3"},
		{name: "empty", value: ""},
		{name: "invalid", value: "abc"},
		{name: "http date future", value: now.Add(10 * time.Second).Format(http.TimeFormat), want: 10 * time.Second},
		{name: "http date past", value: now.Add(-10 * time.Second).Format(http.TimeFormat)},
		{name: "huge seconds clamped", value: "999999999999999", want: 24 * time.Hour},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := parseRetryAfter(tt.value, now); got != tt.want {
				t.Errorf("parseRetryAfter(%q) = %v, want %v", tt.value, got, tt.want)
			}
		})
	}
}

func TestRetryDelay(t *testing.T) {
	t.Parallel()

	f := newFakeCF(t)

	t.Run("defaults", func(t *testing.T) {
		router := setup(t, f)
		tests := []struct {
			attempts int
			want     int
		}{
			{attempts: 1, want: 1},
			{attempts: 2, want: 2},
			{attempts: 3, want: 4},
			{attempts: 10, want: 300},
			{attempts: 100, want: 300},
		}
		for _, tt := range tests {
			if got := router.retryDelay(tt.attempts); got != tt.want {
				t.Errorf("retryDelay(%d) = %d, want %d", tt.attempts, got, tt.want)
			}
		}
	})

	t.Run("custom backoff", func(t *testing.T) {
		router := setup(t, f, WithRetryBackoff(2*time.Second, 10*time.Second))
		tests := []struct {
			attempts int
			want     int
		}{
			{attempts: 1, want: 2},
			{attempts: 3, want: 8},
			{attempts: 4, want: 10},
			{attempts: 100, want: 10},
		}
		for _, tt := range tests {
			if got := router.retryDelay(tt.attempts); got != tt.want {
				t.Errorf("retryDelay(%d) = %d, want %d", tt.attempts, got, tt.want)
			}
		}
	})
}

func TestDecodeBody(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		body        string
		contentType string
		want        string
	}{
		{
			name:        "json base64",
			body:        base64.StdEncoding.EncodeToString([]byte(`{"a":1}`)),
			contentType: "json",
			want:        `{"a":1}`,
		},
		{
			name:        "bytes base64",
			body:        base64.StdEncoding.EncodeToString([]byte("raw")),
			contentType: "bytes",
			want:        "raw",
		},
		{name: "text plain", body: "hello", contentType: "text", want: "hello"},
		{name: "missing content type", body: "hello", want: "hello"},
		{name: "invalid base64 falls back to raw", body: "not-base64!!", contentType: "json", want: "not-base64!!"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := string(decodeBody(tt.body, tt.contentType)); got != tt.want {
				t.Errorf("decodeBody() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestEventBind(t *testing.T) {
	t.Parallel()

	event := newEvent(fakeMessage("m1", "lease-1", `{"name":"order-1"}`, "json", 2))

	var got struct {
		Name string `json:"name"`
	}
	if err := event.Bind(&got); err != nil {
		t.Fatalf("Bind() error = %v", err)
	}
	if got.Name != "order-1" {
		t.Errorf("Bind() name = %q, want order-1", got.Name)
	}
	if event.Timestamp().IsZero() {
		t.Error("Timestamp() should not be zero")
	}
	if event.Metadata()[contentTypeHeader] != "json" {
		t.Errorf("Metadata() = %v", event.Metadata())
	}

	invalid := newEvent(fakeMessage("m2", "lease-2", "not json", "text", 1))
	if err := invalid.Bind(&got); err == nil {
		t.Error("Bind() with invalid json should return error")
	}
}

func TestMessagesPath(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		action string
		want   string
	}{
		{name: "pull", action: "pull", want: "/accounts/a1/queues/q1/messages/pull"},
		{name: "ack", action: "ack", want: "/accounts/a1/queues/q1/messages/ack"},
		{name: "push", action: "", want: "/accounts/a1/queues/q1/messages"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := messagesPath("a1", "q1", tt.action); got != tt.want {
				t.Errorf("messagesPath() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestDefaultHTTPClient(t *testing.T) {
	t.Parallel()

	client := DefaultHTTPClient()
	if client.Timeout != 30*time.Second {
		t.Errorf("Timeout = %v, want 30s", client.Timeout)
	}
	if client.Transport == nil {
		t.Fatal("Transport should not be nil")
	}
	if client.Transport == http.DefaultTransport {
		t.Error("Transport must not be http.DefaultTransport")
	}
}

func TestPullBodyLimited(t *testing.T) {
	t.Parallel()

	f := newFakeCF(t)
	// Resposta acima do limite de leitura (10 MiB): o decode deve falhar.
	f.pullRawBody = `{"success":true,"result":{"messages":[{"body":"` + strings.Repeat("a", 11<<20) + `"}]}}`
	router := setup(t, f)

	if _, err := router.pull(context.Background()); err == nil {
		t.Fatal("pull() with oversized body should return error")
	}
}
