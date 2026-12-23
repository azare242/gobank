package eventstream

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"time"

	"github.com/segmentio/kafka-go"
	"gorm.io/gorm"
)

const processingAttempts = 3

type consumer struct {
	reader   *kafka.Reader
	dlq      *kafka.Writer
	db       *gorm.DB
	group    string
	instance string
	effect   Effect
	stats    *metrics
}

func (c *consumer) run(ctx context.Context) {
	for ctx.Err() == nil {
		msg, err := c.reader.FetchMessage(ctx)
		if err != nil {
			if ctx.Err() == nil {
				c.stats.errors.Add(1)
				slog.Error("fetch failed", "group", c.group, "error", err)
				pause(ctx, time.Second)
			}
			continue
		}
		c.handle(ctx, msg)
	}
}

func (c *consumer) handle(ctx context.Context, msg kafka.Message) {
	log := slog.With("group", c.group, "instance", c.instance, "topic", msg.Topic,
		"partition", msg.Partition, "offset", msg.Offset)
	var event Event
	err := decode(bytes.NewReader(msg.Value), &event)
	if err == nil {
		err = event.Validate()
	}
	if err == nil && string(msg.Key) != event.AccountID {
		err = errors.New("Kafka key must equal account_id")
	}
	log = log.With("event_id", event.EventID, "transaction_id", event.TransactionID)

	attempts := 1
	if err == nil {
		for {
			var duplicate bool
			duplicate, err = c.process(ctx, event, msg)
			if err == nil {
				if duplicate {
					c.stats.duplicates.Add(1)
					log.Info("duplicate event")
				} else {
					c.stats.processed.Add(1)
					log.Info("processed event")
				}
				break
			}
			c.stats.errors.Add(1)
			log.Warn("processing attempt failed", "attempt", attempts, "error", err)
			if attempts == processingAttempts || errors.Is(err, ErrEventConflict) ||
				!pause(ctx, 200*time.Millisecond<<(attempts-1)) {
				break
			}
			attempts++
			c.stats.retries.Add(1)
		}
	} else {
		c.stats.errors.Add(1)
	}
	if err != nil {
		log.Warn("sending event to DLQ", "attempts", attempts, "error", err)
		failed := deadLetter(c.group, msg, attempts, err)
		if !c.retryUntilDone(ctx, log, "publish DLQ", func(ctx context.Context) error {
			return c.dlq.WriteMessages(ctx, failed)
		}) {
			return
		}
		c.stats.deadLetters.Add(1)
	}
	if c.retryUntilDone(ctx, log, "commit offset", func(ctx context.Context) error {
		return c.reader.CommitMessages(ctx, msg)
	}) {
		c.stats.recordCommit(msg.Partition, msg.Offset+1)
		log.Info("committed offset", "next_offset", msg.Offset+1)
	}
}

func (c *consumer) process(ctx context.Context, event Event, msg kafka.Message) (duplicate bool, err error) {
	defer func() {
		if value := recover(); value != nil {
			err = fmt.Errorf("handler panic: %v", value)
		}
	}()
	attempt, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return apply(attempt, c.db, c.group, c.instance, event, msg, c.effect)
}

func (c *consumer) retryUntilDone(ctx context.Context, log *slog.Logger, action string, run func(context.Context) error) bool {
	for ctx.Err() == nil {
		attempt, cancel := context.WithTimeout(ctx, 15*time.Second)
		err := run(attempt)
		cancel()
		if err == nil {
			return true
		}
		c.stats.errors.Add(1)
		log.Error(action, "error", err)
		pause(ctx, time.Second)
	}
	return false
}

func pause(ctx context.Context, duration time.Duration) bool {
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func deadLetter(group string, msg kafka.Message, attempts int, cause error) kafka.Message {
	failedAt := time.Now().UTC()
	envelope := map[string]any{
		"original_topic": msg.Topic, "original_partition": msg.Partition,
		"original_offset": msg.Offset, "consumer_group": group, "attempts": attempts,
		"error": cause.Error(), "failed_at": failedAt,
	}
	if json.Valid(msg.Value) {
		envelope["payload"] = json.RawMessage(msg.Value)
	} else {
		envelope["raw_payload"] = string(msg.Value)
		envelope["raw_payload_base64"] = msg.Value
	}
	value, _ := json.Marshal(envelope)
	return kafka.Message{
		Key: msg.Key, Value: value,
		Headers: []kafka.Header{
			{Key: "original_topic", Value: []byte(msg.Topic)},
			{Key: "original_partition", Value: []byte(strconv.Itoa(msg.Partition))},
			{Key: "original_offset", Value: []byte(strconv.FormatInt(msg.Offset, 10))},
			{Key: "consumer_group", Value: []byte(group)},
			{Key: "attempts", Value: []byte(strconv.Itoa(attempts))},
			{Key: "error", Value: []byte(cause.Error())},
			{Key: "failed_at", Value: []byte(failedAt.Format(time.RFC3339Nano))},
		},
	}
}
