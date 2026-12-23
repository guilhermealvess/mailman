package redisstream

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/guilhermealvess/mailman"
	"github.com/redis/go-redis/v9"
)

func setup(t *testing.T, opts ...Option) (*Router, *miniredis.Miniredis) {
	t.Helper()

	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() {
		_ = client.Close()
	})

	router, err := New(client, "orders", "group-1", func(ctx context.Context, event mailman.Event) error {
		return nil
	}, append(opts, WithConsumer("test-consumer"))...)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	return router, mr
}

func TestNew(t *testing.T) {
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	defer client.Close()

	handler := func(ctx context.Context, event mailman.Event) error { return nil }

	tests := []struct {
		name    string
		client  redis.UniversalClient
		stream  string
		group   string
		handler mailman.HandlerFunction
		wantErr bool
	}{
		{name: "nil client", client: nil, stream: "s", group: "g", handler: handler, wantErr: true},
		{name: "empty stream", client: client, stream: "", group: "g", handler: handler, wantErr: true},
		{name: "empty group", client: client, stream: "s", group: "", handler: handler, wantErr: true},
		{name: "nil handler", client: client, stream: "s", group: "g", handler: nil, wantErr: true},
		{name: "valid", client: client, stream: "s", group: "g", handler: handler, wantErr: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := New(tt.client, tt.stream, tt.group, tt.handler)
			if (err != nil) != tt.wantErr {
				t.Errorf("New() error = %v, wantErr = %v", err, tt.wantErr)
			}
		})
	}
}

func TestRouterDefaults(t *testing.T) {
	router, _ := setup(t)

	if router.BufferSize() != _defaultBufferSize {
		t.Errorf("BufferSize() = %d, want %d", router.BufferSize(), _defaultBufferSize)
	}
	if router.Timeout() != _defaultTimeout {
		t.Errorf("Timeout() = %v, want %v", router.Timeout(), _defaultTimeout)
	}
	if router.Handle() == nil {
		t.Error("Handle() should not be nil")
	}
}

func TestProduce(t *testing.T) {
	router, _ := setup(t, WithBatchSize(1), WithBlock(300*time.Millisecond))
	defer router.Close()

	type payload struct {
		Name string `json:"name"`
	}

	buffer := make(chan mailman.Event, 1)
	signal := make(chan struct{}, 1)

	go router.Publish(context.Background(), payload{Name: "order-1"})

	done := make(chan struct{})
	go func() {
		router.Produce(buffer, signal)
		close(done)
	}()

	select {
	case event := <-buffer:
		var got payload
		if err := event.Bind(&got); err != nil {
			t.Fatalf("Bind() error = %v", err)
		}
		if got.Name != "order-1" {
			t.Errorf("Bind() = %+v, want name %q", got, "order-1")
		}

		e, ok := event.(*Event)
		if !ok {
			t.Fatalf("event type = %T, want *Event", event)
		}
		if e.ID() == "" {
			t.Error("ID() should not be empty")
		}
		if len(e.Content()) == 0 {
			t.Error("Content() should not be empty")
		}

	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for event")
	}

	router.Close()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Produce did not exit after Close")
	}
}

func TestProduceCreateGroup(t *testing.T) {
	router, _ := setup(t)
	defer router.Close()

	buffer := make(chan mailman.Event, 1)
	signal := make(chan struct{}, 1)

	done := make(chan struct{})
	go func() {
		router.Produce(buffer, signal)
		close(done)
	}()

	router.Close()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Produce did not exit after Close")
	}

	groups, err := router.client.XInfoGroups(context.Background(), "orders").Result()
	if err != nil {
		t.Fatalf("stream group should exist: %v", err)
	}
	if len(groups) != 1 || groups[0].Name != "group-1" {
		t.Errorf("groups = %+v, want %q", groups, "group-1")
	}
}

