package eventstream

import (
	"time"

	"github.com/segmentio/kafka-go"
	"gorm.io/gorm"
)

type FraudEvent struct {
	EventID       string    `gorm:"primaryKey" json:"event_id"`
	TransactionID string    `json:"transaction_id"`
	AccountID     string    `gorm:"index:fraud_account_time" json:"account_id"`
	OccurredAt    time.Time `gorm:"index:fraud_account_time" json:"occurred_at"`
	EventType     string    `json:"event_type"`
	Amount        int64     `json:"amount"`
	Currency      string    `json:"currency"`
}

type FraudAlert struct {
	EventID       string    `gorm:"primaryKey" json:"event_id"`
	Rule          string    `gorm:"primaryKey" json:"rule"`
	TransactionID string    `json:"transaction_id"`
	AccountID     string    `gorm:"index" json:"account_id"`
	Amount        int64     `json:"amount"`
	Currency      string    `json:"currency"`
	CreatedAt     time.Time `json:"created_at"`
}

func fraudEffect(threshold int64, count int, window time.Duration) Effect {
	return func(tx *gorm.DB, e Event, _ kafka.Message) error {
		row := FraudEvent{e.EventID, e.TransactionID, e.AccountID, e.OccurredAt.UTC(), e.Type, e.Amount, e.Currency}
		if err := tx.Create(&row).Error; err != nil {
			return err
		}
		if e.Type != "withdrawal" && e.Type != "transfer_out" {
			return nil
		}
		var recent int64
		if err := tx.Model(&FraudEvent{}).
			Where("account_id = ? AND occurred_at >= ? AND occurred_at <= ? AND event_type IN ?", e.AccountID, row.OccurredAt.Add(-window), row.OccurredAt, []string{"withdrawal", "transfer_out"}).
			Count(&recent).Error; err != nil {
			return err
		}
		var alerts []FraudAlert
		for _, rule := range []struct {
			name    string
			matched bool
		}{{"large_amount", e.Amount >= threshold}, {"high_velocity", recent >= int64(count)}} {
			if rule.matched {
				alerts = append(alerts, FraudAlert{EventID: e.EventID, Rule: rule.name, TransactionID: e.TransactionID, AccountID: e.AccountID, Amount: e.Amount, Currency: e.Currency})
			}
		}
		if len(alerts) == 0 {
			return nil
		}
		return tx.Create(&alerts).Error
	}
}
