package eventstream

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

type Event struct {
	EventID       string         `json:"event_id"`
	TransactionID string         `json:"transaction_id"`
	SchemaVersion int            `json:"schema_version"`
	Type          string         `json:"event_type"`
	AccountID     string         `json:"account_id"`
	Counterparty  string         `json:"counterparty_account_id,omitempty"`
	Amount        int64          `json:"amount"`
	Currency      string         `json:"currency"`
	Sequence      int64          `json:"sequence"`
	OccurredAt    time.Time      `json:"occurred_at"`
	Status        string         `json:"status,omitempty"`
	Metadata      map[string]any `json:"metadata,omitempty"`
}

func (e Event) Validate() error {
	if e.SchemaVersion != 1 {
		return errors.New("schema_version must be 1")
	}
	if strings.TrimSpace(e.EventID) == "" || strings.TrimSpace(e.TransactionID) == "" || strings.TrimSpace(e.AccountID) == "" {
		return errors.New("event_id, transaction_id and account_id are required")
	}
	if e.OccurredAt.IsZero() || e.Sequence < 0 || len(e.Currency) != 3 || strings.Trim(e.Currency, "ABCDEFGHIJKLMNOPQRSTUVWXYZ") != "" {
		return errors.New("valid occurred_at, sequence and currency are required")
	}
	if e.Amount < 0 || (e.Type != "status_change" && e.Amount == 0) {
		return errors.New("invalid amount")
	}
	switch e.Type {
	case "transfer_in", "transfer_out":
		if strings.TrimSpace(e.Counterparty) == "" || e.Counterparty == e.AccountID {
			return errors.New("transfer requires a distinct counterparty account")
		}
	case "status_change":
		if e.Status != "pending" && e.Status != "completed" && e.Status != "failed" {
			return errors.New("invalid status")
		}
	case "deposit", "withdrawal":
	default:
		return errors.New("unknown event_type")
	}
	return nil
}

func (e Event) payload() ([]byte, error) {
	e.OccurredAt = e.OccurredAt.UTC()
	return json.Marshal(e)
}

func payloadHash(payload []byte) string {
	hash := sha256.Sum256(payload)
	return hex.EncodeToString(hash[:])
}
