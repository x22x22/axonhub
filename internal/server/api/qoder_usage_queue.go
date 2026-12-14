package api

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"

	"github.com/looplj/axonhub/internal/log"
	"github.com/looplj/axonhub/internal/server/biz"
)

const (
	// qoderUsageQueueSize bounds how many chat turns may wait to be persisted.
	qoderUsageQueueSize = 512
	// qoderUsageWorkers is how many goroutines drain the queue.
	qoderUsageWorkers = 4
	// qoderUsageEnqueueTimeout is how long a caller waits for a free slot before
	// the record is dropped instead of blocking the HTTP handler forever.
	qoderUsageEnqueueTimeout = 3 * time.Second
	// qoderUsageDrainTimeout bounds the shutdown drain.
	qoderUsageDrainTimeout = 15 * time.Second
)

// qoderUsageTask is one chat turn waiting to be written.
//
// The context is detached from the request that produced it, so a client hanging
// up cannot cancel the write, and it is kept only long enough to carry the trace
// fields into the log lines.
type qoderUsageTask struct {
	ctx    context.Context
	record biz.QoderGatewayUsage
}

// qoderUsageQueue persists usage records on a fixed set of workers.
//
// One goroutine per chat turn would let a slow database turn a burst of traffic
// into an unbounded number of goroutines and connection waits; a bounded queue
// caps both and makes the backpressure visible through droppedRecords.
type qoderUsageQueue struct {
	queue   chan qoderUsageTask
	workers sync.WaitGroup
	once    sync.Once

	// enqueueTimeout is how long a caller waits for a free slot. It is a field so a
	// test can exercise the full-queue path without waiting the production budget.
	enqueueTimeout time.Duration

	droppedRecords atomic.Int64
	closed         atomic.Bool
}

func newQoderUsageQueue() *qoderUsageQueue {
	return &qoderUsageQueue{
		queue:          make(chan qoderUsageTask, qoderUsageQueueSize),
		enqueueTimeout: qoderUsageEnqueueTimeout,
	}
}

// start launches the workers exactly once. It is called lazily so a unit test that
// never records usage does not leak goroutines.
func (q *qoderUsageQueue) start(writer func(context.Context, biz.QoderGatewayUsage) error) {
	q.once.Do(func() {
		for range qoderUsageWorkers {
			q.workers.Add(1)

			go func() {
				defer q.workers.Done()

				for task := range q.queue {
					q.write(writer, task)
				}
			}()
		}
	})
}

func (q *qoderUsageQueue) write(writer func(context.Context, biz.QoderGatewayUsage) error, task qoderUsageTask) {
	defer func() {
		if r := recover(); r != nil {
			log.Error(task.ctx, "qoder gateway: panic while recording usage", zap.Any("panic", r))
		}
	}()

	if err := writer(task.ctx, task.record); err != nil {
		log.Error(task.ctx, "qoder gateway: failed to record usage",
			zap.Int("api_key_id", task.record.APIKeyID), zap.Error(err))
	}
}

// enqueue hands a record to the workers.
//
// It never blocks longer than qoderUsageEnqueueTimeout: a full queue means the
// database is slower than the traffic, and holding HTTP handlers open would make
// that visible as an outage instead of a bounded loss of usage rows.
func (q *qoderUsageQueue) enqueue(task qoderUsageTask) {
	if q.closed.Load() {
		q.droppedRecords.Add(1)
		log.Error(task.ctx, "qoder gateway: usage dropped, queue is closed",
			zap.Int("api_key_id", task.record.APIKeyID))

		return
	}

	select {
	case q.queue <- task:
		return
	default:
	}

	timer := time.NewTimer(q.enqueueTimeout)
	defer timer.Stop()

	select {
	case q.queue <- task:
	case <-timer.C:
		dropped := q.droppedRecords.Add(1)
		log.Error(task.ctx, "qoder gateway: usage dropped, queue is full",
			zap.Int("api_key_id", task.record.APIKeyID),
			zap.Int("queue_size", qoderUsageQueueSize),
			zap.Int64("dropped_total", dropped))
	}
}

// close stops accepting records and waits for the queued ones to be written.
func (q *qoderUsageQueue) close(ctx context.Context) {
	if !q.closed.CompareAndSwap(false, true) {
		return
	}

	close(q.queue)

	done := make(chan struct{})

	go func() {
		q.workers.Wait()
		close(done)
	}()

	select {
	case <-done:
		log.Info(ctx, "qoder gateway: usage queue drained",
			zap.Int64("dropped_total", q.droppedRecords.Load()))
	case <-ctx.Done():
		log.Warn(ctx, "qoder gateway: usage queue drain timed out",
			zap.Int64("dropped_total", q.droppedRecords.Load()))
	}
}
