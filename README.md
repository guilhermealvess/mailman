<div align="center">
  <img src="assets/gopher_mailman.png" alt="Mailman Logo" width="250"/>
  <h1>Mailman</h1>
  <p>
    <b>Simplifique e unifique o processamento de mensagens em Go.</b>
  </p>
</div>

---

## 📝 Sobre

**Mailman** é uma biblioteca projetada para abstrair a complexidade de consumir mensagens de múltiplos sistemas (como SQS, Kafka, RabbitMQ, Pub/Sub, etc.). Ela oferece uma interface extensível, leve e idiomática, permitindo que desenvolvedores integrem múltiplos backends através de um único fluxo de consumo unificado.

Com o Mailman, você foca na **lógica de negócio** enquanto a biblioteca gerencia a orquestração, concorrência e ciclo de vida das mensagens.

## ✨ Funcionalidades

- **Interface Unificada**: API consistente para qualquer sistema de mensageria.
- **Suporte a Middlewares**: Adicione logs, métricas, tracing e tratamento de erros de forma global ou por handler.
- **Gerenciamento de Concorrência**: Controle granular de workers e tamanho de buffer por consumidor.
- **Contexto Rico**: Acesso a metadados da execução (Handler Name, PID, Timestamp) diretamente no `context.Context`.
- **Extensibilidade**: Interface `Router` simples para adicionar suporte a novos backends.

## 🚀 Instalação

Adicione o Mailman ao seu projeto Go:

```bash
go get github.com/guilhermealvess/mailman
```

## 💡 Exemplo de Uso

Abaixo está um exemplo básico utilizando o `generic.Router` para processamento em memória, ilustrando a simplicidade da API:

```go
package main

import (
	"context"
	"fmt"
	"time"

	"github.com/guilhermealvess/mailman"
	"github.com/guilhermealvess/mailman/generic"
)

type Notification struct {
	UserID  int    `json:"user_id"`
	Message string `json:"message"`
}

func main() {
	// 1. Inicialize o Manager
	manager := mailman.New()

	// 2. Adicione Middlewares globais (opcional)
	manager.Use(func(next mailman.HandlerFunction) mailman.HandlerFunction {
		return func(ctx context.Context, event mailman.Event) error {
			fmt.Println("[Log] Iniciando processamento...")
			return next(ctx, event)
		}
	})

	// 3. Crie um Router (Consumer)
	// O generic.NewGenericRouter é útil para testes ou canais em memória
	handler := func(ctx context.Context, event mailman.Event) error {
		var notif Notification
		if err := event.Bind(&notif); err != nil {
			return err
		}
		fmt.Printf("Enviando notificação para User %d: %s\n", notif.UserID, notif.Message)
		return nil
	}
	
	router, channel := generic.NewGenericRouter[Notification](handler)

	// 4. Registre o Router no Manager
	manager.Register("notification-service", router)

	// Simulação de produção de mensagens
	go func() {
		for {
			channel <- Notification{UserID: 1, Message: "Bem-vindo ao Mailman!"}
			time.Sleep(2 * time.Second)
		}
	}()

	// 5. Inicie o Manager (bloqueante)
	fmt.Println("Mailman rodando...")
	manager.Run()
}
```

## 🔄 Adaptador Redis Streams

O pacote `redisstream` implementa um `Router` consumindo mensagens de Redis Streams através de **consumer groups**, com semântica **at-least-once**:

- Mensagens são lidas com `XREADGROUP` (`>`) e distribuídas entre os workers do manager;
- Em sucesso (`ProcessStatusSuccess` ou `ProcessStatusIgnore`), a mensagem é confirmada com `XACK`;
- Em falha (`ProcessStatusFailure`, `ProcessStatusTimeout` ou `ProcessStatusPanic`), a mensagem permanece pendente no PEL e um reclaimer interno a reprocessa via `XAUTOCLAIM` após o tempo de ociosidade configurado;
- Mensagens que excedem o limite de tentativas vão para a **dead letter stream** (opcional) e são confirmadas;
- O consumer group é criado automaticamente no `New` (`XGROUP CREATE MKSTREAM`), e o nome do consumer é único por processo, permitindo múltiplas réplicas consumindo a mesma stream.

