package cfqueues

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/guilhermealvess/mailman"
)

func TestNew(t *testing.T) {
	t.Parallel()

	f := newFakeCF(t)
	handler := func(ctx context.Context, event mailman.Event) error { return nil }

	tests := []struct {
		name    string
		client  *http.Client
		account string
		queue   string
		token   string
		handler mailman.HandlerFunction
		opts    []Option
		wantErr bool
	}{
		{name: "nil client", client: nil, account: "a", queue: "q", token: "t", handler: handler, wantErr: true},
		{name: "empty account", client: f.srv.Client(), account: "", queue: "q", token: "t", handler: handler, wantErr: true},
		{name: "empty queue", client: f.srv.Client(), account: "a", queue: "", token: "t", handler: handler, wantErr: true},
		{name: "empty token", client: f.srv.Client(), account: "a", queue: "q", token: "", handler: handler, wantErr: true},
		{name: "nil handler", client: f.srv.Client(), account: "a", queue: "q", token: "t", handler: nil, wantErr: true},
		{
			name:    "invalid base url",
			client:  f.srv.Client(),
			account: "a",
			queue:   "q",
			token:   "t",
			handler: handler,
			opts:    []Option{WithBaseURL("://invalid")},
			wantErr: true,
		},
		{
			name:    "visibility not greater than timeout",
			client:  f.srv.Client(),
			account: "a",
			queue:   "q",
			token:   "t",
			handler: handler,
			opts:    []Option{WithTimeout(30 * time.Second), WithVisibilityTimeout(30 * time.Second)},
			wantErr: true,
		},
		{
			name:    "max poll interval below poll interval",
			client:  f.srv.Client(),
			account: "a",
			queue:   "q",
			token:   "t",
			handler: handler,
			opts:    []Option{WithPollInterval(time.Second), WithMaxPollInterval(time.Millisecond)},
			wantErr: true,
		},
		{name: "valid", client: f.srv.Client(), account: "a", queue: "q", token: "t", handler: handler},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			_, err := New(tt.client, tt.account, tt.queue, tt.token, tt.handler, tt.opts...)
			if (err != nil) != tt.wantErr {
				t.Errorf("New() error = %v, wantErr = %v", err, tt.wantErr)
			}
		})
	}
}

func TestRouterDefaults(t *testing.T) {
	t.Parallel()

	f := newFakeCF(t)
	router := setup(t, f)

	if router.BufferSize() != _defaultBufferSize {
		t.Errorf("BufferSize() = %d, want %d", router.BufferSize(), _defaultBufferSize)
	}
	if router.Timeout() != _defaultTimeout {
		t.Errorf("Timeout() = %v, want %v", router.Timeout(), _defaultTimeout)
	}
	if router.Handle() == nil {
		t.Error("Handle() should not be nil")
	}
	if router.visibilityTimeout != 2*_defaultTimeout {
		t.Errorf("visibilityTimeout = %v, want %v", router.visibilityTimeout, 2*_defaultTimeout)
	}
}

