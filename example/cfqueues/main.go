package main

import (
	"context"
	"log"
	"os"
	"time"

	"github.com/guilhermealvess/mailman"
	"github.com/guilhermealvess/mailman/cfqueues"
)

type Notification struct {
	UserID  int    `json:"user_id"`
	Message string `json:"message"`
}

func main() {
	accountID := os.Getenv("CF_ACCOUNT_ID")
	queueID := os.Getenv("CF_QUEUE_ID")
	apiToken := os.Getenv("CF_API_TOKEN")
	if accountID == "" || queueID == "" || apiToken == "" {
		log.Fatal("defina CF_ACCOUNT_ID, CF_QUEUE_ID e CF_API_TOKEN (permissões queues#read e queues#write)")
	}

	router, err := cfqueues.New(
		cfqueues.DefaultHTTPClient(),
		accountID,
		queueID,
		apiToken,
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
		cfqueues.WithDeadLetter(os.Getenv("CF_DLQ_QUEUE_ID")),
	)
	if err != nil {
		log.Fatal(err)
	}
	defer router.Close()

	manager := mailman.New()
	manager.Register("notification-service", router)

	if err := router.Publish(context.Background(), Notification{
		UserID:  1,
		Message: "Bem-vindo ao Mailman!",
	}); err != nil {
		log.Printf("publish: %v", err)
	}

	manager.Run()
}
