package eventstream

import (
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
)

type metrics struct {
	accepted    atomic.Int64
	processed   atomic.Int64
	duplicates  atomic.Int64
	retries     atomic.Int64
	errors      atomic.Int64
	deadLetters atomic.Int64

	mu      sync.Mutex
	offsets map[int]int64
}

func (m *metrics) recordCommit(partition int, offset int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.offsets == nil {
		m.offsets = make(map[int]int64)
	}
	m.offsets[partition] = offset
}

func (m *metrics) serve(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; version=0.0.4")
	fmt.Fprintf(w, "eventstream_accepted_total %d\neventstream_processed_total %d\neventstream_duplicate_total %d\neventstream_retry_total %d\neventstream_error_total %d\neventstream_dlq_total %d\n",
		m.accepted.Load(), m.processed.Load(), m.duplicates.Load(), m.retries.Load(), m.errors.Load(), m.deadLetters.Load())
	m.mu.Lock()
	defer m.mu.Unlock()
	for partition, offset := range m.offsets {
		fmt.Fprintf(w, "eventstream_last_committed_offset{partition=%q} %d\n", fmt.Sprint(partition), offset)
	}
}
