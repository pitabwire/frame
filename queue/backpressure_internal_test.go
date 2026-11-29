package queue

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pitabwire/frame/v3/workerpool"
	"github.com/stretchr/testify/require"
)

// onePoolConfig is a single worker pool with one worker, so one blocking job fills it.
type onePoolConfig struct{}

func (onePoolConfig) GetCPUFactor() int                { return 1 }
func (onePoolConfig) GetCapacity() int                 { return 1 }
func (onePoolConfig) GetCount() int                    { return 1 }
func (onePoolConfig) GetExpiryDuration() time.Duration { return time.Minute }

type countingHandler struct {
	calls atomic.Int32
	err   error
}

func (h *countingHandler) Handle(context.Context, map[string]string, []byte) error {
	h.calls.Add(1)
	return h.err
}

type poolHarness struct {
	pool workerpool.Manager
	qm   *queueManager
	sub  *subscriber
}

func newPoolHarness(ctx context.Context, t *testing.T, handler SubscribeWorker) poolHarness {
	t.Helper()
	pool, err := workerpool.NewManager(ctx, onePoolConfig{}, func(context.Context, error) {})
	require.NoError(t, err)
	t.Cleanup(func() { _ = pool.Shutdown(context.Background()) })

	qm := NewQueueManager(ctx, pool).(*queueManager)
	topic := fmt.Sprintf("mem://bp-internal-%d", time.Now().UnixNano())
	require.NoError(t, qm.AddPublisher(ctx, "pub", topic))
	require.NoError(t, qm.AddSubscriber(ctx, "sub", topic, handler))
	require.NoError(t, qm.Init(ctx))
	t.Cleanup(func() { _ = qm.Close(context.Background()) })

	sub, err := qm.GetSubscriber("sub")
	require.NoError(t, err)
	return poolHarness{pool: pool, qm: qm, sub: sub.(*subscriber)}
}

// occupy fills the pool until the returned release function is called.
func (h poolHarness) occupy(ctx context.Context, t *testing.T) func() {
	t.Helper()
	release := make(chan struct{})
	started := make(chan struct{})
	job := workerpool.NewJob[any](func(context.Context, workerpool.JobResultPipe[any]) error {
		close(started)
		<-release
		return nil
	})
	require.NoError(t, workerpool.SubmitJob[any](ctx, h.pool, job))
	<-started
	return func() { close(release) }
}

// A message received while the pool stays full for longer than any fixed wait must not
// be handed back: a nack counts as a delivery attempt, so under sustained overload
// messages would reach MaxDeliver or the dead-letter queue without being processed.
func TestPullWaitsForCapacityWithoutNacking(t *testing.T) {
	if testing.Short() {
		t.Skip("holds the pool full for 11s")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	handler := &countingHandler{}
	h := newPoolHarness(ctx, t, handler)
	release := h.occupy(ctx, t)

	require.NoError(t, h.qm.Publish(ctx, "pub", "otp"))
	time.Sleep(11 * time.Second)
	require.Zero(t, handler.calls.Load(), "precondition: the pool was full the whole time")
	release()

	require.Eventually(t, func() bool { return handler.calls.Load() == 1 }, 5*time.Second, 10*time.Millisecond)
	require.Zero(t, h.sub.metrics.ErrorCount.Load(), "waiting for capacity is not a failed delivery")
}

// The push path waits for capacity too, instead of failing the request at once.
func TestPushWaitsForCapacity(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	handler := &countingHandler{}
	h := newPoolHarness(ctx, t, handler)
	release := h.occupy(ctx, t)
	time.AfterFunc(300*time.Millisecond, release)

	require.NoError(t, h.sub.ProcessPush(ctx, map[string]string{}, []byte(`"otp"`)))
	require.Equal(t, int32(1), handler.calls.Load())
}

// The push path returns the context error when the request ends while the pool is full.
func TestPushGivesUpWhenRequestEnds(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	handler := &countingHandler{}
	h := newPoolHarness(ctx, t, handler)
	release := h.occupy(ctx, t)
	defer release()

	reqCtx, reqCancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer reqCancel()
	err := h.sub.ProcessPush(reqCtx, map[string]string{}, []byte(`"otp"`))
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Zero(t, handler.calls.Load())
}

// Handler failures on the pull path are counted.
func TestPullCountsHandlerErrors(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	handler := &countingHandler{err: errors.New("handler failed")}
	h := newPoolHarness(ctx, t, handler)

	require.NoError(t, h.qm.Publish(ctx, "pub", "otp"))
	require.Eventually(t, func() bool { return h.sub.metrics.ErrorCount.Load() >= 1 },
		5*time.Second, 10*time.Millisecond, "a failed delivery must be counted as an error")
}
