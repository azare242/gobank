package eventstream

import (
	"context"
	"errors"
	"time"

	"github.com/segmentio/kafka-go"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var ErrEventConflict = errors.New("event_id already used with a different payload")

type ProcessedEvent struct {
	ConsumerGroup    string `gorm:"primaryKey"`
	EventID          string `gorm:"primaryKey"`
	PayloadHash      string
	Topic            string
	Partition        int
	Offset           int64
	TransactionID    string
	EventType        string
	AccountID        string
	ConsumerInstance string
	ProcessedAt      time.Time
}

type Effect func(*gorm.DB, Event, kafka.Message) error

func migrate(db *gorm.DB, analytics bool) error {
	// Each group owns its effect tables. Serialize PostgreSQL migrations across replicas.
	return db.Transaction(func(tx *gorm.DB) error {
		if tx.Dialector.Name() == "postgres" {
			if err := tx.Exec("SELECT pg_advisory_xact_lock(44004)").Error; err != nil {
				return err
			}
		}
		tables := []any{&ProcessedEvent{}}
		if analytics {
			tables = append(tables, &AnalyticsAccountTotal{})
		} else {
			tables = append(tables, &FraudEvent{}, &FraudAlert{})
		}
		return tx.AutoMigrate(tables...)
	})
}

func apply(ctx context.Context, db *gorm.DB, group, instance string, e Event, m kafka.Message, effect Effect) (bool, error) {
	payload, err := e.payload()
	if err != nil {
		return false, err
	}
	record := ProcessedEvent{
		ConsumerGroup: group, EventID: e.EventID, PayloadHash: payloadHash(payload),
		Topic: m.Topic, Partition: m.Partition, Offset: m.Offset,
		TransactionID: e.TransactionID, EventType: e.Type, AccountID: e.AccountID,
		ConsumerInstance: instance, ProcessedAt: time.Now().UTC(),
	}
	duplicate := false
	err = db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		result := tx.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "consumer_group"}, {Name: "event_id"}},
			DoNothing: true,
		}).Create(&record)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 0 {
			return effect(tx, e, m)
		}
		var previous ProcessedEvent
		if err := tx.Where("consumer_group = ? AND event_id = ?", group, e.EventID).Take(&previous).Error; err != nil {
			return err
		}
		if previous.PayloadHash != record.PayloadHash {
			return ErrEventConflict
		}
		duplicate = true
		return nil
	})
	return duplicate, err
}
