package cfqueues

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/guilhermealvess/mailman"
)

// fakeCF simula a API Cloudflare Queues (pull, ack e push) para os testes.
type fakeCF struct {
	t   *testing.T
	srv *httptest.Server

	mu           sync.Mutex
	pullCalls    int
	pullRequests []pullRequest
	pullTimes    []time.Time
	ackCalls     int
	acks         []ackRequest
	pushes       []pushRequest
	pushPaths    []string
	reqHeaders   []http.Header
	inFlight     int
	maxInFlight  int

	pullResponses []pullResponse // resposta por chamada; a última se repete
	pullRawBody   string         // quando definido, responde 200 com este corpo bruto
	ackFailures   int            // quantidade de 503 iniciais no ack
	ackStatus     int
	pushStatus    int
}

type pullResponse struct {
	status     int
	retryAfter string
	messages   []pulledMessage
}

func newFakeCF(t *testing.T) *fakeCF {
	t.Helper()

	f := &fakeCF{
		t:          t,
		ackStatus:  http.StatusOK,
		pushStatus: http.StatusOK,
	}
	f.srv = httptest.NewServer(f)
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeCF) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	f.mu.Lock()
	f.reqHeaders = append(f.reqHeaders, req.Header.Clone())
	f.mu.Unlock()

	switch {
	case strings.HasSuffix(req.URL.Path, "/messages/pull"):
		f.handlePull(w, req)
	case strings.HasSuffix(req.URL.Path, "/messages/ack"):
		f.handleAck(w, req)
	case strings.HasSuffix(req.URL.Path, "/messages"):
		f.handlePush(w, req)
	default:
		http.Error(w, "not found", http.StatusNotFound)
	}
}

func (f *fakeCF) handlePull(w http.ResponseWriter, req *http.Request) {
	var body pullRequest
	if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
		f.t.Errorf("fakeCF: decode pull request: %v", err)
	}

	f.mu.Lock()
	f.inFlight++
	f.maxInFlight = max(f.maxInFlight, f.inFlight)
	call := f.pullCalls
	f.pullCalls++
	f.pullRequests = append(f.pullRequests, body)
	f.pullTimes = append(f.pullTimes, time.Now())
	responses := f.pullResponses
	rawBody := f.pullRawBody
	f.mu.Unlock()

	// Segura a resposta para tornar detectável a sobreposição de pullers.
	time.Sleep(5 * time.Millisecond)

	f.mu.Lock()
	f.inFlight--
	f.mu.Unlock()

	if rawBody != "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, rawBody)
		return
	}

	res := pullResponse{status: http.StatusOK}
	if len(responses) > 0 {
		res = responses[min(call, len(responses)-1)]
	}
	if res.retryAfter != "" {
		w.Header().Set("Retry-After", res.retryAfter)
	}
	writeJSON(f.t, w, res.status, fakeEnvelope(res.status, pullResult{Messages: res.messages}))
}

func (f *fakeCF) handleAck(w http.ResponseWriter, req *http.Request) {
	var body ackRequest
	if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
		f.t.Errorf("fakeCF: decode ack request: %v", err)
	}

	f.mu.Lock()
	call := f.ackCalls
	f.ackCalls++
	f.acks = append(f.acks, body)
	status := f.ackStatus
	if call < f.ackFailures {
		status = http.StatusServiceUnavailable
	}
	f.mu.Unlock()

	writeJSON(f.t, w, status, fakeEnvelope(status, nil))
}

func (f *fakeCF) handlePush(w http.ResponseWriter, req *http.Request) {
	var body pushRequest
	if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
		f.t.Errorf("fakeCF: decode push request: %v", err)
	}

	f.mu.Lock()
	f.pushes = append(f.pushes, body)
	f.pushPaths = append(f.pushPaths, req.URL.Path)
	status := f.pushStatus
	f.mu.Unlock()

	writeJSON(f.t, w, status, fakeEnvelope(status, nil))
}

func fakeEnvelope(status int, result any) envelope[any] {
	env := envelope[any]{
		Success: status == http.StatusOK,
		Result:  result,
	}
	if !env.Success {
		env.Errors = []apiErrorEntry{{Code: 7003, Message: "fake error"}}
	}
	return env
}

func writeJSON(t *testing.T, w http.ResponseWriter, status int, body any) {
	t.Helper()

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(body); err != nil {
		t.Errorf("fakeCF: encode response: %v", err)
	}
}

// fakeMessage monta uma mensagem como a API a entregaria, codificando o corpo
// em base64 para os content types json e bytes.
func fakeMessage(id, leaseID, body, contentType string, attempts int) pulledMessage {
	encoded := body
	if contentType == "json" || contentType == "bytes" {
		encoded = base64.StdEncoding.EncodeToString([]byte(body))
	}
	return pulledMessage{
		ID:          id,
		LeaseID:     leaseID,
		Body:        encoded,
		Attempts:    attempts,
		TimestampMS: time.Now().UnixMilli(),
		Metadata:    map[string]string{contentTypeHeader: contentType},
	}
}

// setup cria um Router apontando para o fake, com polling acelerado.
func setup(t *testing.T, f *fakeCF, opts ...Option) *Router {
	t.Helper()

	base := []Option{
		WithBaseURL(f.srv.URL),
		WithPollInterval(20 * time.Millisecond),
		WithMaxPollInterval(100 * time.Millisecond),
		WithRequestTimeout(2 * time.Second),
	}
	router, err := New(
		f.srv.Client(),
		"account-1",
		"queue-1",
		"test-token",
		func(ctx context.Context, event mailman.Event) error { return nil },
		append(base, opts...)...,
	)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	t.Cleanup(router.Close)
	return router
}

// runProduce inicia Produce em uma goroutine e retorna um canal fechado quando
// ela termina.
func runProduce(router *Router, buffer chan mailman.Event, signal chan struct{}) chan struct{} {
	done := make(chan struct{})
	go func() {
		router.Produce(buffer, signal)
		close(done)
	}()
	return done
}

func waitDone(t *testing.T, done chan struct{}) {
	t.Helper()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Produce did not exit")
	}
}
