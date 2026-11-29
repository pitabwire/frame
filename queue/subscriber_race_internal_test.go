package queue

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/pitabwire/frame/v3/workerpool"
)

// Init, Stop, Mode, Receive and As must be safe to call concurrently: Mode is
// read on the push HTTP path and by the listener while Init (re)classifies.
func TestSubscriberConcurrentLifecycle(t *testing.T) {
	ctx := context.Background()
	topicURL := fmt.Sprintf("mem://sub-race-%d", time.Now().UnixNano())
	pub := newPublisher("pub", topicURL)
	require.NoError(t, pub.Init(ctx))
	t.Cleanup(func() { _ = pub.Stop(context.Background()) })

	s := newSubscriber(nil, "race-sub", topicURL)
	require.NoError(t, s.Init(ctx))

	runConcurrently(t, raceIterations,
		concurrentOp{name: "read", workers: 4, fn: func() error {
			_ = s.Mode()
			var target *string
			_ = s.As(&target)
			rctx, cancel := context.WithTimeout(ctx, time.Microsecond)
			defer cancel()
			if msg, _ := s.Receive(rctx); msg != nil {
				msg.Ack()
			}
			return nil
		}},
		concurrentOp{name: "init", workers: 1, fn: func() error { return s.Init(ctx) }},
		concurrentOp{name: "stop", workers: 2, fn: func() error { return s.Stop(ctx) }},
	)

	require.NoError(t, s.Stop(ctx))
}

// Concurrent Init calls on a subscriber with handlers must leave it with one
// live subscription that delivers, and Stop must tear it down cleanly.
func TestSubscriberConcurrentInitWithListener(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	topicURL := fmt.Sprintf("mem://sub-init-race-%d", time.Now().UnixNano())
	pub := newPublisher("pub", topicURL)
	require.NoError(t, pub.Init(ctx))
	t.Cleanup(func() { _ = pub.Stop(context.Background()) })

	pool, err := workerpool.NewManager(ctx, onePoolConfig{}, func(context.Context, error) {})
	require.NoError(t, err)
	t.Cleanup(func() { _ = pool.Shutdown(context.Background()) })
	handler := &countingHandler{}
	s := newSubscriber(pool, "race-sub", topicURL, handler)

	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() { require.NoError(t, s.Init(ctx)) })
	}
	wg.Wait()
	require.Equal(t, DeliveryModePull, s.Mode())
	require.NotNil(t, s.loadSubscription())

	require.NoError(t, pub.Publish(ctx, []byte("hello")))
	require.Eventually(t, func() bool { return handler.calls.Load() == 1 }, 5*time.Second, 10*time.Millisecond)

	require.NoError(t, s.Stop(ctx))
}
