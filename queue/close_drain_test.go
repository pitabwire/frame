package queue_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gocloud.dev/pubsub"

	"github.com/pitabwire/frame/v3"
	"github.com/pitabwire/frame/v3/frametests"
	"github.com/pitabwire/frame/v3/frametests/definition"
)

const closeDrainAckWait = time.Second

// closeDrainQueueURL returns a queue URL for topic on the suite's queue
// dependency, and whether that queue is a broker that redelivers unacked
// messages to a later consumer (JetStream with a durable consumer).
func closeDrainQueueURL(t *testing.T, dep *definition.DependencyOption, topic string) (string, bool) {
	t.Helper()
	ctx := t.Context()
	subject := topic + dep.Prefix()

	q := dep.ByIsQueue(ctx)
	if q == nil {
		return "mem://" + subject, false
	}
	qDS := q.GetDS(ctx)
	if !qDS.IsNats() {
		return qDS.ExtendPath(subject).String(), false
	}

	qDS, err := qDS.WithUser("ant")
	require.NoError(t, err)
	qDS, err = qDS.WithPassword("s3cr3t")
	require.NoError(t, err)
	return qDS.
		ExtendQuery("jetstream", "true").
		ExtendQuery("subject", subject).
		ExtendQuery("stream_name", subject).
		ExtendQuery("stream_subjects", subject).
		ExtendQuery("consumer_durable_name", "Durable_"+subject).
		ExtendQuery("consumer_filter_subject", subject).
		ExtendQuery("consumer_ack_policy", "explicit").
		ExtendQuery("consumer_ack_wait", closeDrainAckWait.String()).
		ExtendQuery("consumer_deliver_policy", "all").
		ExtendQuery("consumer_replay_policy", "instant").
		ExtendQuery("stream_retention", "workqueue").
		ExtendQuery("stream_storage", "file").
		String(), true
}

// A handler that is still running when Close starts must be able to publish
// a follow-up and Ack its message once it finishes (#722).
func (s *QueueTestSuite) TestCloseDrainsInFlightHandlerBeforeStoppingPublishers() {
	s.WithTestDependancies(s.T(), func(t *testing.T, dep *definition.DependencyOption) {
		inURL, redelivers := closeDrainQueueURL(t, dep, "close-drain-in")
		outURL, _ := closeDrainQueueURL(t, dep, "close-drain-out")

		entered := make(chan struct{})
		release := make(chan struct{})
		published := make(chan error, 1)

		var svc *frame.Service
		var ctx context.Context
		handler := &msgHandler{f: func(hctx context.Context, _ map[string]string, _ []byte) error {
			close(entered)
			<-release
			err := svc.QueueManager().Publish(hctx, "close-drain-out", []byte("follow-up"))
			published <- err
			return err
		}}

		ctx, svc = frame.NewService(
			frame.WithName("close-drain"),
			frametests.WithNoopDriver(),
			frame.WithRegisterPublisher("close-drain-in", inURL),
			frame.WithRegisterPublisher("close-drain-out", outURL),
			frame.WithRegisterSubscriber("close-drain-in", inURL, handler),
		)
		defer svc.Stop(ctx)
		require.NoError(t, svc.Run(ctx, ""))

		// Consumer of the follow-up, outside the manager being closed.
		outSub, err := pubsub.OpenSubscription(ctx, outURL)
		require.NoError(t, err)
		defer func() { _ = outSub.Shutdown(context.Background()) }()

		qm := svc.QueueManager()
		require.NoError(t, qm.Publish(ctx, "close-drain-in", []byte("work")))

		select {
		case <-entered:
		case <-time.After(10 * time.Second):
			t.Fatal("handler did not start")
		}

		closeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		closed := make(chan error, 1)
		go func() { closed <- qm.Close(closeCtx) }()

		// Let Close get going while the handler is still blocked.
		time.Sleep(300 * time.Millisecond)
		close(release)

		select {
		case pubErr := <-published:
			require.NoError(t, pubErr, "a handler finishing during Close must still publish")
		case <-time.After(10 * time.Second):
			t.Fatal("handler did not finish")
		}
		select {
		case closeErr := <-closed:
			require.NoError(t, closeErr)
		case <-time.After(15 * time.Second):
			t.Fatal("Close did not return")
		}

		rctx, rcancel := context.WithTimeout(ctx, 10*time.Second)
		defer rcancel()
		msg, err := outSub.Receive(rctx)
		require.NoError(t, err, "the follow-up must reach the out topic")
		require.Equal(t, "follow-up", string(msg.Body))
		msg.Ack()

		if !redelivers {
			return
		}
		// The Ack must have reached the broker before the subscription was
		// shut down; otherwise the message comes back after ack_wait.
		again, err := pubsub.OpenSubscription(ctx, inURL)
		require.NoError(t, err)
		defer func() { _ = again.Shutdown(context.Background()) }()
		wctx, wcancel := context.WithTimeout(ctx, 4*closeDrainAckWait)
		defer wcancel()
		redelivered, err := again.Receive(wctx)
		if err == nil {
			redelivered.Ack()
		}
		require.ErrorIs(t, err, context.DeadlineExceeded, "the acked message must not be redelivered")
	})
}