```go
package main

import (
	"context"
	"log"
	"time"

	"github.com/guilhermealvess/mailman"
	"github.com/guilhermealvess/mailman/redisstream"
	"github.com/redis/go-redis/v9"
)

type Notification struct {
	UserID  int    `json:"user_id"`
	Message string `json:"message"`
}

func main() {
	client := redis.NewClient(&redis.Options{Addr: "localhost:6379"})

	router, err := redisstream.New(
		client,
		"notifications",      // stream
		"notification-group", // consumer group
		func(ctx context.Context, event mailman.Event) error {
			var notif Notification
			if err := event.Bind(&notif); err != nil {
				return err
			}
			log.Printf("Notificação para User %d: %s", notif.UserID, notif.Message)
			return nil
		},
		redisstream.WithBufferSize(10),              // workers
		redisstream.WithMaxRetries(5),               // tentativas antes da dead letter
		redisstream.WithReclaimIdle(30*time.Second), // tempo ocioso para reprocessar
		redisstream.WithDeadLetter("notifications-dlq"), // dead letter stream
	)
	if err != nil {
		log.Fatal(err)
	}
	defer router.Close()

	manager := mailman.New()
	manager.Register("notification-service", router)

	// Publicação de mensagens na stream
	if err := router.Publish(context.Background(), Notification{
		UserID:  1, Message: "Bem-vindo ao Mailman!",
	}); err != nil {
		log.Printf("publish: %v", err)
	}

	manager.Run()
}
```

> 💡 Os payloads são armazenados em um campo da mensagem (padrão `payload`, configurável via `WithPayloadField`) serializados em JSON. O adapter inclui também o método `Publish` para produzir mensagens no mesmo formato.

## ☁️ Adaptador Cloudflare Queues

O pacote `cfqueues` implementa um `Router` consumindo mensagens de Cloudflare Queues via **HTTP Pull** (qualquer infraestrutura fora de Workers), usando apenas `net/http` — sem dependências externas:

- Um único loop faz **short polling** em `/messages/pull` com backoff adaptativo quando a fila está ociosa (a Cloudflare não faz long polling);
- Em sucesso (`ProcessStatusSuccess` ou `ProcessStatusIgnore`), a mensagem é confirmada em `/messages/ack`;
- Em falha (`ProcessStatusFailure`, `ProcessStatusTimeout` ou `ProcessStatusPanic`), a mensagem é marcada para **retry explícito** com `delay_seconds` exponencial, até `WithMaxRetries`;
- Mensagens que excedem o limite vão para uma **fila dead letter** (opcional, via `WithDeadLetter`) e são confirmadas;
- Corpos `json`/`bytes` chegam em base64 e são decodificados automaticamente pelo `Event`;
- O `ack` é retentado em falhas transitórias (é idempotente na Cloudflare); o `pull` nunca é retentado.

**Pré-requisitos:** habilite o consumidor HTTP na fila (`npx wrangler queues consumer http add $QUEUE_NAME`) e crie um API token com as permissões `queues#read` e `queues#write`.

```go
package main

import (
	"context"
	"log"
	"time"

	"github.com/guilhermealvess/mailman"
	"github.com/guilhermealvess/mailman/cfqueues"
)

type Notification struct {
	UserID  int    `json:"user_id"`
	Message string `json:"message"`
}

func main() {
	router, err := cfqueues.New(
		cfqueues.DefaultHTTPClient(), // ou injete um *http.Client instrumentado (OTel, logs)
		"account-id",
		"queue-id",
		"api-token",
		func(ctx context.Context, event mailman.Event) error {
			var notif Notification
			if err := event.Bind(&notif); err != nil {
				return err
			}
			log.Printf("Notificação para User %d: %s", notif.UserID, notif.Message)
			return nil
		},
		cfqueues.WithBufferSize(10),
		cfqueues.WithMaxRetries(5),
		cfqueues.WithVisibilityTimeout(time.Minute),
		cfqueues.WithDeadLetter("notifications-dlq"),
	)
	if err != nil {
		log.Fatal(err)
	}
	defer router.Close()

	manager := mailman.New()
	manager.Register("notification-service", router)

	if err := router.Publish(context.Background(), Notification{
		UserID: 1, Message: "Bem-vindo ao Mailman!",
	}); err != nil {
		log.Printf("publish: %v", err)
	}

	manager.Run()
}
```

> ⚠️ A semântica é **at-least-once**: o `visibility_timeout` deve ser maior que o timeout de processamento (`WithTimeout`) e handlers devem ser idempotentes — leases expirados são reentregues pela Cloudflare (acks tardios ainda são aceitos). `WithMaxRetries` deve ser ≤ `max_retries` configurado na fila, senão a Cloudflare descarta a mensagem antes do dead letter.

## 🤝 Contribuindo

Contribuições são super bem-vindas! Se você tiver uma ideia de melhoria, correção de bug ou implementação de um novo adaptador (Router), sinta-se à vontade para abrir uma **Issue** ou enviar um **Pull Request**.

## 📄 Licença

Este projeto está licenciado sob a licença MIT - veja o arquivo [LICENSE](LICENSE) para mais detalhes.