func TestProduce(t *testing.T) {
	t.Parallel()

	f := newFakeCF(t)
	f.pullResponses = []pullResponse{
		{status: http.StatusOK, messages: []pulledMessage{fakeMessage("m1", "lease-1", `{"name":"order-1"}`, "json", 1)}},
	}
	router := setup(t, f)

	buffer := make(chan mailman.Event, 1)
	signal := make(chan struct{}, 1)
	done := runProduce(router, buffer, signal)

	select {
	case event := <-buffer:
		var got struct {
			Name string `json:"name"`
		}
		if err := event.Bind(&got); err != nil {
			t.Fatalf("Bind() error = %v", err)
		}
		if got.Name != "order-1" {
			t.Errorf("Bind() name = %q, want %q", got.Name, "order-1")
		}

		e, ok := event.(*Event)
		if !ok {
			t.Fatalf("event type = %T, want *Event", event)
		}
		if e.ID() != "m1" {
			t.Errorf("ID() = %q, want %q", e.ID(), "m1")
		}
		if e.LeaseID() != "lease-1" {
			t.Errorf("LeaseID() = %q, want %q", e.LeaseID(), "lease-1")
		}
		if e.Attempts() != 1 {
			t.Errorf("Attempts() = %d, want 1", e.Attempts())
		}
		if string(e.Content()) != `{"name":"order-1"}` {
			t.Errorf("Content() = %q, want decoded json", e.Content())
		}

	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for event")
	}

	f.mu.Lock()
	req := f.pullRequests[0]
	headers := f.reqHeaders[0]
	f.mu.Unlock()

	if req.BatchSize != _defaultBatchSize {
		t.Errorf("pull batch_size = %d, want %d", req.BatchSize, _defaultBatchSize)
	}
	if req.VisibilityTimeoutMS != (2 * _defaultTimeout).Milliseconds() {
		t.Errorf("pull visibility_timeout_ms = %d, want %d", req.VisibilityTimeoutMS, (2 * _defaultTimeout).Milliseconds())
	}
	if got := headers.Get("Authorization"); got != "Bearer test-token" {
		t.Errorf("Authorization = %q, want %q", got, "Bearer test-token")
	}
	if got := headers.Get("Content-Type"); got != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", got)
	}
	if got := headers.Get("Accept"); got != "application/json" {
		t.Errorf("Accept = %q, want application/json", got)
	}

	router.Close()
	waitDone(t, done)
}

func TestProduceBatch(t *testing.T) {
	t.Parallel()

	f := newFakeCF(t)
	f.pullResponses = []pullResponse{
		{status: http.StatusOK, messages: []pulledMessage{
			fakeMessage("m1", "lease-1", `{"n":1}`, "json", 1),
			fakeMessage("m2", "lease-2", `{"n":2}`, "json", 1),
			fakeMessage("m3", "lease-3", `{"n":3}`, "json", 1),
		}},
	}
	router := setup(t, f)

	buffer := make(chan mailman.Event, 3)
	signal := make(chan struct{}, 1)
	done := runProduce(router, buffer, signal)
	defer func() {
		router.Close()
		waitDone(t, done)
	}()

	for i := 1; i <= 3; i++ {
		select {
		case event := <-buffer:
			if got := event.(*Event).ID(); got != "m"+string(rune('0'+i)) {
				t.Errorf("event %d ID() = %q", i, got)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for event %d", i)
		}
	}
}

func TestProduceEmptyBacksOff(t *testing.T) {
	t.Parallel()

	f := newFakeCF(t)
	router := setup(t, f, WithPollInterval(20*time.Millisecond), WithMaxPollInterval(time.Second))

	buffer := make(chan mailman.Event, 1)
	signal := make(chan struct{}, 1)
	done := runProduce(router, buffer, signal)

	time.Sleep(400 * time.Millisecond)
	router.Close()
	waitDone(t, done)

	select {
	case event := <-buffer:
		t.Fatalf("unexpected event on empty queue: %v", event)
	default:
	}

	f.mu.Lock()
	times := f.pullTimes
	f.mu.Unlock()

	if len(times) < 4 {
		t.Fatalf("pull calls = %d, want >= 4", len(times))
	}
	for i := 1; i+1 < len(times) && i < 4; i++ {
		previous := times[i].Sub(times[i-1])
		current := times[i+1].Sub(times[i])
		if current <= previous {
			t.Errorf("backoff did not grow: gap %d = %v, gap %d = %v", i, previous, i+1, current)
		}
	}
}

func TestProduceRateLimited(t *testing.T) {
	t.Parallel()

	f := newFakeCF(t)
	f.pullResponses = []pullResponse{
		{status: http.StatusTooManyRequests, retryAfter: "1"},
		{status: http.StatusOK, messages: []pulledMessage{fakeMessage("m1", "lease-1", `{"n":1}`, "json", 1)}},
	}
	router := setup(t, f)

	buffer := make(chan mailman.Event, 1)
	signal := make(chan struct{}, 1)
	startedAt := time.Now()
	done := runProduce(router, buffer, signal)
	defer func() {
		router.Close()
		waitDone(t, done)
	}()

	select {
	case <-buffer:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for event after rate limit")
	}

	if elapsed := time.Since(startedAt); elapsed < 900*time.Millisecond {
		t.Errorf("Retry-After not honored: elapsed = %v, want >= ~1s", elapsed)
	}

	f.mu.Lock()
	calls := f.pullCalls
	f.mu.Unlock()
	if calls != 2 {
		t.Errorf("pull calls = %d, want 2", calls)
	}
}

func TestProduceFatalAuth(t *testing.T) {
	t.Parallel()

	f := newFakeCF(t)
	f.pullResponses = []pullResponse{{status: http.StatusUnauthorized}}
	router := setup(t, f)

	buffer := make(chan mailman.Event, 1)
	signal := make(chan struct{}, 1)
	done := runProduce(router, buffer, signal)

	select {
	case <-signal:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for fatal signal")
	}
	waitDone(t, done)

	f.mu.Lock()
	calls := f.pullCalls
	f.mu.Unlock()
	if calls != 1 {
		t.Errorf("pull calls = %d, want 1 (no retry after fatal)", calls)
	}
}

func TestProduceSinglePuller(t *testing.T) {
	t.Parallel()

	f := newFakeCF(t)
	router := setup(t, f, WithPollInterval(10*time.Millisecond), WithMaxPollInterval(10*time.Millisecond))

	buffer := make(chan mailman.Event, 100)
	signal := make(chan struct{}, 1)

	var wg sync.WaitGroup
	for range 3 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			router.Produce(buffer, signal)
		}()
	}

	time.Sleep(150 * time.Millisecond)
	router.Close()

	exited := make(chan struct{})
	go func() {
		wg.Wait()
		close(exited)
	}()
	waitDone(t, exited)

	f.mu.Lock()
	maxInFlight := f.maxInFlight
	calls := f.pullCalls
	f.mu.Unlock()

	if calls == 0 {
		t.Fatal("expected at least one pull call")
	}
	if maxInFlight != 1 {
		t.Errorf("max concurrent pulls = %d, want 1 (single puller)", maxInFlight)
	}
}

