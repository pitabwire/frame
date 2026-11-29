package queue

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/pitabwire/frame/v3/workerpool"
)

const listenerSettleTimeout = 2 * time.Second

// newRaceTopic opens a fresh mem:// topic so subscriptions to it can be opened.
func newRaceTopic(t *testing.T, prefix string) (string, *publisher) {
	t.Helper()
	topicURL := fmt.Sprintf("mem://%s-%d", prefix, time.Now().UnixNano())
	pub := newPublisher("pub", topicURL)
	require.NoError(t, pub.Init(context.Background()))
	t.Cleanup(func() { _ = pub.Stop(context.Background()) })
	return topicURL, pub
}

func newRacePool(ctx context.Context, t *testing.T) workerpool.Manager {
	t.Helper()
	pool, err := workerpool.NewManager(ctx, onePoolConfig{}, func(context.Context, error) {})
	require.NoError(t, err)
	t.Cleanup(func() { _ = pool.Shutdown(context.Background()) })
	return pool
}

// listenerCount counts live listen goroutines whose receiver is s.
func listenerCount(s *subscriber) int {
	buf := make([]byte, 1<<20)
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) {
			buf = buf[:n]
			break
		}
		buf = make([]byte, 2*len(buf))
	}
	return strings.Count(string(buf), fmt.Sprintf("(*subscriber).listen(%p", s))
}

func requireListenerCount(t *testing.T, s *subscriber, want int) {
	t.Helper()
	require.Eventually(t, func() bool { return listenerCount(s) == want },
		listenerSettleTimeout, 10*time.Millisecond,
		"want %d listener goroutines, have %d", want, listenerCount(s))
}

// Init, Stop, Mode, Receive and As must be safe to call concurrently: Mode is
// read on the push HTTP path and by the listener while Init (re)classifies.
func TestSubscriberConcurrentLifecycle(t *testing.T) {
	ctx := context.Background()
	topicURL, pub := newRaceTopic(t, "sub-race")

	s := newSubscriber(nil, "race-sub", topicURL)
	require.NoError(t, s.Init(ctx))

	runConcurrently(t, raceIterations,
		concurrentOp{name: "publish", workers: 1, fn: func() error {
			return pub.Publish(ctx, []byte("payload"))
		}},
		concurrentOp{name: "read", workers: 4, fn: func() error {
			_ = s.Mode()
			var target *string
			_ = s.As(&target)
			rctx, cancel := context.WithTimeout(ctx, time.Millisecond)
			defer cancel()
			if msg, _ := s.Receive(rctx); msg != nil {
				msg.Ack()
			}
			return nil
		}},
		concurrentOp{name: "init", workers: 1, fn: func() error {
			// Losing to a concurrent Stop is a clean outcome.
			if err := s.Init(ctx); !errors.Is(err, errSubscriberStopped) {
				return err
			}
			return nil
		}},
		concurrentOp{name: "stop", workers: 2, fn: func() error { return s.Stop(ctx) }},
	)

	// After the churn the subscriber must still receive a real message.
	require.NoError(t, s.Init(ctx))
	require.NoError(t, pub.Publish(ctx, []byte("final")))
	rctx, cancel := context.WithTimeout(ctx, listenerSettleTimeout)
	defer cancel()
	for {
		msg, err := s.Receive(rctx)
		require.NoError(t, err)
		msg.Ack()
		if string(msg.Body) == `"final"` || string(msg.Body) == "final" {
			break
		}
	}
	require.NoError(t, s.Stop(ctx))
}

// Concurrent Init calls on a subscriber with handlers must start exactly one
// listener that delivers, and Stop must tear it down.
func TestSubscriberConcurrentInitWithListener(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	topicURL, pub := newRaceTopic(t, "sub-init-race")
	handler := &countingHandler{}
	s := newSubscriber(newRacePool(ctx, t), "race-sub", topicURL, handler)

	runConcurrently(t, 1, concurrentOp{name: "init", workers: 8, fn: func() error { return s.Init(ctx) }})
	require.Equal(t, DeliveryModePull, s.Mode())
	require.NotNil(t, s.loadSubscription())
	requireListenerCount(t, s, 1)

	require.NoError(t, pub.Publish(ctx, []byte("hello")))
	require.Eventually(t, func() bool { return handler.calls.Load() == 1 }, listenerSettleTimeout, 10*time.Millisecond)

	require.NoError(t, s.Stop(ctx))
	requireListenerCount(t, s, 0)
}

// Stop with a live context must end the listener promptly, not leave it
// looping on receive errors with back-off.
func TestSubscriberStopEndsListener(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	topicURL, _ := newRaceTopic(t, "sub-stop")
	s := newSubscriber(newRacePool(ctx, t), "stop-sub", topicURL, &countingHandler{})

	require.NoError(t, s.Init(ctx))
	requireListenerCount(t, s, 1)

	require.NoError(t, s.Stop(ctx))
	requireListenerCount(t, s, 0)
}

// Re-Init after Stop (same live context) must leave exactly one listener, and
// every message must be handled exactly once.
func TestSubscriberReinitAfterStopSingleListener(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	topicURL, pub := newRaceTopic(t, "sub-reinit")
	handler := &countingHandler{}
	s := newSubscriber(newRacePool(ctx, t), "reinit-sub", topicURL, handler)

	for range 3 {
		require.NoError(t, s.Init(ctx))
		require.NoError(t, s.Stop(ctx))
	}
	require.NoError(t, s.Init(ctx))
	requireListenerCount(t, s, 1)

	const messages = 20
	for i := range messages {
		require.NoError(t, pub.Publish(ctx, fmt.Appendf(nil, "m%d", i)))
	}
	require.Eventually(t, func() bool { return handler.calls.Load() == messages },
		listenerSettleTimeout, 10*time.Millisecond)
	require.Never(t, func() bool { return handler.calls.Load() > messages },
		100*time.Millisecond, 10*time.Millisecond)

	require.NoError(t, s.Stop(ctx))
	requireListenerCount(t, s, 0)
}

// Cancelling the Init context must still stop the listener and shut the
// subscription down.
func TestSubscriberContextCancelStopsListener(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())

	topicURL, _ := newRaceTopic(t, "sub-cancel")
	s := newSubscriber(newRacePool(context.Background(), t), "cancel-sub", topicURL, &countingHandler{})

	require.NoError(t, s.Init(ctx))
	requireListenerCount(t, s, 1)

	cancel()
	requireListenerCount(t, s, 0)
	require.Nil(t, s.loadSubscription())
	require.False(t, s.Initiated())
}
