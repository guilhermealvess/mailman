// Package redisstream implementa um mailman.Router consumindo eventos de
// Redis Streams através de consumer groups.
//
// O ciclo de vida das mensagens segue a semântica at-least-once:
//
//   - Mensagens são lidas com XREADGROUP (`>`), entregues ao buffer do
//     manager e processadas pelos workers.
//   - Em caso de sucesso (ou ProcessStatusIgnore), a mensagem é
//     confirmada com XACK.
//   - Em caso de falha (ProcessStatusFailure, ProcessStatusTimeout ou
//     ProcessStatusPanic), a mensagem permanece PENDING no PEL do grupo.
//     Um reclaimer interno utiliza XAUTOCLAIM para reprocessar mensagens
//     ociosas há mais de WithReclaimIdle, até o limite de WithMaxRetries.
//   - Mensagens que excedem o limite de tentativas são enviadas para a
//     dead letter stream (se configurada com WithDeadLetter) e então
//     confirmadas, evitando retries infinitos.
//
// Exemplo de uso:
//
//	client := redis.NewClient(&redis.Options{Addr: "localhost:6379"})
//	router, err := redisstream.New(client, "orders", "order-group", handler)
//	if err != nil {
//		log.Fatal(err)
//	}
//	defer router.Close()
//
//	manager := mailman.New()
//	manager.Register("order-handler", router)
//	manager.Run()
package redisstream

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/guilhermealvess/mailman"
	"github.com/redis/go-redis/v9"
)

const (
	_defaultBufferSize        = 10
	_defaultBatchSize         = 10
	_defaultBlock             = 5 * time.Second
	_defaultTimeout           = 30 * time.Second
	_defaultMaxRetries        = 5
	_defaultReclaimIdle       = time.Minute
	_defaultReclaimInterval   = 30 * time.Second
	_defaultPayloadField      = "payload"
	_defaultDeadLetterRetries = 10
)

var _ mailman.Router = (*Router)(nil)

// Router é a implementação de mailman.Router para Redis Streams.
type Router struct {
	handler mailman.HandlerFunction
	client  redis.UniversalClient

	stream          string
	group           string
	consumer        string
	payloadField    string
	deadLetter      string
	bufferSize      int
	batchSize       int
	block           time.Duration
	timeout         time.Duration
	maxRetries      int
	reclaimIdle     time.Duration
	reclaimInterval time.Duration
	logger          *slog.Logger

	closeOnce sync.Once
	startOnce sync.Once
	closing   chan struct{}
}

// New cria um Router para a stream e consumer group informados.
// O group é criado automaticamente (XGROUP CREATE MKSTREAM) se ainda não existir.
func New(client redis.UniversalClient, stream, group string, handler mailman.HandlerFunction, opts ...Option) (*Router, error) {
	if client == nil {
		return nil, errors.New("redisstream: redis client is required")
	}
	if stream == "" {
		return nil, errors.New("redisstream: stream is required")
	}
	if group == "" {
		return nil, errors.New("redisstream: group is required")
	}
	if handler == nil {
		return nil, errors.New("redisstream: handler is required")
	}

	router := &Router{
		handler:         handler,
		client:          client,
		stream:          stream,
		group:           group,
		consumer:        defaultConsumerName(),
		payloadField:    _defaultPayloadField,
		bufferSize:      _defaultBufferSize,
		batchSize:       _defaultBatchSize,
		block:           _defaultBlock,
		timeout:         _defaultTimeout,
		maxRetries:      _defaultMaxRetries,
		reclaimIdle:     _defaultReclaimIdle,
		reclaimInterval: _defaultReclaimInterval,
		logger:          slog.Default(),
		closing:         make(chan struct{}),
	}

	for _, opt := range opts {
		opt(router)
	}

	// Best effort: cria o group logo na inicialização, para que Publish/Commit
	// funcionem antes do primeiro Produce. Se o Redis estiver indisponível,
	// o ensureGroup é executado novamente no primeiro Produce.
	router.ensureGroup()

	return router, nil
}

// Handle retorna o handler registrado no router.
func (r *Router) Handle() mailman.HandlerFunction {
	return r.handler
}

