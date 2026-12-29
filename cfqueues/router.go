// Package cfqueues implementa um mailman.Router consumindo mensagens de
// Cloudflare Queues via HTTP Pull, usando apenas net/http.
//
// O ciclo de vida das mensagens segue a semântica at-least-once:
//
//   - Um único loop de consumo faz short polling em /messages/pull com backoff
//     adaptativo quando a fila está ociosa (a Cloudflare não faz long polling).
//   - Em caso de sucesso (ou ProcessStatusIgnore), a mensagem é confirmada em
//     /messages/ack (acks).
//   - Em caso de falha (ProcessStatusFailure, ProcessStatusTimeout ou
//     ProcessStatusPanic), a mensagem é marcada para retry explícito (retries)
//     com delay_seconds exponencial, até o limite de WithMaxRetries.
//   - Mensagens que excedem o limite de tentativas são enviadas para uma fila
//     dead letter (se configurada com WithDeadLetter) e então confirmadas.
//
// O visibility timeout deve ser maior que o timeout de processamento: leases
// expirados são reentregues pela Cloudflare (acks tardios ainda são aceitos),
// portanto handlers devem ser idempotentes.
//
// Exemplo de uso:
//
//	router, err := cfqueues.New(
//		cfqueues.DefaultHTTPClient(),
//		accountID,
//		queueID,
//		apiToken, // permissões queues#read e queues#write
//		handler,
//	)
//	if err != nil {
//		log.Fatal(err)
//	}
//	defer router.Close()
//
//	manager := mailman.New()
//	manager.Register("order-handler", router)
//	manager.Run()
package cfqueues

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/guilhermealvess/mailman"
)

const (
	_defaultBufferSize      = 10
	_defaultBatchSize       = 5
	_defaultTimeout         = 30 * time.Second
	_defaultRequestTimeout  = 15 * time.Second
	_defaultPollInterval    = time.Second
	_defaultMaxPollInterval = 30 * time.Second
	_defaultMaxRetries      = 5
	_defaultRetryBackoff    = time.Second
	_defaultMaxRetryBackoff = 5 * time.Minute
	_defaultAckMaxAttempts  = 3
	_defaultContentType     = "json"
)

var _ mailman.Router = (*Router)(nil)

// Router é a implementação de mailman.Router para Cloudflare Queues (HTTP Pull).
type Router struct {
	handler mailman.HandlerFunction
	client  *http.Client

	baseURL   string
	accountID string
	queueID   string
	token     string

	bufferSize        int
	batchSize         int
	timeout           time.Duration
	requestTimeout    time.Duration
	visibilityTimeout time.Duration
	pollInterval      time.Duration
	maxPollInterval   time.Duration
	maxRetries        int
	retryBackoff      time.Duration
	maxRetryBackoff   time.Duration
	ackMaxAttempts    int
	deadLetter        string
	contentType       string
	logger            *slog.Logger

	closeOnce sync.Once
	pullOnce  sync.Once
	closing   chan struct{}
	stopped   chan struct{}
}

// New cria um Router para a fila informada. O client deve ser um *http.Client
// válido (use DefaultHTTPClient ou injete um client instrumentado); accountID,
// queueID e token são obrigatórios. O token precisa das permissões queues#read
// e queues#write.
func New(
	client *http.Client,
	accountID, queueID, token string,
	handler mailman.HandlerFunction,
	opts ...Option,
) (*Router, error) {
	if client == nil {
		return nil, errors.New("cfqueues: http client is required")
	}
	if accountID == "" {
		return nil, errors.New("cfqueues: account id is required")
	}
	if queueID == "" {
		return nil, errors.New("cfqueues: queue id is required")
	}
	if token == "" {
		return nil, errors.New("cfqueues: api token is required")
	}
	if handler == nil {
		return nil, errors.New("cfqueues: handler is required")
	}

	router := &Router{
		handler:         handler,
		client:          client,
		baseURL:         _defaultBaseURL,
		accountID:       accountID,
		queueID:         queueID,
		token:           token,
		bufferSize:      _defaultBufferSize,
		batchSize:       _defaultBatchSize,
		timeout:         _defaultTimeout,
		requestTimeout:  _defaultRequestTimeout,
		pollInterval:    _defaultPollInterval,
		maxPollInterval: _defaultMaxPollInterval,
		maxRetries:      _defaultMaxRetries,
		retryBackoff:    _defaultRetryBackoff,
		maxRetryBackoff: _defaultMaxRetryBackoff,
		ackMaxAttempts:  _defaultAckMaxAttempts,
		contentType:     _defaultContentType,
		logger:          slog.Default(),
		closing:         make(chan struct{}),
		stopped:         make(chan struct{}),
	}

	for _, opt := range opts {
		if opt != nil {
			opt(router)
		}
	}

	if err := router.validate(); err != nil {
		return nil, err
	}
	return router, nil
}