func TestCommit(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		status    mailman.ProcessStatus
		attempts  int
		wantAck   bool
		wantRetry bool
		wantDelay int
	}{
		{name: "success acks", status: mailman.ProcessStatusSuccess, attempts: 1, wantAck: true},
		{name: "ignore acks", status: mailman.ProcessStatusIgnore, attempts: 1, wantAck: true},
		{name: "failure retries", status: mailman.ProcessStatusFailure, attempts: 2, wantRetry: true, wantDelay: 2},
		{name: "panic retries", status: mailman.ProcessStatusPanic, attempts: 1, wantRetry: true, wantDelay: 1},
		{name: "timeout retries", status: mailman.ProcessStatusTimeout, attempts: 1, wantRetry: true, wantDelay: 1},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			f := newFakeCF(t)
			router := setup(t, f)
			event := newEvent(fakeMessage("m1", "lease-1", `{"n":1}`, "json", tt.attempts))

			if err := router.Commit(tt.status, event); err != nil {
				t.Fatalf("Commit() error = %v", err)
			}

			f.mu.Lock()
			acks := f.acks
			f.mu.Unlock()

			if len(acks) != 1 {
				t.Fatalf("ack calls = %d, want 1", len(acks))
			}
			if tt.wantAck {
				if len(acks[0].Acks) != 1 || acks[0].Acks[0].LeaseID != "lease-1" {
					t.Errorf("acks = %+v, want lease-1", acks[0].Acks)
				}
				if len(acks[0].Retries) != 0 {
					t.Errorf("retries = %+v, want empty", acks[0].Retries)
				}
			}
			if tt.wantRetry {
				if len(acks[0].Retries) != 1 || acks[0].Retries[0].LeaseID != "lease-1" {
					t.Fatalf("retries = %+v, want lease-1", acks[0].Retries)
				}
				if acks[0].Retries[0].DelaySeconds != tt.wantDelay {
					t.Errorf("delay_seconds = %d, want %d", acks[0].Retries[0].DelaySeconds, tt.wantDelay)
				}
				if len(acks[0].Acks) != 0 {
					t.Errorf("acks = %+v, want empty", acks[0].Acks)
				}
			}
		})
	}
}

