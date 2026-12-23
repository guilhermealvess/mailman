package mailman

import (
	"context"
	"time"
)

type Event interface {
	Bind(dst interface{}) error
	Content() []byte
}

type HandlerFunction func(context.Context, Event) error

type MiddlewareFunction func(HandlerFunction) HandlerFunction

type ProcessStatus int

const (
	ProcessStatusIgnore ProcessStatus = iota
	ProcessStatusTimeout
	ProcessStatusSuccess
	ProcessStatusFailure
	ProcessStatusPanic
)

// String retorna a representação textual do status, útil para logs e métricas.
func (s ProcessStatus) String() string {
	switch s {
	case ProcessStatusIgnore:
		return "ignore"
	case ProcessStatusTimeout:
		return "timeout"
	case ProcessStatusSuccess:
		return "success"
	case ProcessStatusFailure:
		return "failure"
	case ProcessStatusPanic:
		return "panic"
	default:
		return "unknown"
	}
}

type Router interface {
	Handle() HandlerFunction
	BufferSize() int
	Produce(buffer chan<- Event, signal chan<- struct{})
	Commit(ProcessStatus, Event) error
	Timeout() time.Duration
}