// BufferSize retorna a quantidade de workers usados pelo manager para
// consumir mensagens desta stream.
func (r *Router) BufferSize() int {
	return r.bufferSize
}

// Timeout retorna o tempo máximo de processamento de cada mensagem.
func (r *Router) Timeout() time.Duration {
	return r.timeout
}

// Produce consome mensagens da stream com XREADGROUP e as entrega ao buffer
// do manager. O loop termina apenas quando o router é fechado (Close) ou em
// caso de erro fatal, quando então envia o signal de encerramento.
func (r *Router) Produce(buffer chan<- mailman.Event, signal chan<- struct{}) {
	defer func() {
		if rec := recover(); rec != nil {
			r.logger.Error("redisstream: produce loop panic", slog.Any("panic", rec))
		}
		signal <- struct{}{}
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

	r.startOnce.Do(func() {
		r.ensureGroup()
		go r.reclaimLoop(buffer)
	})

	for {
		select {
		case <-r.closing:
			return
		default:
		}

		res, err := r.client.XReadGroup(ctx, &redis.XReadGroupArgs{
			Group:    r.group,
			Consumer: r.consumer,
			Streams:  []string{r.stream, ">"},
			Count:    int64(r.batchSize),
			Block:    r.block,
		}).Result()

		if ctx.Err() != nil {
			return
		}

		if err != nil {
			if !errors.Is(err, redis.Nil) {
				r.logger.Error("redisstream: read group failed",
					slog.String("stream", r.stream),
					slog.String("group", r.group),
					slog.String("error", err.Error()),
				)
			}

			select {
			case <-time.After(r.block):
			case <-r.closing:
				return
			}
			continue
		}

		for _, message := range res[0].Messages {
			select {
			case buffer <- r.newEvent(message):
			case <-r.closing:
				return
			}
		}
	}
}

// Commit confirma ou deixa pendente a mensagem conforme o status do
// processamento.
func (r *Router) Commit(status mailman.ProcessStatus, event mailman.Event) error {
	msg, ok := event.(*Event)
	if !ok {
		return fmt.Errorf("redisstream: unexpected event type %T", event)
	}

	switch status {
	case mailman.ProcessStatusSuccess, mailman.ProcessStatusIgnore:
		if err := r.client.XAck(context.Background(), r.stream, r.group, msg.ID()).Err(); err != nil {
			return fmt.Errorf("redisstream: ack message %s: %w", msg.ID(), err)
		}

	case mailman.ProcessStatusTimeout, mailman.ProcessStatusFailure, mailman.ProcessStatusPanic:
		// A mensagem permanece PENDING no PEL do grupo: o reclaimer
		// será responsável por reprocessá-la ou enviá-la para a
		// dead letter stream, respeitando o limite de tentativas.
	}

	return nil
}

// Publish serializa o payload em JSON e o publica na stream (XADD),
// usando o campo configurado por WithPayloadField.
func (r *Router) Publish(ctx context.Context, payload any) error {
	raw, err := marshalPayload(payload)
	if err != nil {
		return err
	}

	if err := r.client.XAdd(ctx, &redis.XAddArgs{
		Stream: r.stream,
		Values: map[string]any{r.payloadField: string(raw)},
	}).Err(); err != nil {
		return fmt.Errorf("redisstream: publish message: %w", err)
	}

	return nil
}

// Close encerra os loops de consumo e de reprocessamento do router.
// É seguro chamar mais de uma vez.
func (r *Router) Close() {
	r.closeOnce.Do(func() {
		close(r.closing)
	})
}

func (r *Router) ensureGroup() {
	ctx, cancel := context.WithTimeout(context.Background(), r.block)
	defer cancel()

	if err := r.client.XGroupCreateMkStream(ctx, r.stream, r.group, "0").Err(); err != nil {
		// BUSYGROUP indica que o group já existe, o que é esperado.
		if strings.Contains(err.Error(), "BUSYGROUP") {
			return
		}
		r.logger.Error("redisstream: create group failed",
			slog.String("stream", r.stream),
			slog.String("group", r.group),
			slog.String("error", err.Error()),
		)
	}
}

func (r *Router) newEvent(message redis.XMessage) *Event {
	return &Event{
		id:  message.ID,
		raw: extractPayload(message, r.payloadField),
	}
}