func TestCommitAck(t *testing.T) {
	router, _ := setup(t)
	defer router.Close()

	ctx := context.Background()
	if err := router.Publish(ctx, map[string]string{"name": "order-1"}); err != nil {
		t.Fatalf("Publish() error = %v", err)
	}

	message, err := router.client.XRange(ctx, "orders", "-", "+").Result()
	if err != nil || len(message) != 1 {
		t.Fatalf("XRange() = %v, %v", message, err)
	}

	event := &Event{id: message[0].ID}
	if err := router.Commit(mailman.ProcessStatusSuccess, event); err != nil {
		t.Fatalf("Commit() error = %v", err)
	}

	pending, err := router.client.XPending(ctx, "orders", "group-1").Result()
	if err != nil {
		t.Fatalf("XPending() error = %v", err)
	}
	if pending.Count != 0 {
		t.Errorf("pending count = %d, want 0", pending.Count)
	}
}

func TestCommitUnexpectedEvent(t *testing.T) {
	router, _ := setup(t)
	defer router.Close()

	if err := router.Commit(mailman.ProcessStatusSuccess, mockEvent{}); err == nil {
		t.Error("Commit() with unexpected event should return error")
	}
}

func TestCommitFailureKeepsPending(t *testing.T) {
	router, _ := setup(t)
	defer router.Close()

	ctx := context.Background()
	if err := router.Publish(ctx, map[string]string{"name": "order-1"}); err != nil {
		t.Fatalf("Publish() error = %v", err)
	}

	res, err := router.client.XReadGroup(ctx, &redis.XReadGroupArgs{
		Group:    "group-1",
		Consumer: "test-consumer",
		Streams:  []string{"orders", ">"},
	}).Result()
	if err != nil || len(res) != 1 {
		t.Fatalf("XReadGroup() = %v, %v", res, err)
	}

	event := &Event{id: res[0].Messages[0].ID}
	if err := router.Commit(mailman.ProcessStatusFailure, event); err != nil {
		t.Fatalf("Commit() error = %v", err)
	}

	pending, err := router.client.XPending(ctx, "orders", "group-1").Result()
	if err != nil {
		t.Fatalf("XPending() error = %v", err)
	}
	if pending.Count != 1 {
		t.Errorf("pending count = %d, want 1", pending.Count)
	}
}

func TestReclaimAndDeadLetter(t *testing.T) {
	router, _ := setup(
		t,
		WithMaxRetries(1),
		WithReclaimIdle(100*time.Millisecond),
		WithReclaimInterval(100*time.Millisecond),
		WithDeadLetter("orders-dlq"),
	)

	buffer := make(chan mailman.Event, 10)
	signal := make(chan struct{}, 1)

	done := make(chan struct{})
	go func() {
		router.Produce(buffer, signal)
		close(done)
	}()
	defer router.Close()

	go router.Publish(context.Background(), map[string]string{"name": "order-1"})

	var deliveries int
	for deliveries < 2 {
		select {
		case event := <-buffer:
			_ = router.Commit(mailman.ProcessStatusFailure, event)
			deliveries++
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for deliveries, got %d", deliveries)
		}
	}

	deadline := time.Now().Add(5 * time.Second)
	for {
		messages, err := router.client.XRange(context.Background(), "orders-dlq", "-", "+").Result()
		if err != nil {
			t.Fatalf("XRange() error = %v", err)
		}
		if len(messages) == 1 {
			if messages[0].Values["stream"] != "orders" {
				t.Errorf("dead letter metadata stream = %v, want %q", messages[0].Values["stream"], "orders")
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for dead letter message")
		}
		time.Sleep(50 * time.Millisecond)
	}

	pending, err := router.client.XPending(context.Background(), "orders", "group-1").Result()
	if err != nil {
		t.Fatalf("XPending() error = %v", err)
	}
	if pending.Count != 0 {
		t.Errorf("pending count = %d, want 0", pending.Count)
	}
}

type mockEvent struct{}

func (mockEvent) Bind(dst any) error { return errors.New("not implemented") }
func (mockEvent) Content() []byte    { return nil }
