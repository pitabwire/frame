package queue

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type blockingHandler struct {
	entered chan struct{}
	release chan struct{}
}

func (h *blockingHandler) Handle(context.Context, map[string]string, []byte) error {
	close(h.entered)
	<-h.release
	return nil
}

// A push delivery whose request ends while its handler is running stays in
// flight until the handler returns, so Close's drain waits for it.
func TestPushStaysInFlightUntilHandlerReturns(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	handler := &blockingHandler{entered: make(chan struct{}), release: make(chan struct{})}
	h := newPoolHarness(ctx, t, handler)

	reqCtx, reqCancel := context.WithCancel(ctx)
	go func() {
		<-handler.entered
		reqCancel()
	}()
	err := h.sub.ProcessPush(reqCtx, map[string]string{}, []byte(`"otp"`))
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, int64(1), h.sub.metrics.ActiveMessages.Load(),
		"the handler is still running after its request ended")

	close(handler.release)
	require.Eventually(t, func() bool { return h.sub.metrics.ActiveMessages.Load() == 0 },
		5*time.Second, 10*time.Millisecond)
}

// Push deliveries are refused once Close has stopped the subscriber.
func TestPushRejectedAfterClose(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	handler := &countingHandler{}
	h := newPoolHarness(ctx, t, handler)
	require.NoError(t, h.qm.Close(ctx))

	err := h.sub.ProcessPush(ctx, map[string]string{}, []byte(`"otp"`))
	require.ErrorIs(t, err, ErrSubscriberNotRunning)
	require.Zero(t, handler.calls.Load())
}
