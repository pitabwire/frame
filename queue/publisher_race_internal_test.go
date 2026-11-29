package queue

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gocloud.dev/pubsub"
	"gocloud.dev/pubsub/mempubsub"
	"golang.org/x/oauth2"
)

// newShutdownPathPublisher returns a gocloud publisher on a non-mem URL whose
// topics are fresh per open, so Stop takes the real Shutdown path (mem://
// topics are shared process-wide and deliberately never shut down).
func newShutdownPathPublisher(ref string) *publisher {
	p := newPublisher(ref, "nats://race-test/topic")
	p.openTopic = func(context.Context, string) (*pubsub.Topic, error) {
		return mempubsub.NewTopic(), nil
	}
	return p
}

// isCleanPublishErr reports whether err is one of the errors a Publish racing
// a Stop is allowed to return: the publisher's own not-initialised error once
// the topic is detached, or gocloud's shutdown errors for a Send that was
// already in flight on the topic being shut down.
func isCleanPublishErr(err error) bool {
	if err == nil {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "not initialized") || strings.Contains(msg, "has been shutdown") ||
		strings.Contains(msg, "batcher: shut down")
}

// concurrentOp is one operation run by `workers` goroutines `iterations` times
// each; a non-nil return fails the test.
type concurrentOp struct {
	name    string
	workers int
	fn      func() error
}

// runConcurrently runs every op at the same time and fails on the first error.
func runConcurrently(t *testing.T, iterations int, ops ...concurrentOp) {
	t.Helper()

	var mu sync.Mutex
	var firstErr error
	var wg sync.WaitGroup
	for _, op := range ops {
		for range op.workers {
			wg.Go(func() {
				for range iterations {
					if err := op.fn(); err != nil {
						mu.Lock()
						if firstErr == nil {
							firstErr = fmt.Errorf("%s: %w", op.name, err)
						}
						mu.Unlock()
					}
				}
			})
		}
	}
	wg.Wait()

	require.NoError(t, firstErr)
}

const raceIterations = 200

// hammerPublisherLifecycle runs Publish, As, Init and Stop concurrently on p.
func hammerPublisherLifecycle(t *testing.T, p *publisher) {
	t.Helper()
	ctx := context.Background()

	runConcurrently(t, raceIterations,
		concurrentOp{name: "publish", workers: 4, fn: func() error {
			var target *string
			_ = p.As(&target)
			if err := p.Publish(ctx, []byte("payload")); !isCleanPublishErr(err) {
				return err
			}
			return nil
		}},
		concurrentOp{name: "init", workers: 1, fn: func() error { return p.Init(ctx) }},
		concurrentOp{name: "stop", workers: 2, fn: func() error { return p.Stop(ctx) }},
	)
}

func TestPublisherConcurrentLifecycleMem(t *testing.T) {
	p := newPublisher("race-mem", fmt.Sprintf("mem://race-%d", time.Now().UnixNano()))
	require.NoError(t, p.Init(context.Background()))
	hammerPublisherLifecycle(t, p)
}

func TestPublisherConcurrentLifecycleShutdownPath(t *testing.T) {
	p := newShutdownPathPublisher("race-shutdown")
	require.NoError(t, p.Init(context.Background()))
	hammerPublisherLifecycle(t, p)
}

func TestPublisherConcurrentLifecycleCloudEvents(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusAccepted)
	}))
	t.Cleanup(srv.Close)

	p := newPublisher("race-ce", "ce+"+srv.URL+"/sink?type=com.example.race&source=//race")
	p.httpClient = srv.Client()
	require.NoError(t, p.Init(context.Background()))
	hammerPublisherLifecycle(t, p)
}

// A concurrent Stop must shut the topic down exactly once and leave the
// publisher returning the clean not-initialised error.
func TestPublisherStopConcurrentThenPublish(t *testing.T) {
	ctx := context.Background()
	p := newShutdownPathPublisher("race-stop")
	require.NoError(t, p.Init(ctx))

	var wg sync.WaitGroup
	errs := make([]error, 8)
	for i := range errs {
		wg.Go(func() { errs[i] = p.Stop(ctx) })
	}
	wg.Wait()
	for _, err := range errs {
		require.NoError(t, err)
	}

	require.False(t, p.Initiated())
	err := p.Publish(ctx, []byte("after stop"))
	require.ErrorIs(t, err, errPublisherNotInitialized)

	var topic *string
	require.False(t, p.As(&topic))

	// Re-init after Stop must produce a working publisher again.
	require.NoError(t, p.Init(ctx))
	require.NoError(t, p.Publish(ctx, []byte("after reinit")))
	require.NoError(t, p.Stop(ctx))
}

// Concurrent Init calls must not leak a second topic or leave the publisher
// pointing at a shut-down one.
func TestPublisherConcurrentInit(t *testing.T) {
	ctx := context.Background()
	p := newShutdownPathPublisher("race-init")

	runConcurrently(t, 1, concurrentOp{name: "init", workers: 8, fn: func() error { return p.Init(ctx) }})

	require.NoError(t, p.Publish(ctx, []byte("ok")))
	require.NoError(t, p.Stop(ctx))
}

// After Stop, HTTP publishers must drop their config and fail with the same
// not-initialised error as gocloud publishers, then work again after re-Init.
func TestPublisherStopClearsHTTPConfig(t *testing.T) {
	ctx := context.Background()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	ce := newPublisher("stop-ce", "ce+"+srv.URL+"/sink?type=com.example.stop&source=//stop")
	ce.httpClient = srv.Client()

	ct := newPublisher("stop-ct", "cloudtasks:///projects/p/locations/l/queues/q?url="+srv.URL+"/task")
	ct.httpClient = srv.Client()
	ct.tokenSource = oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "test"})

	for _, p := range []*publisher{ce, ct} {
		t.Run(p.Ref(), func(t *testing.T) {
			require.NoError(t, p.Init(ctx))
			require.NoError(t, p.Stop(ctx))

			require.Nil(t, p.ceConfig.Load())
			require.Nil(t, p.ctTarget.Load())
			require.ErrorIs(t, p.Publish(ctx, []byte("after stop")), errPublisherNotInitialized)

			require.NoError(t, p.Init(ctx))
			require.False(t, p.ceConfig.Load() == nil && p.ctTarget.Load() == nil)
		})
	}
}