func TestCommitExhaustedDeadLetters(t *testing.T) {
	t.Parallel()

	t.Run("with dead letter", func(t *testing.T) {
		t.Parallel()

		f := newFakeCF(t)
		router := setup(t, f, WithDeadLetter("dlq-queue"), WithMaxRetries(3))
		event := newEvent(fakeMessage("m1", "lease-1", `{"n":1}`, "json", 3))

		if err := router.Commit(mailman.ProcessStatusFailure, event); err != nil {
			t.Fatalf("Commit() error = %v", err)
		}

		f.mu.Lock()
		pushes := f.pushes
		paths := f.pushPaths
		acks := f.acks
		f.mu.Unlock()

		if len(pushes) != 1 {
			t.Fatalf("push calls = %d, want 1", len(pushes))
		}
		if paths[0] != "/accounts/account-1/queues/dlq-queue/messages" {
			t.Errorf("dead letter path = %q", paths[0])
		}
		if pushes[0].ContentType != "json" {
			t.Errorf("dead letter content_type = %q, want json", pushes[0].ContentType)
		}
		body, ok := pushes[0].Body.(map[string]any)
		if !ok {
			t.Fatalf("dead letter body type = %T, want object", pushes[0].Body)
		}
		if body["payload"] != `{"n":1}` {
			t.Errorf("dead letter payload = %v, want original body", body["payload"])
		}
		if body["id"] != "m1" || body["queue"] != "queue-1" {
			t.Errorf("dead letter metadata = %v", body)
		}
		if len(acks) != 1 || len(acks[0].Acks) != 1 {
			t.Errorf("expected original message ack after dead letter, got %+v", acks)
		}
	})

	t.Run("without dead letter drops", func(t *testing.T) {
		t.Parallel()

		f := newFakeCF(t)
		router := setup(t, f, WithMaxRetries(3))
		event := newEvent(fakeMessage("m1", "lease-1", `{"n":1}`, "json", 3))

		if err := router.Commit(mailman.ProcessStatusFailure, event); err != nil {
			t.Fatalf("Commit() error = %v", err)
		}

		f.mu.Lock()
		pushes := len(f.pushes)
		acks := len(f.acks)
		f.mu.Unlock()

		if pushes != 0 {
			t.Errorf("push calls = %d, want 0", pushes)
		}
		if acks != 1 {
			t.Errorf("ack calls = %d, want 1 (drop after max retries)", acks)
		}
	})

	t.Run("dead letter push failure keeps message", func(t *testing.T) {
		t.Parallel()

		f := newFakeCF(t)
		f.pushStatus = http.StatusInternalServerError
		router := setup(t, f, WithDeadLetter("dlq-queue"), WithMaxRetries(3))
		event := newEvent(fakeMessage("m1", "lease-1", `{"n":1}`, "json", 3))

		if err := router.Commit(mailman.ProcessStatusFailure, event); err != nil {
			t.Fatalf("Commit() error = %v, want nil (redelivery)", err)
		}

		f.mu.Lock()
		acks := len(f.acks)
		f.mu.Unlock()
		if acks != 0 {
			t.Errorf("ack calls = %d, want 0 (must not ack when dead letter fails)", acks)
		}
	})
}

