package queue

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/pitabwire/frame/v3/workerpool"
	"github.com/stretchr/testify/require"
)

func TestIsTerminal(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"plain error", errors.New("db down"), false},
		{"not retryable", ErrNotRetryable, true},
		{"wrapped not retryable", fmt.Errorf("save: %w", ErrNotRetryable), true},
		{"decode", ErrDecode, true},
		{"wrapped decode", fmt.Errorf("payload: %w", ErrDecode), true},
		{"joined", errors.Join(errors.New("x"), ErrNotRetryable), true},
		{"context canceled", context.Canceled, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, IsTerminal(tc.err))
		})
	}
}

// A pulled message whose handler fails permanently is settled once; a transient failure
// is handed back and redelivered.
func TestPulledMessageSettlement(t *testing.T) {
	cases := []struct {
		name        string
		err         error
		redelivered bool
	}{
		{"not retryable is acked", fmt.Errorf("value too long: %w", ErrNotRetryable), false},
		{"decode is acked", fmt.Errorf("bad json: %w", ErrDecode), false},
		{"transient is redelivered", errors.New("db unavailable"), true},
		{"success is acked", nil, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()

			handler := &countingHandler{err: tc.err}
			h := newMultiWorkerHarness(ctx, t, handler)
			require.NoError(t, h.qm.Publish(ctx, "pub", "payload"))

			require.Eventually(t, func() bool { return handler.calls.Load() >= 1 },
				10*time.Second, 10*time.Millisecond)

			if tc.redelivered {
				require.Eventually(t, func() bool { return handler.calls.Load() >= 3 },
					10*time.Second, 10*time.Millisecond, "a transient failure must be redelivered")
				return
			}
			// mempubsub redelivers a Nack at once; a settled message never comes back.
			time.Sleep(time.Second)
			require.Equal(t, int32(1), handler.calls.Load(), "a settled message must not be redelivered")
		})
	}
}

func newMultiWorkerHarness(ctx context.Context, t *testing.T, handler SubscribeWorker) poolHarness {
	t.Helper()
	pool, err := workerpool.NewManager(ctx, multiPoolConfig{}, func(context.Context, error) {})
	require.NoError(t, err)
	t.Cleanup(func() { _ = pool.Shutdown(context.Background()) })

	qm := NewQueueManager(ctx, pool).(*queueManager)
	topic := fmt.Sprintf("mem://terminal-%d", time.Now().UnixNano())
	require.NoError(t, qm.AddPublisher(ctx, "pub", topic))
	require.NoError(t, qm.AddSubscriber(ctx, "sub", topic, handler))
	require.NoError(t, qm.Init(ctx))
	t.Cleanup(func() { _ = qm.Close(context.Background()) })
	return poolHarness{pool: pool, qm: qm}
}

type multiPoolConfig struct{}

func (multiPoolConfig) GetCPUFactor() int                { return 1 }
func (multiPoolConfig) GetCapacity() int                 { return 16 }
func (multiPoolConfig) GetCount() int                    { return 1 }
func (multiPoolConfig) GetExpiryDuration() time.Duration { return time.Minute }
