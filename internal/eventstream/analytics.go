package eventstream

import (
	"github.com/segmentio/kafka-go"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type AnalyticsAccountTotal struct {
	AccountID     string `gorm:"primaryKey" json:"account_id"`
	Currency      string `gorm:"primaryKey" json:"currency"`
	EventCount    int64  `json:"event_count"`
	Deposits      int64  `json:"deposits"`
	Withdrawals   int64  `json:"withdrawals"`
	TransfersIn   int64  `json:"transfers_in"`
	TransfersOut  int64  `json:"transfers_out"`
	LastSequence  int64  `json:"last_sequence"`
	LastPartition int    `json:"last_partition"`
	LastOffset    int64  `json:"last_offset"`
}

func analyticsEffect(tx *gorm.DB, e Event, m kafka.Message) error {
	row := AnalyticsAccountTotal{
		AccountID: e.AccountID, Currency: e.Currency, EventCount: 1,
		LastSequence: e.Sequence, LastPartition: m.Partition, LastOffset: m.Offset,
	}
	switch e.Type {
	case "deposit":
		row.Deposits = e.Amount
	case "withdrawal":
		row.Withdrawals = e.Amount
	case "transfer_in":
		row.TransfersIn = e.Amount
	case "transfer_out":
		row.TransfersOut = e.Amount
	}
	updates := map[string]any{}
	for _, column := range []string{"last_sequence", "last_partition", "last_offset"} {
		updates[column] = gorm.Expr(
			"CASE WHEN analytics_account_totals.last_partition <> excluded.last_partition OR analytics_account_totals.last_offset <= excluded.last_offset THEN excluded." +
				column + " ELSE analytics_account_totals." + column + " END",
		)
	}
	for _, column := range []string{"event_count", "deposits", "withdrawals", "transfers_in", "transfers_out"} {
		updates[column] = gorm.Expr("analytics_account_totals." + column + " + excluded." + column)
	}
	return tx.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "account_id"}, {Name: "currency"}},
		DoUpdates: clause.Assignments(updates),
	}).Create(&row).Error
}
