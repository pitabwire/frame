package queue

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gocloud.dev/pubsub"
)

const stopPromptTimeout = 3 * time.Second

// hangingOpener opens real mem:// subscriptions, except that the opens listed
// in hang block until release is closed, ignoring ctx like a wedged driver.
type hangingOpener struct {
	topicURL string
	hang     map[int32]bool
	release  chan struct{}
	opens    atomic.Int32
}

func newHangingOpener(t *testing.T, topicURL string, hang ...int32) *hangingOpener {
	t.Helper()
	o := &hangingOpener{topicURL: topicURL, hang: map[int32]bool{}, release: make(chan struct{})}
	for _, n := range hang {
		o.hang[n] = true
	}
	t.Cleanup(o.unblock)
	return o
}

func (o *hangingOpener) unblock() {
	select {
	case <-o.release:
	default:
		close(o.release)
	}
}

func (o *hangingOpener) open(_ context.Context, _ string) (*pubsub.Subscription, error) {
	if o.hang[o.opens.Add(1)] {
		<-o.release
	}
	return pubsub.OpenSubscription(context.Background(), o.topicURL)
}

func requireReturnsPromptly(t *testing.T, what string, fn func() error) error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- fn() }()
	select {
	case err := <-done:
		return err
	case <-time.After(stopPromptTimeout):
		t.Fatalf("%s blocked for more than %s", what, stopPromptTimeout)
		return nil
	}
}

// A reconnect wedged on the broker must not hold the lifecycle lock: Stop and
// a fresh Init must still return promptly, and the stale listener must leave
// the new subscription alone once it unblocks.
func TestSubscriberStopNotBlockedByHangingReopen(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	topicURL, pub := newRaceTopic(t, "sub-reopen")
	opener := newHangingOpener(t, topicURL, 2) // the listener's reopen hangs
	handler := &countingHandler{}
	s := newSubscriber(newRacePool(ctx, t), "reopen-sub", "nats://reopen/subject", handler)
	s.openSubscription = opener.open

	require.NoError(t, s.Init(ctx))
	requireListenerCount(t, s, 1)

	// Break the live subscription so the listener's Receive fails and it reopens.
	require.NoError(t, s.loadSubscription().Shutdown(ctx))
	require.Eventually(t, func() bool { return opener.opens.Load() >= 2 },
		listenerSettleTimeout, 10*time.Millisecond)

	require.NoError(t, requireReturnsPromptly(t, "Stop", func() error { return s.Stop(ctx) }))
	require.NoError(t, requireReturnsPromptly(t, "Init", func() error { return s.Init(ctx) }))

	require.NoError(t, pub.Publish(ctx, []byte("after reinit")))
	require.Eventually(t, func() bool { return handler.calls.Load() == 1 },
		listenerSettleTimeout, 10*time.Millisecond)

	// Unblock the wedged reopen: the stale listener must discard what it
	// opened and exit without touching the current subscription.
	current := s.loadSubscription()
	opener.unblock()
	requireListenerCount(t, s, 1)
	require.Same(t, current, s.loadSubscription())

	require.NoError(t, pub.Publish(ctx, []byte("still live")))
	require.Eventually(t, func() bool { return handler.calls.Load() == 2 },
		listenerSettleTimeout, 10*time.Millisecond)

	require.NoError(t, s.Stop(ctx))
	requireListenerCount(t, s, 0)
}

// An Init wedged opening its subscription must not block Stop, and must not
// resurrect the subscriber once it unblocks.
func TestSubscriberStopNotBlockedByHangingInit(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	topicURL, _ := newRaceTopic(t, "sub-init-hang")
	opener := newHangingOpener(t, topicURL, 1)
	s := newSubscriber(newRacePool(ctx, t), "init-hang-sub", "nats://init-hang/subject", &countingHandler{})
	s.openSubscription = opener.open

	initErr := make(chan error, 1)
	go func() { initErr <- s.Init(ctx) }()
	require.Eventually(t, func() bool { return opener.opens.Load() == 1 },
		listenerSettleTimeout, 10*time.Millisecond)

	require.NoError(t, requireReturnsPromptly(t, "Stop", func() error { return s.Stop(ctx) }))

	opener.unblock()
	select {
	case err := <-initErr:
		require.ErrorIs(t, err, errSubscriberStopped)
	case <-time.After(stopPromptTimeout):
		t.Fatal("Init did not return after its open unblocked")
	}
	require.False(t, s.Initiated())
	require.Nil(t, s.loadSubscription())
	requireListenerCount(t, s, 0)
}

// Drivers such as core NATS cannot Nack; gocloud panics if Nack is called on
// their messages. A zero Message reports Nackable() == false.
func TestSubscriberNonNackableMessages(t *testing.T) {
	ctx := context.Background()

	t.Run("submit failure", func(t *testing.T) {
		s := newSubscriber(nil, "nonack-submit", "mem://unused") // nil pool: submit fails
		require.NotPanics(t, func() {
			require.Error(t, s.processReceivedMessage(ctx, nil, &pubsub.Message{}))
		})
	})

	t.Run("handler failure", func(t *testing.T) {
		handler := &countingHandler{err: errors.New("handler failed")}
		s := newSubscriber(nil, "nonack-handler", "mem://unused", handler)
		require.NotPanics(t, func() {
			require.Error(t, s.runPulledMessage(ctx, &pubsub.Message{}))
		})
		require.Equal(t, int32(1), handler.calls.Load())
	})

	t.Run("received while stopping", func(t *testing.T) {
		require.NotPanics(t, func() { nackIfSupported(&pubsub.Message{}) })
	})
}
