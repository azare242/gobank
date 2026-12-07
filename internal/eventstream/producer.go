package eventstream

import (
	"context"
	"fmt"
	"net"
	"time"

	"github.com/segmentio/kafka-go"
)

func newWriter(address net.Addr, topic string, transport kafka.RoundTripper) *kafka.Writer {
	return &kafka.Writer{
		Addr: address, Topic: topic, RequiredAcks: kafka.RequireAll, Transport: transport,
		Balancer: &kafka.Hash{}, BatchTimeout: 10 * time.Millisecond,
		MaxAttempts: 12, WriteBackoffMin: 100 * time.Millisecond,
		WriteBackoffMax: time.Second, ReadTimeout: 5 * time.Second, WriteTimeout: 5 * time.Second,
	}
}

func publish(ctx context.Context, writer *kafka.Writer, events []Event) error {
	messages := make([]kafka.Message, 0, len(events))
	for i, event := range events {
		if err := event.Validate(); err != nil {
			return fmt.Errorf("event %d: %w", i, err)
		}
		payload, err := event.payload()
		if err != nil {
			return err
		}
		messages = append(messages, kafka.Message{Key: []byte(event.AccountID), Value: payload})
	}
	return writer.WriteMessages(ctx, messages...)
}