func (r *Router) validate() error {
	base, err := url.Parse(r.baseURL)
	if err != nil || (base.Scheme != "http" && base.Scheme != "https") || base.Host == "" {
		return fmt.Errorf("cfqueues: invalid base url %q", r.baseURL)
	}
	r.baseURL = strings.TrimSuffix(r.baseURL, "/")

	if r.visibilityTimeout == 0 {
		r.visibilityTimeout = 2 * r.timeout
	}
	if r.visibilityTimeout <= r.timeout {
		return fmt.Errorf(
			"cfqueues: visibility timeout (%s) must be greater than processing timeout (%s)",
			r.visibilityTimeout,
			r.timeout,
		)
	}
	if r.maxPollInterval < r.pollInterval {
		return fmt.Errorf(
			"cfqueues: max poll interval (%s) must not be less than poll interval (%s)",
			r.maxPollInterval,
			r.pollInterval,
		)
	}
	if r.maxRetryBackoff < r.retryBackoff {
		return fmt.Errorf(
			"cfqueues: max retry backoff (%s) must not be less than retry backoff (%s)",
			r.maxRetryBackoff,
			r.retryBackoff,
		)
	}
	return nil
}

// Handle retorna o handler registrado no router.
func (r *Router) Handle() mailman.HandlerFunction {
	return r.handler
}

// BufferSize retorna a quantidade de workers usados pelo manager para
// consumir mensagens desta fila.
func (r *Router) BufferSize() int {
	return r.bufferSize
}

// Timeout retorna o tempo máximo de processamento de cada mensagem.
func (r *Router) Timeout() time.Duration {
	return r.timeout
}

// Produce alimenta o buffer do manager com mensagens puxadas da fila.
// O manager chama Produce uma vez por worker; apenas a primeira chamada
// executa o loop de pull, as demais aguardam o encerramento. O signal de
// encerramento é enviado somente em erro fatal ou panic.
func (r *Router) Produce(buffer chan<- mailman.Event, signal chan<- struct{}) {
	isPuller := false
	r.pullOnce.Do(func() { isPuller = true })
	if !isPuller {
		select {
		case <-r.closing:
		case <-r.stopped:
		}
		return
	}

	defer close(r.stopped)
	r.produce(buffer, signal)
}

func (r *Router) produce(buffer chan<- mailman.Event, signal chan<- struct{}) {
	defer func() {
		if rec := recover(); rec != nil {
			r.logger.Error("cfqueues: produce loop panic", slog.Any("panic", rec))
			signal <- struct{}{}
		}
	}()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	go func() {
		select {
		case <-r.closing:
			cancel()
		case <-ctx.Done():
		}
	}()

	backoff := r.pollInterval
	for {
		select {
		case <-r.closing:
			return
		default:
		}

		res, err := r.pull(ctx)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			var apiErr *APIError
			if errors.As(err, &apiErr) && apiErr.Fatal() {
				r.logger.Error("cfqueues: fatal api error, stopping router",
					slog.String("endpoint", apiErr.Endpoint),
					slog.Int("status", apiErr.StatusCode),
				)
				signal <- struct{}{}
				return
			}

			r.logger.Error("cfqueues: pull failed", slog.String("error", err.Error()))
			if !r.sleep(ctx, errorDelay(err, backoff)) {
				return
			}
			backoff = min(backoff*2, r.maxPollInterval)
			continue
		}

		if len(res.Messages) == 0 {
			if !r.sleep(ctx, backoff) {
				return
			}
			backoff = min(backoff*2, r.maxPollInterval)
			continue
		}

		backoff = r.pollInterval
		for _, message := range res.Messages {
			select {
			case buffer <- newEvent(message):
			case <-r.closing:
				return
			}
		}
	}
}

