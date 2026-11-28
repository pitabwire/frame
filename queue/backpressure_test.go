package queue_test

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pitabwire/frame/v3/queue"
	"github.com/pitabwire/frame/v3/workerpool"
	"github.com/stretchr/testify/require"
)

// tinyPoolConfig is a single worker pool with room for two jobs, so a subscriber
// saturates it at once.
type tinyPoolConfig struct{}

func (tinyPoolConfig) GetCPUFactor() int                { return 1 }
func (tinyPoolConfig) GetCapacity() int                 { return 2 }
func (tinyPoolConfig) GetCount() int                    { return 1 }
func (tinyPoolConfig) GetExpiryDuration() time.Duration { return time.Minute }

type slowHandler struct {
	delay   time.Duration
	handled atomic.Int32
}

func (h *slowHandler) Handle(ctx context.Context, _ map[string]string, _ []byte) error {
	select {
	case <-time.After(h.delay):
	case <-ctx.Done():
	}
	h.handled.Add(1)
	return nil
}

// A subscriber that receives faster than the worker pool can run its jobs must wait for
// capacity (back-pressure) and process every message; a full pool must never stop the
// service.
func TestSubscriberAppliesBackPressureWhenPoolIsFull(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	var (
		stopMu   sync.Mutex
		stopErrs []error
	)
	workPool, err := workerpool.NewManager(ctx, tinyPoolConfig{}, func(_ context.Context, stopErr error) {
		stopMu.Lock()
		defer stopMu.Unlock()
		stopErrs = append(stopErrs, stopErr)
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = workPool.Shutdown(context.Background()) })

	qm := queue.NewQueueManager(ctx, workPool)
	topic := fmt.Sprintf("mem://backpressure-%d", time.Now().UnixNano())
	require.NoError(t, qm.AddPublisher(ctx, "bp-pub", topic))
	handler := &slowHandler{delay: 20 * time.Millisecond}
	require.NoError(t, qm.AddSubscriber(ctx, "bp-sub", topic, handler))
	require.NoError(t, qm.Init(ctx))
	t.Cleanup(func() { _ = qm.Close(context.Background()) })

	const messages = 50
	for i := range messages {
		require.NoError(t, qm.Publish(ctx, "bp-pub", fmt.Sprintf("message-%d", i)))
	}

	require.Eventually(t, func() bool { return handler.handled.Load() >= messages },
		20*time.Second, 20*time.Millisecond, "every message must be processed once the pool has room")

	stopMu.Lock()
	defer stopMu.Unlock()
	require.Empty(t, stopErrs, "a full worker pool must not stop the service")

	sub, err := qm.GetSubscriber("bp-sub")
	require.NoError(t, err)
	require.True(t, sub.Initiated(), "the subscriber must keep listening")
}
