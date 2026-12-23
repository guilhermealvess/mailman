// Package mailman fornece uma abstração leve e extensível para o consumo de
// mensagens em Go.
//
// A biblioteca desacopla a lógica de negócio do backend de mensageria através
// da interface Router: cada backend (em memória, Redis Streams, SQS, Kafka,
// etc.) implementa como produzir eventos, qual o tamanho do buffer de workers,
// qual o timeout por mensagem e como confirmar (Commit) o resultado do
// processamento.
//
// O uso típico consiste em registrar um ou mais routers em um manager, aplicar
// middlewares globais opcionais e iniciar o loop de consumo com Run:
//
//	router, err := redisstream.New(client, "orders", "order-group", handler)
//	if err != nil {
//		log.Fatal(err)
//	}
//	defer router.Close()
//
//	manager := mailman.New()
//	manager.Register("order-handler", router)
//	manager.Use(loggingMiddleware)
//	manager.Run()
//
// O manager cria BufferSize workers por router. Cada worker executa um loop de
// consumo: produz eventos para um buffer, aplica os middlewares registrados e
// executa o handler dentro de um contexto com timeout. Ao final de cada
// processamento o status (success, failure, timeout, panic ou ignore) é
// repassado ao Router.Commit, que decide confirmar, reprocessar ou descartar o
// evento.
package mailman

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"runtime/debug"
	"sync"
	"syscall"
	"time"
)

// mu garante que apenas um manager execute o loop de consumo por processo.
var mu sync.Mutex

// defaultLogger é utilizado quando nenhum logger é informado via WithLogger.
// Emite logs estruturados em JSON no stderr.
var defaultLogger = slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{}))

// Option configura um manager criado por New.
type Option func(*manager)

// WithLogger define o logger utilizado pelo manager. Quando nil, o logger
// padrão (JSON no stderr) é mantido.
func WithLogger(logger *slog.Logger) Option {
	return func(m *manager) {
		if logger != nil {
			m.logger = logger
		}
	}
}

// manager orquestra o ciclo de vida dos routers registrados, distribuindo
// eventos entre workers concorrentes e reportando o resultado de cada
// processamento ao router de origem.
type manager struct {
	routers     sync.Map
	middlewares []MiddlewareFunction
	logger      *slog.Logger
}

// New cria um manager com o logger padrão (JSON no stderr). Opções podem ser
// passadas para personalizar o comportamento, como WithLogger.
func New(opts ...Option) *manager {
	m := &manager{
		logger: defaultLogger,
	}

	for _, opt := range opts {
		opt(m)
	}

	return m
}

// Register associa um router a um nome (handler). O nome é usado nos logs e
// disponibilizado no Context entregue ao handler. Retorna o próprio manager
// para permitir encadeamento.
func (m *manager) Register(name string, router Router) *manager {
	m.routers.Store(name, router)
	m.logger.Debug("mailman: router registered", slog.String("handler", name))
	return m
}

// Use adiciona um middleware global. Os middlewares são aplicados na ordem de
// registro ao redor do handler do router. Deve ser chamado antes de Run.
func (m *manager) Use(middleware MiddlewareFunction) {
	m.middlewares = append(m.middlewares, middleware)
}

// Run inicia o consumo de todos os routers registrados e bloqueia até que
// algum router sinalize encerramento (através do canal de signal de Produce) ou
// que um Commit retorne erro.
//
// Para cada router são criados BufferSize workers. Cada worker:
//   - chama router.Produce, responsável por alimentar o buffer de eventos;
//   - executa o handler (com os middlewares aplicados) para cada evento,
//     dentro de um contexto com o timeout retornado por router.Timeout();
//   - captura panics do handler e os converte em ProcessStatusPanic;
//   - envia o resultado para router.Commit.
//
// Os sinais SIGINT e SIGTERM cancelam o contexto pai passado aos handlers,
// permitindo que o processamento em andamento seja encerrado.
//
// Run encerra o processo via os.Exit(1) caso outro manager já esteja em
// execução no mesmo processo.
func (m *manager) Run() {
	if !mu.TryLock() {
		m.logger.Error("mailman: manager is already running")
		os.Exit(1)
	}
	defer mu.Unlock()

	ch := make(chan struct{})

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	m.routers.Range(func(key, value any) bool {
		var (
			name       = key.(string)
			router     = value.(Router)
			timeout    = router.Timeout()
			bufferSize = router.BufferSize()
			buffer     = make(chan Event, bufferSize)
		)

		baseLogger := m.logger.With(
			slog.String("handler", name),
		)

		baseLogger.Info("mailman: starting router",
			slog.Int("workers", bufferSize),
			slog.Duration("timeout", timeout),
		)

		fn := router.Handle()
		for _, middleware := range m.middlewares {
			fn = middleware(fn)
		}

		for idx := range bufferSize {
			pid := fmt.Sprintf("%s-%d", name, idx)
			log := baseLogger.With(slog.String("pid", pid))

			go router.Produce(buffer, ch)

			go func() {
				for event := range buffer {
					startedAt := time.Now()

					processCtx, cancel := context.WithTimeout(ctx, timeout)
					processCtx = WithContext(processCtx, Context{
						HandlerName: name,
						PID:         pid,
						StartAt:     startedAt,
					})

					type outcome struct {
						status ProcessStatus
						err    error
						panic  any
						stack  []byte
					}

					done := make(chan outcome, 1)
					go func() {
						var result outcome
						defer func() {
							if r := recover(); r != nil {
								result.status = ProcessStatusPanic
								result.panic = r
								result.stack = debug.Stack()
							}
							done <- result
						}()

						log.DebugContext(processCtx, "mailman: processing event")

						if err := fn(processCtx, event); err != nil {
							result.status = ProcessStatusFailure
							result.err = err
							return
						}

						result.status = ProcessStatusSuccess
					}()

					var result outcome
					select {
					case <-processCtx.Done():
						result.status = ProcessStatusTimeout

					case result = <-done:
					}

					duration := time.Since(startedAt)
					attrs := []any{
						slog.String("status", result.status.String()),
						slog.Duration("duration", duration),
					}

					switch result.status {
					case ProcessStatusFailure:
						attrs = append(attrs, slog.String("error", result.err.Error()))
						log.ErrorContext(processCtx, "mailman: event processing failed", attrs...)

					case ProcessStatusTimeout:
						attrs = append(attrs, slog.Duration("timeout", timeout))
						log.WarnContext(processCtx, "mailman: event processing timed out", attrs...)

					case ProcessStatusPanic:
						attrs = append(attrs,
							slog.Any("panic", result.panic),
							slog.String("stack", string(result.stack)),
						)
						log.ErrorContext(processCtx, "mailman: event processing panicked", attrs...)

					default:
						log.InfoContext(processCtx, "mailman: event processed", attrs...)
					}

					if err := router.Commit(result.status, event); err != nil {
						log.ErrorContext(processCtx, "mailman: commit failed",
							slog.String("status", result.status.String()),
							slog.String("error", err.Error()),
						)
						ch <- struct{}{}
					}

					cancel()
				}
			}()
		}

		return true
	})

	<-ch

	m.logger.Info("mailman: manager stopped")
}
