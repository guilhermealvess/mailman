package cfqueues

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"time"
)

// contentTypeHeader é o metadado que indica o content-type original da mensagem.
const contentTypeHeader = "CF-Content-Type"

// Event é a implementação de mailman.Event para mensagens de Cloudflare Queues.
type Event struct {
	id        string
	leaseID   string
	attempts  int
	timestamp time.Time
	metadata  map[string]string
	body      []byte
}

// Bind deserializa o payload (já decodificado) para o destino informado.
func (e *Event) Bind(dst any) error {
	if err := json.Unmarshal(e.body, dst); err != nil {
		return fmt.Errorf("cfqueues: bind event: %w", err)
	}
	return nil
}

// Content retorna o payload bruto decodificado da mensagem.
func (e *Event) Content() []byte {
	return e.body
}

// ID retorna o identificador efêmero da mensagem na fila.
func (e *Event) ID() string {
	return e.id
}

// LeaseID retorna o lease usado para confirmar ou reprocessar a mensagem.
func (e *Event) LeaseID() string {
	return e.leaseID
}

// Attempts retorna quantas vezes a mensagem já foi entregue.
func (e *Event) Attempts() int {
	return e.attempts
}

// Timestamp retorna quando a mensagem foi publicada na fila.
func (e *Event) Timestamp() time.Time {
	return e.timestamp
}

// Metadata retorna os metadados da mensagem (inclui CF-Content-Type).
func (e *Event) Metadata() map[string]string {
	return e.metadata
}

// newEvent converte a mensagem da API, decodificando o corpo conforme o
// content-type original: json e bytes chegam em base64; text é UTF-8 puro.
func newEvent(message pulledMessage) *Event {
	return &Event{
		id:        message.ID,
		leaseID:   message.LeaseID,
		attempts:  message.Attempts,
		timestamp: time.UnixMilli(message.TimestampMS),
		metadata:  message.Metadata,
		body:      decodeBody(message.Body, message.Metadata[contentTypeHeader]),
	}
}

func decodeBody(body, contentType string) []byte {
	switch contentType {
	case "json", "bytes":
		if raw, err := base64.StdEncoding.DecodeString(body); err == nil {
			return raw
		}
	}
	return []byte(body)
}
