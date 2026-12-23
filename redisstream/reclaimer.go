package redisstream

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/guilhermealvess/mailman"
	"github.com/redis/go-redis/v9"
)

// reclaimLoop varre periodicamente o PEL do grupo em busca de mensagens
// ociosas (para reprocessar) e mensagens que excederam o limite de tentativas
// (para enviar à dead letter stream).
func (r *Router) reclaimLoop(buffer chan<- mailman.Event) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	go func() {
		select {
		case <-r.closing:
			cancel()
		case <-ctx.Done():
		}
	}()

	ticker := time.NewTicker(r.reclaimInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return

		case <-ticker.C:
			r.deadLetterExpired(ctx)
			r.reclaimPending(ctx, buffer)
		}
	}
}

// reclaimPending reclama com XAUTOCLAIM as mensagens pendentes ociosas há
// mais de reclaimIdle e as reinsere no buffer para reprocessamento.
func (r *Router) reclaimPending(ctx context.Context, buffer chan<- mailman.Event) {
	messages, _, err := r.client.XAutoClaim(ctx, &redis.XAutoClaimArgs{
		Stream:   r.stream,
		Group:    r.group,
		Consumer: r.consumer,
		MinIdle:  r.reclaimIdle,
		Start:    "0-0",
		Count:    int64(r.batchSize),
	}).Result()
	if err != nil {
		r.logger.Error("redisstream: auto claim failed",
			slog.String("stream", r.stream),
			slog.String("group", r.group),
			slog.String("error", err.Error()),
		)
		return
	}

	for _, message := range messages {
		r.logger.Info("redisstream: message reclaimed",
			slog.String("stream", r.stream),
			slog.String("message_id", message.ID),
		)

		select {
		case buffer <- r.newEvent(message):
		case <-ctx.Done():
			return
		}
	}
}

// deadLetterExpired consulta o PEL (XPENDING) em busca de mensagens com
// RetryCount acima do limite; para cada uma, copia o payload para a dead
// letter stream (se configurada) e confirma a mensagem original.
func (r *Router) deadLetterExpired(ctx context.Context) {
	pending, err := r.client.XPendingExt(ctx, &redis.XPendingExtArgs{
		Stream: r.stream,
		Group:  r.group,
		Idle:   r.reclaimIdle,
		Start:  "-",
		End:    "+",
		Count:  int64(r.batchSize),
	}).Result()
	if err != nil {
		r.logger.Error("redisstream: pending ext failed",
			slog.String("stream", r.stream),
			slog.String("group", r.group),
			slog.String("error", err.Error()),
		)
		return
	}

	for _, item := range pending {
		if int(item.RetryCount) <= r.maxRetries {
			continue
		}

		if err := r.deadLetterMessage(ctx, item); err != nil {
			r.logger.Error("redisstream: dead letter failed",
				slog.String("stream", r.stream),
				slog.String("message_id", item.ID),
				slog.String("error", err.Error()),
			)
			continue
		}

		if err := r.client.XAck(ctx, r.stream, r.group, item.ID).Err(); err != nil {
			r.logger.Error("redisstream: ack dead letter message failed",
				slog.String("stream", r.stream),
				slog.String("message_id", item.ID),
				slog.String("error", err.Error()),
			)
		}
	}
}

// deadLetterMessage busca a mensagem original (XRange) e a publica na dead
// letter stream com metadados. Quando não há dead letter configurada, a
// mensagem é apenas confirmada e descartada.
func (r *Router) deadLetterMessage(ctx context.Context, item redis.XPendingExt) error {
	messages, err := r.client.XRange(ctx, r.stream, item.ID, item.ID).Result()
	if err != nil {
		return fmt.Errorf("redisstream: fetch message %s: %w", item.ID, err)
	}
	if len(messages) == 0 {
		return nil
	}

	if r.deadLetter == "" {
		r.logger.Warn("redisstream: message dropped after max retries",
			slog.String("stream", r.stream),
			slog.String("message_id", item.ID),
			slog.Int64("retries", item.RetryCount),
		)
		return nil
	}

	if err := r.client.XAdd(ctx, &redis.XAddArgs{
		Stream: r.deadLetter,
		Values: map[string]any{
			r.payloadField: string(extractPayload(messages[0], r.payloadField)),
			"id":           item.ID,
			"stream":       r.stream,
			"group":        r.group,
			"retries":      item.RetryCount,
		},
	}).Err(); err != nil {
		return fmt.Errorf("redisstream: publish to dead letter: %w", err)
	}

	r.logger.Warn("redisstream: message moved to dead letter",
		slog.String("stream", r.stream),
		slog.String("dead_letter", r.deadLetter),
		slog.String("message_id", item.ID),
		slog.Int64("retries", item.RetryCount),
	)

	return nil
}
