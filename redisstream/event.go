package redisstream

import (
	"encoding/json"
	"fmt"

	"github.com/redis/go-redis/v9"
)

// Event é a implementação de mailman.Event para mensagens de Redis Streams.
type Event struct {
	id  string
	raw []byte
}

// Bind deserializa o payload da mensagem para o destino informado.
func (e *Event) Bind(dst any) error {
	if err := json.Unmarshal(e.raw, dst); err != nil {
		return fmt.Errorf("redisstream: bind event: %w", err)
	}

	return nil
}

// Content retorna o payload bruto da mensagem.
func (e *Event) Content() []byte {
	return e.raw
}

// ID retorna o identificador da mensagem na stream (formato <ms>-<seq>).
func (e *Event) ID() string {
	return e.id
}

// extractPayload extrai o conteúdo da mensagem: prioriza o campo configurado
// (payloadField); na ausência dele, usa o único campo disponível ou, como
// último recurso, serializa todos os campos da mensagem.
func extractPayload(message redis.XMessage, field string) []byte {
	if value, ok := message.Values[field]; ok {
		if raw, err := valueToBytes(value); err == nil {
			return raw
		}
	}

	if len(message.Values) == 1 {
		for _, value := range message.Values {
			if raw, err := valueToBytes(value); err == nil {
				return raw
			}
		}
	}

	raw, err := json.Marshal(message.Values)
	if err != nil {
		return nil
	}

	return raw
}

func valueToBytes(value any) ([]byte, error) {
	switch typed := value.(type) {
	case []byte:
		return typed, nil
	case string:
		return []byte(typed), nil
	default:
		return nil, fmt.Errorf("redisstream: unsupported value type %T", value)
	}
}

func marshalPayload(payload any) ([]byte, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("redisstream: marshal payload: %w", err)
	}

	return raw, nil
}
