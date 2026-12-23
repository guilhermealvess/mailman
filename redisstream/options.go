package redisstream

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log/slog"
	"os"
	"time"
)

// Option configura um Router criado por New.
type Option func(*Router)

// WithBufferSize define a quantidade de workers que o manager utiliza para
// consumir mensagens desta stream (implementa Router.BufferSize).
func WithBufferSize(size int) Option {
	return func(r *Router) {
		if size > 0 {
			r.bufferSize = size
		}
	}
}

// WithBatchSize define a quantidade máxima de mensagens lidas por chamada de
// XREADGROUP.
func WithBatchSize(size int) Option {
	return func(r *Router) {
		if size > 0 {
			r.batchSize = size
		}
	}
}

// WithBlock define o tempo de bloqueio de cada chamada de XREADGROUP. Este
// mesmo intervalo é usado como backoff entre tentativas após erros de leitura.
func WithBlock(block time.Duration) Option {
	return func(r *Router) {
		if block > 0 {
			r.block = block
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

// WithMaxRetries define o limite de tentativas de processamento antes de a
// mensagem ser enviada para a dead letter stream (com WithDeadLetter) ou
// confirmada e descartada.
func WithMaxRetries(retries int) Option {
	return func(r *Router) {
		if retries > 0 {
			r.maxRetries = retries
		}
	}
}

// WithReclaimIdle define o tempo de ociosidade mínimo para que uma mensagem
// pendente no PEL seja reclamada por XAUTOCLAIM e reprocessada.
func WithReclaimIdle(idle time.Duration) Option {
	return func(r *Router) {
		if idle > 0 {
			r.reclaimIdle = idle
		}
	}
}

// WithReclaimInterval define a frequência com que o reclaimer varre o PEL em
// busca de mensagens ociosas e mensagens que excederam o limite de tentativas.
func WithReclaimInterval(interval time.Duration) Option {
	return func(r *Router) {
		if interval > 0 {
			r.reclaimInterval = interval
		}
	}
}

// WithPayloadField define o campo da mensagem que carrega o payload JSON.
func WithPayloadField(field string) Option {
	return func(r *Router) {
		if field != "" {
			r.payloadField = field
		}
	}
}

// WithDeadLetter define uma stream de destino para mensagens que excederam
// WithMaxRetries. Cada entrada recebe o payload original e os metadados
// (id, stream, group e retries). Sem esta opção, as mensagens são apenas
// confirmadas e descartadas.
func WithDeadLetter(stream string) Option {
	return func(r *Router) {
		if stream != "" {
			r.deadLetter = stream
		}
	}
}

// WithConsumer define o nome do consumer dentro do group. Por padrão, um nome
// único é gerado por processo (hostname + sufixo aleatório), permitindo que
// múltiplas réplicas consumam a mesma stream.
func WithConsumer(name string) Option {
	return func(r *Router) {
		if name != "" {
			r.consumer = name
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

func defaultConsumerName() string {
	host := os.Getenv("HOSTNAME")
	if host == "" {
		hostname, err := os.Hostname()
		if err == nil {
			host = hostname
		}
	}

	buf := make([]byte, 4)
	if _, err := rand.Read(buf); err != nil {
		return fmt.Sprintf("%s-%d", host, time.Now().UnixNano())
	}

	return fmt.Sprintf("%s-%s", host, hex.EncodeToString(buf))
}