// Commit confirma ou marca para retry a mensagem conforme o status do
// processamento. Erros transitórios no ack são logados e ignorados (o lease
// expira e a mensagem é reentregue); apenas erros fatais são retornados, pois
// o manager encerra todos os routers quando Commit falha.
func (r *Router) Commit(status mailman.ProcessStatus, event mailman.Event) error {
	msg, ok := event.(*Event)
	if !ok {
		return fmt.Errorf("cfqueues: unexpected event type %T", event)
	}

	ctx := context.Background()
	switch status {
	case mailman.ProcessStatusSuccess, mailman.ProcessStatusIgnore:
		return r.commitResult(ctx, ackRequest{
			Acks:    []leaseAck{{LeaseID: msg.leaseID}},
			Retries: []leaseRetry{},
		}, msg)

	case mailman.ProcessStatusFailure, mailman.ProcessStatusPanic, mailman.ProcessStatusTimeout:
		if msg.attempts >= r.maxRetries {
			if err := r.deadLetterMessage(ctx, msg); err != nil {
				// Não confirma: o lease expira e a mensagem volta para uma
				// nova tentativa de dead letter.
				r.logger.Error("cfqueues: dead letter failed",
					slog.String("message_id", msg.id),
					slog.String("error", err.Error()),
				)
				return nil
			}
			return r.commitResult(ctx, ackRequest{
				Acks:    []leaseAck{{LeaseID: msg.leaseID}},
				Retries: []leaseRetry{},
			}, msg)
		}

		return r.commitResult(ctx, ackRequest{
			Acks: []leaseAck{},
			Retries: []leaseRetry{{
				LeaseID:      msg.leaseID,
				DelaySeconds: r.retryDelay(msg.attempts),
			}},
		}, msg)
	}

	return nil
}

func (r *Router) commitResult(ctx context.Context, req ackRequest, msg *Event) error {
	err := r.ackWithRetry(ctx, req)
	if err == nil {
		return nil
	}

	var apiErr *APIError
	if errors.As(err, &apiErr) && apiErr.Fatal() {
		return err
	}

	// Transitório: o lease expira e a Cloudflare reentrega a mensagem.
	r.logger.Warn("cfqueues: commit failed, message will be redelivered",
		slog.String("message_id", msg.id),
		slog.String("error", err.Error()),
	)
	return nil
}

// Publish publica um payload na fila com o content_type configurado por
// WithContentType. Não há retry automático: a Cloudflare não deduplica pushes.
func (r *Router) Publish(ctx context.Context, payload any) error {
	return r.push(ctx, r.queueID, pushRequest{
		ContentType: r.contentType,
		Body:        payload,
	})
}

// PublishDelayed publica um payload com atraso de entrega (máximo 24h).
func (r *Router) PublishDelayed(ctx context.Context, payload any, delay time.Duration) error {
	if delay < 0 {
		return errors.New("cfqueues: delay must not be negative")
	}
	return r.push(ctx, r.queueID, pushRequest{
		ContentType:  r.contentType,
		Body:         payload,
		DelaySeconds: min(int(delay.Seconds()), _maxDelaySeconds),
	})
}

// Close encerra o loop de consumo do router. É seguro chamar mais de uma vez.
func (r *Router) Close() {
	r.closeOnce.Do(func() {
		close(r.closing)
	})
}

// request executa uma chamada JSON contra a API Cloudflare com deadline,
// autenticação, leitura limitada e drenagem do corpo para reuso de conexões.
func (r *Router) request(ctx context.Context, method, path string, reqBody, dst any) error {
	ctx, cancel := context.WithTimeout(ctx, r.requestTimeout)
	defer cancel()

	var buf bytes.Buffer
	if reqBody != nil {
		if err := json.NewEncoder(&buf).Encode(reqBody); err != nil {
			return fmt.Errorf("cfqueues: encode request body: %w", err)
		}
	}

	req, err := http.NewRequestWithContext(ctx, method, r.baseURL+path, &buf)
	if err != nil {
		return fmt.Errorf("cfqueues: build request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+r.token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	resp, err := r.client.Do(req)
	if err != nil {
		return fmt.Errorf("cfqueues: %s %s: %w", method, path, err)
	}
	defer drainAndClose(resp.Body)

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return parseAPIError(method, path, resp)
	}
	if dst == nil {
		return nil
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, _maxResponseBytes)).Decode(dst); err != nil {
		return fmt.Errorf("cfqueues: decode response: %w", err)
	}
	return nil
}

