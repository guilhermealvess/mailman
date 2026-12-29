package cfqueues

import (
	"log/slog"
	"strings"
	"time"
)

// Option configura um Router criado por New.
type Option func(*Router)

// WithBaseURL define a URL base da API Cloudflare. Por padrão,
// https://api.cloudflare.com/client/v4. Útil para apontar para um fake em testes.
func WithBaseURL(baseURL string) Option {
	return func(r *Router) {
		if trimmed := strings.TrimSpace(baseURL); trimmed != "" {
			r.baseURL = trimmed
		}
	}
}

// WithBufferSize define a quantidade de workers que o manager utiliza para
// consumir mensagens desta fila (implementa Router.BufferSize).
func WithBufferSize(size int) Option {
	return func(r *Router) {
		if size > 0 {
			r.bufferSize = size
		}
	}
}

// WithBatchSize define a quantidade máxima de mensagens por chamada de pull
// (padrão 5, máximo 100 na Cloudflare).
func WithBatchSize(size int) Option {
	return func(r *Router) {
		if size > 0 {
			r.batchSize = size
		}
	}
}

// WithVisibilityTimeout define por quanto tempo uma mensagem puxada fica
// exclusivamente alugada (lease). Deve ser maior que WithTimeout para cobrir o
// processamento e a espera no buffer; o padrão é 2x o timeout de processamento.
func WithVisibilityTimeout(timeout time.Duration) Option {
	return func(r *Router) {
		if timeout > 0 {
			r.visibilityTimeout = timeout
		}
	}
}

// WithTimeout define o tempo máximo de processamento de cada mensagem.
func WithTimeout(timeout time.Duration) Option {
	return func(r *Router) {
		if timeout > 0 {
			r.timeout = timeout
		}
	}
}

// WithRequestTimeout define o deadline de cada chamada HTTP à API Cloudflare.
func WithRequestTimeout(timeout time.Duration) Option {
	return func(r *Router) {
		if timeout > 0 {
			r.requestTimeout = timeout
		}
	}
}

// WithPollInterval define o intervalo inicial de polling quando a fila está
// ociosa. O intervalo dobra a cada pull vazio até WithMaxPollInterval e é
// reiniciado ao receber mensagens.
func WithPollInterval(interval time.Duration) Option {
	return func(r *Router) {
		if interval > 0 {
			r.pollInterval = interval
		}
	}
}

// WithMaxPollInterval define o teto do backoff de polling ocioso.
func WithMaxPollInterval(interval time.Duration) Option {
	return func(r *Router) {
		if interval > 0 {
			r.maxPollInterval = interval
		}
	}
}

// WithMaxRetries define o limite de tentativas (attempts) antes de a mensagem
// ser enviada para a dead letter (com WithDeadLetter) ou confirmada e descartada.
// Deve ser menor ou igual ao max_retries configurado na fila Cloudflare.
func WithMaxRetries(retries int) Option {
	return func(r *Router) {
		if retries > 0 {
			r.maxRetries = retries
		}
	}
}

// WithRetryBackoff define o atraso base e o teto do delay_seconds exponencial
// aplicado quando uma mensagem é marcada para retry explícito.
func WithRetryBackoff(base, max time.Duration) Option {
	return func(r *Router) {
		if base > 0 && max >= base {
			r.retryBackoff = base
			r.maxRetryBackoff = max
		}
	}
}

// WithAckMaxAttempts define o número máximo de tentativas da chamada de ack
// (1 desativa o retry). O ack é idempotente na Cloudflare, então retries são
// seguros em falhas transitórias.
func WithAckMaxAttempts(attempts int) Option {
	return func(r *Router) {
		if attempts > 0 {
			r.ackMaxAttempts = attempts
		}
	}
}

// WithDeadLetter define uma fila de destino para mensagens que excederam
// WithMaxRetries. Cada entrada recebe o payload original e metadados (id,
// queue, attempts, timestamp_ms). Sem esta opção, as mensagens são apenas
// confirmadas e descartadas.
func WithDeadLetter(queueID string) Option {
	return func(r *Router) {
		if queueID != "" {
			r.deadLetter = queueID
		}
	}
}

// WithContentType define o content_type usado em Publish (json, text ou bytes).
func WithContentType(contentType string) Option {
	return func(r *Router) {
		switch contentType {
		case "json", "text", "bytes":
			r.contentType = contentType
		}
	}
}

// WithLogger define o logger usado pelo router. Por padrão, usa slog.Default().
func WithLogger(logger *slog.Logger) Option {
	return func(r *Router) {
		if logger != nil {
			r.logger = logger
		}
	}
}
