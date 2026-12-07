package eventstream

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/azare242/gobank/internal/database"
	"github.com/segmentio/kafka-go"
)

func env(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}

func Main(role string) {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stderr, nil)))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, role); err != nil {
		slog.Error("service stopped", "role", role, "error", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, role string) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	brokers := strings.Split(env("KAFKA_BROKERS", "localhost:9092"), ",")
	for i := range brokers {
		brokers[i] = strings.TrimSpace(brokers[i])
	}
	topic := env("KAFKA_TOPIC", "bank.transactions")
	dlqTopic := env("KAFKA_DLQ_TOPIC", "bank.transactions.dlq")
	address := kafka.TCP(brokers...)
	instance := env("REPLICA_ID", env("HOSTNAME", role))
	stats := &metrics{}
	mux := http.NewServeMux()
	// Refresh partition leaders quickly enough for writes to retry after a broker exits.
	transport := &kafka.Transport{MetadataTTL: time.Second, ClientID: instance}
	defer transport.CloseIdleConnections()
	client := &kafka.Client{Addr: address, Transport: transport}
	group := ""
	checkDB := func(context.Context) error { return nil }
	topics := []string{topic}

	if role == "producer" {
		writer := newWriter(address, topic, transport)
		defer writer.Close()
		producerRoutes(mux, writer, stats)
	} else {
		group = env("KAFKA_GROUP_ID", role+"-v1")
		topics = append(topics, dlqTopic)
		db, err := database.OpenRaw(database.Config{Driver: env("DB_DRIVER", "postgres"), DSN: os.Getenv("DB_DSN")})
		if err != nil {
			return err
		}
		sqlDB, err := db.DB()
		if err != nil {
			return err
		}
		defer sqlDB.Close()
		checkDB = sqlDB.PingContext
		effect := Effect(analyticsEffect)
		if role == "fraud" {
			threshold, amountErr := strconv.ParseInt(env("FRAUD_AMOUNT_THRESHOLD", "100000"), 10, 64)
			count, countErr := strconv.Atoi(env("FRAUD_VELOCITY_COUNT", "3"))
			window, windowErr := time.ParseDuration(env("FRAUD_VELOCITY_WINDOW", "1m"))
			if amountErr != nil || countErr != nil || windowErr != nil || threshold <= 0 || count <= 0 || window <= 0 {
				return errors.New("fraud threshold, count and window must be positive")
			}
			effect = fraudEffect(threshold, count, window)
		}
		if err := migrate(db.WithContext(ctx), role == "analytics"); err != nil {
			return fmt.Errorf("migrate event store: %w", err)
		}
		reader := kafka.NewReader(kafka.ReaderConfig{
			Brokers: brokers, Topic: topic, GroupID: group, StartOffset: kafka.FirstOffset,
			CommitInterval: 0, MaxWait: time.Second,
			ErrorLogger: kafka.LoggerFunc(func(format string, args ...any) {
				slog.Warn("Kafka consumer group", "group", group, "instance", instance, "detail", fmt.Sprintf(format, args...))
			}),
		})
		dlq := newWriter(address, dlqTopic, transport)
		// Raw payloads can expand when encoded in the DLQ envelope.
		dlq.BatchBytes = 8 << 20
		c := &consumer{reader: reader, dlq: dlq, db: db, group: group, instance: instance, effect: effect, stats: stats}
		done := make(chan struct{})
		go func() {
			defer close(done)
			c.run(ctx)
		}()
		defer func() {
			cancel()
			<-done
			reader.Close()
			dlq.Close()
		}()
		queryRoutes(mux, db, role)
	}
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		respond(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("GET /metrics", stats.serve)
	mux.HandleFunc("GET /ready", func(w http.ResponseWriter, r *http.Request) {
		runtimeStatus(w, r, client, topics, checkDB, role, "", instance)
	})
	mux.HandleFunc("GET /status", func(w http.ResponseWriter, r *http.Request) {
		runtimeStatus(w, r, client, topics, checkDB, role, group, instance)
	})
	server := &http.Server{
		Addr: env("LISTEN_ADDR", ":8080"), Handler: mux, ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout: 10 * time.Second, WriteTimeout: 30 * time.Second, IdleTimeout: time.Minute,
	}
	serveErr := make(chan error, 1)
	go func() { serveErr <- server.ListenAndServe() }()
	slog.Info("service started", "role", role, "group", group, "instance", instance, "listen_addr", server.Addr)
	select {
	case err := <-serveErr:
		return err
	case <-ctx.Done():
		shutdown, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		if err := server.Shutdown(shutdown); err != nil {
			return server.Close()
		}
		return nil
	}
}

func runtimeStatus(w http.ResponseWriter, r *http.Request, client *kafka.Client, topics []string, checkDB func(context.Context) error, role, group, instance string) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	result := map[string]any{"role": role, "instance": instance, "ready": false}
	metadata, err := client.Metadata(ctx, &kafka.MetadataRequest{Topics: topics})
	if err == nil && len(metadata.Topics) != len(topics) {
		err = errors.New("Kafka topics are missing")
	}
	if err == nil {
		for _, topic := range metadata.Topics {
			if topic.Error != nil || len(topic.Partitions) == 0 {
				err = fmt.Errorf("Kafka topic %s is unavailable", topic.Name)
				break
			}
			for _, partition := range topic.Partitions {
				if partition.Error != nil || partition.Leader.Host == "" {
					err = fmt.Errorf("Kafka topic %s partition %d has no leader", topic.Name, partition.ID)
					break
				}
			}
		}
	}
	if err == nil {
		err = checkDB(ctx)
	}
	if err != nil {
		result["error"] = err.Error()
		respond(w, http.StatusServiceUnavailable, result)
		return
	}
	result["ready"] = true
	if group != "" {
		result["consumer_group"] = group
		offsets, err := consumerOffsets(ctx, client, topics[0], group, metadata)
		if err != nil {
			result["offset_error"] = err.Error()
		} else {
			result["offsets"] = offsets
		}
	}
	respond(w, http.StatusOK, result)
}