// Close must still return within its context's deadline when a handler
// never finishes.
func (s *QueueTestSuite) TestCloseRespectsDeadlineWithStuckHandler() {
	s.WithTestDependancies(s.T(), func(t *testing.T, dep *definition.DependencyOption) {
		inURL, _ := closeDrainQueueURL(t, dep, "close-stuck")

		entered := make(chan struct{})
		stuck := make(chan struct{})
		handler := &msgHandler{f: func(context.Context, map[string]string, []byte) error {
			close(entered)
			<-stuck
			return errors.New("released by test cleanup")
		}}

		ctx, svc := frame.NewService(
			frame.WithName("close-stuck"),
			frametests.WithNoopDriver(),
			frame.WithRegisterPublisher("close-stuck", inURL),
			frame.WithRegisterSubscriber("close-stuck", inURL, handler),
		)
		defer svc.Stop(ctx)
		defer close(stuck) // before Stop, so Stop does not wait on the handler
		require.NoError(t, svc.Run(ctx, ""))

		qm := svc.QueueManager()
		require.NoError(t, qm.Publish(ctx, "close-stuck", []byte("work")))
		select {
		case <-entered:
		case <-time.After(10 * time.Second):
			t.Fatal("handler did not start")
		}

		const deadline = 500 * time.Millisecond
		closeCtx, cancel := context.WithTimeout(ctx, deadline)
		defer cancel()
		start := time.Now()
		_ = qm.Close(closeCtx)
		// Subscription shutdown gets its own short bound after the deadline.
		require.Less(t, time.Since(start), deadline+3*time.Second, "Close must honour its deadline")
	})
}

// On SIGTERM the service context ends before Service.Stop closes the queue
// manager. A handler running at that moment must still be able to publish
// and Ack: neither its context nor the subscription may end before Close has
// drained it (#722, signal path).
func (s *QueueTestSuite) TestSignalShutdownDrainsInFlightHandler() {
	s.WithTestDependancies(s.T(), func(t *testing.T, dep *definition.DependencyOption) {
		inURL, redelivers := closeDrainQueueURL(t, dep, "sigterm-drain-in")
		outURL, _ := closeDrainQueueURL(t, dep, "sigterm-drain-out")

		entered := make(chan struct{})
		release := make(chan struct{})
		type outcome struct{ ctxErr, pubErr error }
		published := make(chan outcome, 1)

		var svc *frame.Service
		handler := &msgHandler{f: func(hctx context.Context, _ map[string]string, _ []byte) error {
			close(entered)
			<-release
			err := svc.QueueManager().Publish(hctx, "sigterm-drain-out", []byte("follow-up"))
			published <- outcome{ctxErr: hctx.Err(), pubErr: err}
			return err
		}}

		// Cancelling parent stands in for the signal: NewServiceWithContext
		// derives its signal-aware context from it.
		parent, sigterm := context.WithCancel(context.Background())
		defer sigterm()
		var ctx context.Context
		ctx, svc = frame.NewServiceWithContext(parent,
			frame.WithName("sigterm-drain"),
			frametests.WithNoopDriver(),
			frame.WithRegisterPublisher("sigterm-drain-in", inURL),
			frame.WithRegisterPublisher("sigterm-drain-out", outURL),
			frame.WithRegisterSubscriber("sigterm-drain-in", inURL, handler),
		)
		require.NoError(t, svc.Run(ctx, ""))

		outSub, err := pubsub.OpenSubscription(t.Context(), outURL)
		require.NoError(t, err)
		defer func() { _ = outSub.Shutdown(context.Background()) }()

		require.NoError(t, svc.QueueManager().Publish(ctx, "sigterm-drain-in", []byte("work")))
		select {
		case <-entered:
		case <-time.After(10 * time.Second):
			t.Fatal("handler did not start")
		}

		// Signal, then stop the way Run's ctx.Done branch does.
		sigterm()
		stopped := make(chan struct{})
		go func() {
			defer close(stopped)
			sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			svc.Stop(sctx)
		}()
		time.Sleep(300 * time.Millisecond)
		close(release)

		select {
		case got := <-published:
			require.NoError(t, got.ctxErr, "the handler context must outlive the signal until Close drains it")
			require.NoError(t, got.pubErr, "a handler finishing after the signal must still publish")
		case <-time.After(10 * time.Second):
			t.Fatal("handler did not finish")
		}
		select {
		case <-stopped:
		case <-time.After(15 * time.Second):
			t.Fatal("Stop did not return")
		}

		rctx, rcancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer rcancel()
		msg, err := outSub.Receive(rctx)
		require.NoError(t, err, "the follow-up must reach the out topic")
		require.Equal(t, "follow-up", string(msg.Body))
		msg.Ack()

		if !redelivers {
			return
		}
		again, err := pubsub.OpenSubscription(t.Context(), inURL)
		require.NoError(t, err)
		defer func() { _ = again.Shutdown(context.Background()) }()
		wctx, wcancel := context.WithTimeout(t.Context(), 4*closeDrainAckWait)
		defer wcancel()
		redelivered, err := again.Receive(wctx)
		if err == nil {
			redelivered.Ack()
		}
		require.ErrorIs(t, err, context.DeadlineExceeded, "the acked message must not be redelivered")
	})
}