func TestCommitAckErrors(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		ackStatus int
		wantErr   bool
	}{
		{name: "transient returns nil", ackStatus: http.StatusServiceUnavailable},
		{name: "rate limited returns nil", ackStatus: http.StatusTooManyRequests},
		{name: "fatal returns error", ackStatus: http.StatusUnauthorized, wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			f := newFakeCF(t)
			f.ackStatus = tt.ackStatus
			router := setup(t, f, WithAckMaxAttempts(1))
			event := newEvent(fakeMessage("m1", "lease-1", `{"n":1}`, "json", 1))

			err := router.Commit(mailman.ProcessStatusSuccess, event)
			if (err != nil) != tt.wantErr {
				t.Errorf("Commit() error = %v, wantErr = %v", err, tt.wantErr)
			}
		})
	}
}

func TestAckRetries(t *testing.T) {
	t.Parallel()

	f := newFakeCF(t)
	f.ackFailures = 2
	router := setup(t, f)
	event := newEvent(fakeMessage("m1", "lease-1", `{"n":1}`, "json", 1))

	if err := router.Commit(mailman.ProcessStatusSuccess, event); err != nil {
		t.Fatalf("Commit() error = %v", err)
	}

	f.mu.Lock()
	calls := f.ackCalls
	f.mu.Unlock()
	if calls != 3 {
		t.Errorf("ack calls = %d, want 3 (two failures then success)", calls)
	}
}

func TestCommitUnexpectedEvent(t *testing.T) {
	t.Parallel()

	f := newFakeCF(t)
	router := setup(t, f)

	if err := router.Commit(mailman.ProcessStatusSuccess, mockEvent{}); err == nil {
		t.Error("Commit() with unexpected event should return error")
	}
}

func TestPublish(t *testing.T) {
	t.Parallel()

	f := newFakeCF(t)
	router := setup(t, f)

	if err := router.Publish(context.Background(), map[string]any{"name": "order-1"}); err != nil {
		t.Fatalf("Publish() error = %v", err)
	}

	f.mu.Lock()
	pushes := f.pushes
	paths := f.pushPaths
	f.mu.Unlock()

	if len(pushes) != 1 {
		t.Fatalf("push calls = %d, want 1", len(pushes))
	}
	if paths[0] != "/accounts/account-1/queues/queue-1/messages" {
		t.Errorf("push path = %q", paths[0])
	}
	if pushes[0].ContentType != "json" {
		t.Errorf("content_type = %q, want json", pushes[0].ContentType)
	}
	body, ok := pushes[0].Body.(map[string]any)
	if !ok || body["name"] != "order-1" {
		t.Errorf("push body = %v, want name order-1", pushes[0].Body)
	}
}

func TestPublishDelayed(t *testing.T) {
	t.Parallel()

	f := newFakeCF(t)
	router := setup(t, f)

	if err := router.PublishDelayed(context.Background(), map[string]any{"n": 1}, 90*time.Second); err != nil {
		t.Fatalf("PublishDelayed() error = %v", err)
	}

	f.mu.Lock()
	pushes := f.pushes
	f.mu.Unlock()
	if len(pushes) != 1 || pushes[0].DelaySeconds != 90 {
		t.Errorf("pushes = %+v, want delay_seconds 90", pushes)
	}

	if err := router.PublishDelayed(context.Background(), map[string]any{"n": 1}, -time.Second); err == nil {
		t.Error("PublishDelayed() with negative delay should return error")
	}
}

func TestClose(t *testing.T) {
	t.Parallel()

	f := newFakeCF(t)
	router := setup(t, f)

	buffer := make(chan mailman.Event, 1)
	signal := make(chan struct{}, 1)
	done := runProduce(router, buffer, signal)

	time.Sleep(50 * time.Millisecond)
	router.Close()
	router.Close() // idempotente
	waitDone(t, done)

	select {
	case <-signal:
		t.Error("normal Close must not send the stop signal")
	default:
	}
}

type mockEvent struct{}

func (mockEvent) Bind(dst any) error { return errors.New("not implemented") }
func (mockEvent) Content() []byte    { return nil }