type partitionStatus struct {
	Partition int   `json:"partition"`
	Committed int64 `json:"committed_offset"`
	End       int64 `json:"end_offset"`
	Lag       int64 `json:"lag"`
}

func consumerOffsets(ctx context.Context, client *kafka.Client, topic, group string, metadata *kafka.MetadataResponse) ([]partitionStatus, error) {
	var partitions []int
	var requests []kafka.OffsetRequest
	for _, data := range metadata.Topics {
		if data.Name != topic {
			continue
		}
		for _, partition := range data.Partitions {
			partitions = append(partitions, partition.ID)
			requests = append(requests, kafka.FirstOffsetOf(partition.ID), kafka.LastOffsetOf(partition.ID))
		}
	}
	committed, err := client.OffsetFetch(ctx, &kafka.OffsetFetchRequest{GroupID: group, Topics: map[string][]int{topic: partitions}})
	if err != nil {
		return nil, err
	}
	if committed.Error != nil {
		return nil, committed.Error
	}
	bounds, err := client.ListOffsets(ctx, &kafka.ListOffsetsRequest{Topics: map[string][]kafka.OffsetRequest{topic: requests}})
	if err != nil {
		return nil, err
	}
	byPartition := make(map[int]int64, len(partitions))
	for _, partition := range committed.Topics[topic] {
		if partition.Error != nil {
			return nil, partition.Error
		}
		byPartition[partition.Partition] = partition.CommittedOffset
	}
	result := make([]partitionStatus, 0, len(partitions))
	for _, partition := range bounds.Topics[topic] {
		if partition.Error != nil {
			return nil, partition.Error
		}
		offset, ok := byPartition[partition.Partition]
		if !ok {
			offset = -1
		}
		result = append(result, partitionStatus{
			Partition: partition.Partition, Committed: offset, End: partition.LastOffset,
			Lag: max(0, partition.LastOffset-max(offset, partition.FirstOffset)),
		})
	}
	return result, nil
}
