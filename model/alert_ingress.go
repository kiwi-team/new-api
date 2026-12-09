package model

import (
	"context"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/QuantumNous/new-api/common"
)

// The queue retains immutable strings and timing values, including their
// backing bytes, until the writer finishes its batch.
type queuedAlert struct {
	fact  AlertObservation
	at    time.Time
	bytes int
	epoch uint64
}

type AlertQueue struct {
	mu           sync.Mutex
	entries      []queuedAlert
	count, bytes int
	drops        atomic.Uint64
}

var AlertIngress AlertQueue
var alertFilter atomic.Pointer[func(AlertObservation) bool]

func SetAlertInputFilter(filter func(AlertObservation) bool) { alertFilter.Store(&filter) }

func (q *AlertQueue) offer(fact AlertObservation, epoch uint64) {
	size := int(unsafe.Sizeof(queuedAlert{})) + len(fact.ID) + len(fact.Namespace) + len(fact.SourceID) + len(fact.Kind) + len(fact.Layer) + len(fact.ChannelName) + len(fact.ModelKey) + len(fact.Protocol) + len(fact.Outcome) + len(fact.SampleClass) + len(fact.RequestID) + len(fact.NodeID) + len(fact.ConfigVersion) + len(fact.ClientUserID) + len(fact.ClientScenario) + len(fact.ProjectName) + 16
	if !q.mu.TryLock() {
		q.drops.Add(1)
		return
	}
	defer q.mu.Unlock()
	// The switch may close while the producer is selecting its dimension.
	if q == &AlertIngress && (!common.AlertCollectionEnabled() || epoch != common.AlertCollectionGeneration()) {
		return
	}
	if q.count >= 4096 || size > 1024*1024 || q.bytes+size > 8*1024*1024 {
		q.drops.Add(1)
		return
	}
	q.entries = append(q.entries, queuedAlert{fact: fact, at: time.Now(), bytes: size, epoch: epoch})
	q.count++
	q.bytes += size
}

func (q *AlertQueue) take(now time.Time) ([]queuedAlert, int) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for len(q.entries) > 0 && now.Sub(q.entries[0].at) >= 30*time.Second {
		q.count--
		q.bytes -= q.entries[0].bytes
		q.entries[0] = queuedAlert{}
		q.entries = q.entries[1:]
		q.drops.Add(1)
	}
	count, bytes := 0, 0
	for _, item := range q.entries {
		if count == 500 || bytes+item.bytes > 1024*1024 {
			break
		}
		count++
		bytes += item.bytes
	}
	batch := append([]queuedAlert(nil), q.entries[:count]...)
	clear(q.entries[:count])
	q.entries = q.entries[count:]
	return batch, bytes
}

func (q *AlertQueue) release(count, bytes int) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.count -= count
	q.bytes -= bytes
}

func EnqueueAlertObservation(_ context.Context, fact AlertObservation) error {
	epoch := common.AlertCollectionGeneration()
	if common.AlertCollectionEnabled() {
		if filter := alertFilter.Load(); filter == nil || (*filter)(fact) {
			AlertIngress.offer(fact, epoch)
		}
	}
	return nil
}

func (q *AlertQueue) Drain(now time.Time, consume func(AlertObservation)) {
	// Limit work per tick even when producers continuously refill the queue.
	for range 9 {
		batch, bytes := q.take(now)
		if len(batch) == 0 {
			return
		}
		for i := range batch {
			if q == &AlertIngress && batch[i].epoch != common.AlertCollectionGeneration() {
				q.drops.Add(1)
				continue
			}
			consume(batch[i].fact)
		}
		q.release(len(batch), bytes)
	}
}

func (q *AlertQueue) Discard() {
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, entry := range q.entries {
		q.count--
		q.bytes -= entry.bytes
	}
	q.drops.Add(uint64(len(q.entries)))
	clear(q.entries)
	q.entries = nil
}

func (q *AlertQueue) Dropped() uint64 { return q.drops.Load() }