func (r *Router) pull(ctx context.Context) (*pullResult, error) {
	var env envelope[pullResult]
	err := r.request(ctx, http.MethodPost, messagesPath(r.accountID, r.queueID, "pull"), pullRequest{
		BatchSize:           r.batchSize,
		VisibilityTimeoutMS: r.visibilityTimeout.Milliseconds(),
	}, &env)
	if err != nil {
		return nil, err
	}
	return &env.Result, nil
}

// ackWithRetry confirma/reprocessa mensagens. O ack é idempotente na Cloudflare
// (lease_ids repetidos ou expirados são aceitos), então retries são seguros em
// falhas transitórias. O pull nunca é retentado: retomar após timeout vazaria
// os leases de um lote já entregue.
func (r *Router) ackWithRetry(ctx context.Context, req ackRequest) error {
	var lastErr error
	for attempt := 1; attempt <= r.ackMaxAttempts; attempt++ {
		err := r.request(ctx, http.MethodPost, messagesPath(r.accountID, r.queueID, "ack"), req, nil)
		if err == nil {
			return nil
		}
		if ctx.Err() != nil || !retryableError(err) {
			return err
		}

		lastErr = err
		if attempt == r.ackMaxAttempts {
			break
		}
		if !r.sleep(ctx, ackRetryDelay(err, attempt)) {
			return err
		}
	}
	return lastErr
}

func (r *Router) push(ctx context.Context, queueID string, req pushRequest) error {
	return r.request(ctx, http.MethodPost, messagesPath(r.accountID, queueID, ""), req, nil)
}

func (r *Router) deadLetterMessage(ctx context.Context, msg *Event) error {
	if r.deadLetter == "" {
		r.logger.Warn("cfqueues: message dropped after max retries",
			slog.String("message_id", msg.id),
			slog.Int("attempts", msg.attempts),
		)
		return nil
	}

	payload := deadLetterPayload{
		Payload:     string(msg.body),
		ContentType: msg.metadata[contentTypeHeader],
		ID:          msg.id,
		Queue:       r.queueID,
		Attempts:    msg.attempts,
		TimestampMS: msg.timestamp.UnixMilli(),
	}
	if err := r.push(ctx, r.deadLetter, pushRequest{ContentType: "json", Body: payload}); err != nil {
		return fmt.Errorf("cfqueues: publish to dead letter: %w", err)
	}

	r.logger.Warn("cfqueues: message moved to dead letter",
		slog.String("message_id", msg.id),
		slog.String("dead_letter", r.deadLetter),
		slog.Int("attempts", msg.attempts),
	)
	return nil
}

// retryDelay calcula o delay_seconds exponencial do retry explícito.
func (r *Router) retryDelay(attempts int) int {
	delay := r.retryBackoff
	for i := 1; i < attempts && delay < r.maxRetryBackoff; i++ {
		delay *= 2
	}
	return min(int(min(delay, r.maxRetryBackoff).Seconds()), _maxDelaySeconds)
}

// sleep aguarda d respeitando cancelamento e Close; retorna false se encerrado.
func (r *Router) sleep(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return false
	case <-r.closing:
		return false
	case <-timer.C:
		return true
	}
}

func drainAndClose(body io.ReadCloser) {
	_, _ = io.Copy(io.Discard, io.LimitReader(body, _maxDrainBytes))
	_ = body.Close()
}

func retryableError(err error) bool {
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return apiErr.retryable()
	}
	return !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded)
}

func retryAfterOf(err error) time.Duration {
	var apiErr *APIError
	if errors.As(err, &apiErr) && apiErr.RetryAfter > 0 {
		return min(apiErr.RetryAfter, _maxRetryAfter)
	}
	return 0
}

func errorDelay(err error, backoff time.Duration) time.Duration {
	if retryAfter := retryAfterOf(err); retryAfter > 0 {
		return retryAfter
	}
	return backoff
}

func ackRetryDelay(err error, attempt int) time.Duration {
	if retryAfter := retryAfterOf(err); retryAfter > 0 {
		return retryAfter
	}
	delay := _ackRetryBackoff
	for i := 1; i < attempt; i++ {
		delay *= 2
	}
	return min(delay, _ackRetryMaxBackoff)
}
