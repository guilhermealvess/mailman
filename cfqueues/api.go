package cfqueues

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	_defaultBaseURL           = "https://api.cloudflare.com/client/v4"
	_maxResponseBytes   int64 = 10 << 20 // 10 MiB
	_maxErrorBodyBytes  int64 = 4 << 10  // 4 KiB
	_maxDrainBytes      int64 = 64 << 10
	_maxRetryAfter            = 30 * time.Second
	_ackRetryBackoff          = 200 * time.Millisecond
	_ackRetryMaxBackoff       = 2 * time.Second
	_maxDelaySeconds          = 24 * 60 * 60 // limite da Cloudflare para delay_seconds
)

// envelope é o formato padrão das respostas da API Cloudflare.
type envelope[T any] struct {
	Success bool            `json:"success"`
	Errors  []apiErrorEntry `json:"errors"`
	Result  T               `json:"result"`
}

type apiErrorEntry struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type pullRequest struct {
	BatchSize           int   `json:"batch_size"`
	VisibilityTimeoutMS int64 `json:"visibility_timeout_ms"`
}

type pullResult struct {
	MessageBacklogCount int64           `json:"message_backlog_count"`
	Messages            []pulledMessage `json:"messages"`
}

type pulledMessage struct {
	ID          string            `json:"id"`
	Body        string            `json:"body"`
	TimestampMS int64             `json:"timestamp_ms"`
	Attempts    int               `json:"attempts"`
	Metadata    map[string]string `json:"metadata"`
	LeaseID     string            `json:"lease_id"`
}

type ackRequest struct {
	Acks    []leaseAck   `json:"acks"`
	Retries []leaseRetry `json:"retries"`
}

type leaseAck struct {
	LeaseID string `json:"lease_id"`
}

type leaseRetry struct {
	LeaseID      string `json:"lease_id"`
	DelaySeconds int    `json:"delay_seconds,omitempty"`
}

type pushRequest struct {
	ContentType  string `json:"content_type"`
	Body         any    `json:"body"`
	DelaySeconds int    `json:"delay_seconds,omitempty"`
}

type deadLetterPayload struct {
	Payload     string `json:"payload"`
	ContentType string `json:"content_type,omitempty"`
	ID          string `json:"id"`
	Queue       string `json:"queue"`
	Attempts    int    `json:"attempts"`
	TimestampMS int64  `json:"timestamp_ms"`
}

// APIError representa uma resposta não 2xx da API Cloudflare.
// Endpoint contém apenas o path (sem token ou query), seguro para logs.
type APIError struct {
	Method     string
	Endpoint   string
	StatusCode int
	Code       int
	Message    string
	RetryAfter time.Duration
}

func (e *APIError) Error() string {
	return fmt.Sprintf(
		"cfqueues: %s %s: http %d (code %d): %s",
		e.Method,
		e.Endpoint,
		e.StatusCode,
		e.Code,
		e.Message,
	)
}

// Fatal indica erro de credencial/configuração que não se resolve com retry.
func (e *APIError) Fatal() bool {
	switch e.StatusCode {
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound:
		return true
	default:
		return false
	}
}

// retryable indica falha transitória elegível para retry (usado apenas no ack).
func (e *APIError) retryable() bool {
	return e.StatusCode == http.StatusTooManyRequests || e.StatusCode >= http.StatusInternalServerError
}

// DefaultHTTPClient retorna um *http.Client com timeouts e pooling explícitos.
// Nunca usa http.DefaultClient nem muta http.DefaultTransport. Para adicionar
// observabilidade, envolva o Transport (ex.: otelhttp.NewTransport) ou injete
// um client já instrumentado em New.
func DefaultHTTPClient() *http.Client {
	return &http.Client{
		Timeout: 30 * time.Second,
		Transport: &http.Transport{
			Proxy: http.ProxyFromEnvironment,
			DialContext: (&net.Dialer{
				Timeout:   5 * time.Second,
				KeepAlive: 30 * time.Second,
			}).DialContext,
			ForceAttemptHTTP2:     true,
			MaxIdleConns:          100,
			MaxIdleConnsPerHost:   20,
			IdleConnTimeout:       90 * time.Second,
			TLSHandshakeTimeout:   5 * time.Second,
			ResponseHeaderTimeout: 10 * time.Second,
			ExpectContinueTimeout: 1 * time.Second,
		},
	}
}

// messagesPath monta o path da API; action vazio aponta para o push de mensagens.
func messagesPath(accountID, queueID, action string) string {
	path := "/accounts/" + accountID + "/queues/" + queueID + "/messages"
	if action != "" {
		path += "/" + action
	}
	return path
}

// parseAPIError lê um trecho limitado do corpo de erro e monta a APIError.
func parseAPIError(method, endpoint string, resp *http.Response) *APIError {
	apiErr := &APIError{
		Method:     method,
		Endpoint:   endpoint,
		StatusCode: resp.StatusCode,
		RetryAfter: parseRetryAfter(resp.Header.Get("Retry-After"), time.Now()),
	}

	var env envelope[json.RawMessage]
	err := json.NewDecoder(io.LimitReader(resp.Body, _maxErrorBodyBytes)).Decode(&env)
	if err == nil && len(env.Errors) > 0 {
		apiErr.Code = env.Errors[0].Code
		apiErr.Message = env.Errors[0].Message
	}
	if apiErr.Message == "" {
		apiErr.Message = http.StatusText(resp.StatusCode)
	}
	return apiErr
}

// parseRetryAfter interpreta Retry-After em segundos ou HTTP-date.
// Retorna 0 quando ausente, inválido ou no passado; limita a 24h.
func parseRetryAfter(value string, now time.Time) time.Duration {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return 0
	}
	if secs, err := strconv.ParseInt(trimmed, 10, 64); err == nil {
		if secs <= 0 {
			return 0
		}
		return time.Duration(min(secs, _maxDelaySeconds)) * time.Second
	}
	if t, err := http.ParseTime(trimmed); err == nil {
		if d := t.Sub(now); d > 0 {
			return d
		}
	}
	return 0
}
