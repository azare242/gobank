package eventstream

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/segmentio/kafka-go"
	"gorm.io/gorm"
)

func decode(reader io.Reader, value any) error {
	decoder := json.NewDecoder(reader)
	decoder.UseNumber()
	if err := decoder.Decode(value); err != nil {
		return err
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return errors.New("expected a single JSON value")
	}
	return nil
}

func respond(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(value); err != nil {
		slog.Debug("write HTTP response", "error", err)
	}
}

func fail(w http.ResponseWriter, status int, message string) {
	respond(w, status, map[string]string{"error": message})
}

type transfer struct {
	TransactionID string         `json:"transaction_id"`
	From          string         `json:"from_account_id"`
	To            string         `json:"to_account_id"`
	Amount        int64          `json:"amount"`
	Currency      string         `json:"currency"`
	FromSequence  int64          `json:"from_sequence"`
	ToSequence    int64          `json:"to_sequence"`
	OccurredAt    time.Time      `json:"occurred_at"`
	Metadata      map[string]any `json:"metadata,omitempty"`
}

func (t transfer) events() []Event {
	out := Event{
		TransactionID: t.TransactionID, SchemaVersion: 1, Type: "transfer_out",
		AccountID: t.From, Counterparty: t.To, Amount: t.Amount,
		Currency: t.Currency, Sequence: t.FromSequence, OccurredAt: t.OccurredAt, Metadata: t.Metadata,
	}
	in := out
	in.Type, in.AccountID, in.Counterparty, in.Sequence = "transfer_in", t.To, t.From, t.ToSequence
	out.EventID = uuid.NewSHA1(uuid.NameSpaceOID, []byte("gobank:transfer_out:"+t.TransactionID)).String()
	in.EventID = uuid.NewSHA1(uuid.NameSpaceOID, []byte("gobank:transfer_in:"+t.TransactionID)).String()
	return []Event{out, in}
}

func producerRoutes(mux *http.ServeMux, writer *kafka.Writer, stats *metrics) {
	post := func(parse func(io.Reader) ([]Event, error)) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			events, err := parse(http.MaxBytesReader(w, r.Body, 1<<20))
			if err != nil {
				fail(w, http.StatusBadRequest, err.Error())
				return
			}
			if len(events) == 0 || len(events) > 500 {
				fail(w, http.StatusBadRequest, "expected 1 to 500 events")
				return
			}
			ids := make([]string, len(events))
			for i := range events {
				if events[i].EventID == "" {
					events[i].EventID = uuid.NewString()
				}
				if err := events[i].Validate(); err != nil {
					fail(w, http.StatusBadRequest, err.Error())
					return
				}
				ids[i] = events[i].EventID
			}
			ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
			defer cancel()
			if err := publish(ctx, writer, events); err != nil {
				stats.errors.Add(1)
				slog.Error("publish failed", "event_ids", ids, "error", err)
				respond(w, http.StatusServiceUnavailable, map[string]any{"error": "Kafka did not acknowledge the full request", "event_ids": ids})
				return
			}
			stats.accepted.Add(int64(len(events)))
			slog.Info("published events", "event_ids", ids)
			respond(w, http.StatusAccepted, map[string]any{"event_ids": ids})
		}
	}
	mux.HandleFunc("POST /events", post(func(reader io.Reader) ([]Event, error) {
		var event Event
		err := decode(reader, &event)
		return []Event{event}, err
	}))
	mux.HandleFunc("POST /events/batch", post(func(reader io.Reader) ([]Event, error) {
		var events []Event
		err := decode(reader, &events)
		return events, err
	}))
	mux.HandleFunc("POST /transfers", post(func(reader io.Reader) ([]Event, error) {
		var request transfer
		if err := decode(reader, &request); err != nil {
			return nil, err
		}
		return request.events(), nil
	}))
}

func queryRoutes(mux *http.ServeMux, db *gorm.DB, role string) {
	query := func(load func(*gorm.DB, *http.Request) (any, error)) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
			defer cancel()
			result, err := load(db.WithContext(ctx), r)
			if err != nil {
				slog.Error("query failed", "error", err)
				fail(w, http.StatusServiceUnavailable, "database query failed")
				return
			}
			respond(w, http.StatusOK, result)
		}
	}
	if role == "analytics" {
		mux.HandleFunc("GET /analytics/accounts/{account}", query(func(db *gorm.DB, r *http.Request) (any, error) {
			rows := []AnalyticsAccountTotal{}
			err := db.Where("account_id = ?", r.PathValue("account")).Order("currency").Find(&rows).Error
			return rows, err
		}))
		mux.HandleFunc("GET /analytics/summary", query(func(db *gorm.DB, _ *http.Request) (any, error) {
			type totals struct {
				Currency     string `json:"currency"`
				EventCount   int64  `json:"event_count"`
				Deposits     int64  `json:"deposits"`
				Withdrawals  int64  `json:"withdrawals"`
				TransfersIn  int64  `json:"transfers_in"`
				TransfersOut int64  `json:"transfers_out"`
			}
			rows := []totals{}
			err := db.Model(&AnalyticsAccountTotal{}).
				Select("currency, SUM(event_count) AS event_count, SUM(deposits) AS deposits, SUM(withdrawals) AS withdrawals, SUM(transfers_in) AS transfers_in, SUM(transfers_out) AS transfers_out").
				Group("currency").Order("currency").Scan(&rows).Error
			return rows, err
		}))
	} else {
		mux.HandleFunc("GET /fraud/alerts", query(func(db *gorm.DB, r *http.Request) (any, error) {
			rows := []FraudAlert{}
			if account := r.URL.Query().Get("account"); account != "" {
				db = db.Where("account_id = ?", account)
			}
			err := db.Order("created_at DESC, event_id, rule").Limit(100).Find(&rows).Error
			return rows, err
		}))
	}
}
