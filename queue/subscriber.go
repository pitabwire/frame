package queue

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pitabwire/util"
	"go.opentelemetry.io/otel/trace"
	"gocloud.dev/pubsub"

	"github.com/pitabwire/frame/v3/data"
	"github.com/pitabwire/frame/v3/queue/protocol"
	"github.com/pitabwire/frame/v3/telemetry"
	"github.com/pitabwire/frame/v3/workerpool"
)

const (
	subscriberReceiveErrorBackoffBaseDelay          = 100 * time.Millisecond
	subscriberReceiveErrorBackoffMaxDelay           = 30 * time.Second
	subscriberReceiveErrorBackoffMaxConsecutiveErrs = 10
	subscriberShutdownTimeout                       = time.Second
)

type subscriber struct {
	reference string
	url       string
	handlers  []SubscribeWorker
	// mode is written by Init and read by Mode() on the push request path and
	// by the listener's recreate path, so it is atomic.
	mode atomic.Int64 // DeliveryMode

	// claimTrust controls metadata claim reconstruction (default TrustAll).
	claimTrust protocol.ClaimTrustLevel
	// honorInternalSkip maps roles=internal to tenancy Skip (default true).
	// Secure Profile sets false so queue metadata cannot disable RLS.
	honorInternalSkip bool

	// lifecycleMu serialises Init, Stop and the listener's recreate and exit
	// paths, and guards the listener fields below.
	lifecycleMu sync.Mutex
	// listenGen identifies the current listener. Stop and Init bump it, so a
	// listener from an earlier generation never touches the subscription.
	listenGen    uint64
	listenCancel context.CancelFunc
	listenDone   chan struct{}

	// mu guards subscription lifecycle transitions (create/recreate/shutdown).
	// Holding it serialises Stop() against listen()'s context-cancel path and
	// external Close() callers so the field is never written by two goroutines.
	mu           sync.Mutex
	subscription *pubsub.Subscription

	isInit  atomic.Bool
	state   atomic.Int32
	metrics *subscriberMetrics
	tracer  telemetry.Tracer

	workManager workerpool.Manager
}

func (s *subscriber) loadSubscription() *pubsub.Subscription {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.subscription
}

func (s *subscriber) storeState(st SubscriberState) {
	s.state.Store(int32(st))
}

func (s *subscriber) loadState() SubscriberState {
	return SubscriberState(s.state.Load())
}

func subscriberReceiveErrorBackoffDelay(consecutiveErrors int) time.Duration {
	if consecutiveErrors <= 0 {
		return 0
	}

	attempt := consecutiveErrors
	if attempt > subscriberReceiveErrorBackoffMaxConsecutiveErrs {
		attempt = subscriberReceiveErrorBackoffMaxConsecutiveErrs
	}

	delay := subscriberReceiveErrorBackoffBaseDelay * time.Duration(1<<(attempt-1))
	if delay > subscriberReceiveErrorBackoffMaxDelay {
		return subscriberReceiveErrorBackoffMaxDelay
	}

	return delay
}

func waitForDelay(ctx context.Context, delay time.Duration) {
	if delay <= 0 {
		return
	}

	timer := time.NewTimer(delay)
	defer timer.Stop()

	select {
	case <-ctx.Done():
	case <-timer.C:
	}
}

func (s *subscriber) Ref() string {
	return s.reference
}

func (s *subscriber) URI() string {
	return s.url
}

func (s *subscriber) Receive(ctx context.Context) (*pubsub.Message, error) {
	sub := s.loadSubscription()
	if sub == nil {
		return nil, errors.New("only initialised subscriptions can pull messages")
	}

	s.storeState(SubscriberStateWaiting)
	s.metrics.LastActivity.Store(time.Now().UnixNano())

	msg, err := sub.Receive(ctx)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, err
		}
		s.storeState(SubscriberStateInError)
		s.metrics.ErrorCount.Add(1)
		return nil, err
	}
	s.storeState(SubscriberStateProcessing)
	s.metrics.ActiveMessages.Add(1)
	return msg, nil
}

func (s *subscriber) Mode() DeliveryMode {
	return DeliveryMode(s.mode.Load())
}

func (s *subscriber) createSubscription(ctx context.Context) error {
	s.mu.Lock()
	if s.subscription != nil {
		s.mu.Unlock()
		return nil
	}
	s.mu.Unlock()

	// Validate URL before attempting to open subscription
	if strings.TrimSpace(s.url) == "" {
		return errors.New("subscriber URL cannot be empty")
	}

	if s.Mode() == DeliveryModePush {
		return nil
	}

	subs, err := pubsub.OpenSubscription(ctx, s.url)
	if err != nil {
		// Drivers echo the full URL (credentials included) in their errors.
		return fmt.Errorf("could not open topic subscription: %w", data.DSN(s.url).ScrubError(err))
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.subscription != nil {
		// A concurrent caller won the race; discard ours to avoid leaking it.
		_ = subs.Shutdown(ctx)
		return nil
	}
	s.subscription = subs
	return nil
}

func (s *subscriber) Init(ctx context.Context) error {
	s.lifecycleMu.Lock()
	defer s.lifecycleMu.Unlock()

	if s.isInit.Load() {
		if s.Mode() == DeliveryModePush || s.loadSubscription() != nil {
			return nil
		}
	}

	mode, query, classErr := ClassifySubscriberURL(s.url)
	if classErr != nil {
		return classErr
	}
	s.mode.Store(int64(mode))

	if mode == DeliveryModePush {
		// Host on push://ref is documentary; warn if it disagrees with registration ref.
		if u, perr := parseURLQuiet(
			s.url,
		); perr == nil && u.Scheme == schemePush && u.Host != "" &&
			u.Host != s.reference {
			util.Log(ctx).
				WithField("subscriber", s.reference).
				WithField("url_host", u.Host).
				Warn("push subscriber URL host differs from registration reference; demux uses reference")
		}
		_ = query // protocol query consumed by push handler config at request time if needed
		s.storeState(SubscriberStateWaiting)
		s.isInit.Store(true)
		return nil
	}

	if createErr := s.createSubscription(ctx); createErr != nil {
		return createErr
	}

	if len(s.handlers) > 0 {
		s.startListenerLocked(ctx)
	}

	s.isInit.Store(true)
	return nil
}

// startListenerLocked replaces any running listener with a new one. The new
// listener's loop is bound to a child of ctx that Stop cancels; message
// handlers still run on ctx so Stop does not abort in-flight work.
func (s *subscriber) startListenerLocked(ctx context.Context) {
	s.cancelListenerLocked()

	lctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	gen := s.listenGen
	s.listenCancel = cancel
	s.listenDone = done

	go func() {
		defer close(done)
		s.listen(ctx, lctx, gen)
	}()
}

// cancelListenerLocked invalidates the current listener generation, cancels
// its loop and returns a channel closed once it has exited (nil if none).
func (s *subscriber) cancelListenerLocked() <-chan struct{} {
	s.listenGen++
	cancel, done := s.listenCancel, s.listenDone
	s.listenCancel, s.listenDone = nil, nil
	if cancel != nil {
		cancel()
	}
	return done
}

// shutdownContext bounds subscription shutdown, falling back to a fresh
// context when ctx is already done so Shutdown still gets to run.
func shutdownContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx.Err() != nil {
		ctx = context.Background()
	}
	return context.WithTimeout(ctx, subscriberShutdownTimeout)
}

// shutdownSubscriptionLocked marks the subscriber stopped and shuts its
// subscription down exactly once.
func (s *subscriber) shutdownSubscriptionLocked(ctx context.Context) error {
	s.isInit.Store(false)

	s.mu.Lock()
	sub := s.subscription
	s.subscription = nil
	s.mu.Unlock()

	if sub == nil {
		return nil
	}
	if err := sub.Shutdown(ctx); err != nil && !isSubscriptionAlreadyShutdownErr(err) {
		return err
	}
	return nil
}

func parseURLQuiet(raw string) (*url.URL, error) {
	return url.Parse(raw)
}

// recreateSubscription replaces a failing subscription on behalf of listener
// generation gen. It does nothing once Stop or a re-Init has superseded gen.
func (s *subscriber) recreateSubscription(ctx context.Context, gen uint64) {
	log := util.Log(ctx).WithField("subscriber", s.reference)

	if err := s.recreateSubscriptionFor(ctx, gen); err != nil {
		log.WithError(err).Error("could not recreate subscription, stopping listener")
		s.SendStopError(ctx, err)
	}
}

func (s *subscriber) recreateSubscriptionFor(ctx context.Context, gen uint64) error {
	s.lifecycleMu.Lock()
	defer s.lifecycleMu.Unlock()

	if gen != s.listenGen || !s.isInit.Load() {
		return nil
	}

	util.Log(ctx).WithField("subscriber", s.reference).Warn("recreating subscription")

	s.mu.Lock()
	sub := s.subscription
	s.subscription = nil
	s.mu.Unlock()

	if sub != nil {
		if err := sub.Shutdown(ctx); err != nil && !isSubscriptionAlreadyShutdownErr(err) {
			return err
		}
	}
	return s.createSubscription(ctx)
}

// stopFromListener runs when listener generation gen exits because its parent
// context ended. It shuts the subscription down unless Stop or a re-Init has
// already taken over.
func (s *subscriber) stopFromListener(ctx context.Context, gen uint64) error {
	s.lifecycleMu.Lock()
	defer s.lifecycleMu.Unlock()

	if gen != s.listenGen {
		return nil
	}
	// This goroutine is the listener, so do not wait for it to exit.
	_ = s.cancelListenerLocked()

	sctx, cancel := shutdownContext(ctx)
	defer cancel()
	return s.shutdownSubscriptionLocked(sctx)
}

func (s *subscriber) Initiated() bool {
	return s.isInit.Load()
}

func (s *subscriber) State() SubscriberState {
	return s.loadState()
}

func (s *subscriber) Metrics() SubscriberMetrics {
	return s.metrics
}

func (s *subscriber) IsIdle() bool {
	return s.metrics.IsIdle(s.loadState())
}

// Stop ends the listener, shuts the subscription down and waits (bounded by
// the shutdown timeout) for the listener goroutine to exit.
func (s *subscriber) Stop(ctx context.Context) error {
	sctx, cancel := shutdownContext(ctx)
	defer cancel()

	s.lifecycleMu.Lock()
	done := s.cancelListenerLocked()
	err := s.shutdownSubscriptionLocked(sctx)
	s.lifecycleMu.Unlock()

	// Wait outside the lock: an exiting listener may still take it briefly,
	// see that its generation is stale and return.
	if done != nil {
		select {
		case <-done:
		case <-sctx.Done():
		}
	}
	return err
}

func (s *subscriber) As(i any) bool {
	sub := s.loadSubscription()
	if sub == nil {
		return false
	}
	return sub.As(i)
}

// detachedTraceContext returns a context with an empty span context,
// preventing gocloud.dev's internal tracing from creating spans on every poll.
func detachedTraceContext(ctx context.Context) context.Context {
	return trace.ContextWithSpanContext(ctx, trace.SpanContext{})
}

// listen pulls messages until lctx ends. lctx is cancelled by Stop or a
// re-Init (generation superseded) or when the parent ctx ends; jobs are
// submitted on ctx so in-flight handlers are not cancelled by Stop.
func (s *subscriber) listen(ctx, lctx context.Context, gen uint64) {
	logger := util.Log(ctx).
		WithField("name", s.reference).
		WithField("function", "subscription").
		WithField("url", data.RedactURL(s.url))
	logger.Debug("starting to listen for messages")

	var consecutiveReceiveErrors int
	for {
		if lctx.Err() != nil {
			if err := s.stopFromListener(ctx, gen); err != nil {
				logger.WithError(err).Error("could not stop subscription")
				return
			}
			logger.Debug("listener exiting")
			return
		}

		msg, err := s.Receive(detachedTraceContext(lctx))
		if err != nil {
			if lctx.Err() != nil {
				// Stopped or cancelled; loop again to exit through the check above.
				continue
			}

			// Other errors from Receive are critical for the listener.
			consecutiveReceiveErrors++
			if consecutiveReceiveErrors > subscriberReceiveErrorBackoffMaxConsecutiveErrs {
				consecutiveReceiveErrors = subscriberReceiveErrorBackoffMaxConsecutiveErrs
			}
			logger.WithError(err).Error("could not pull message")

			s.recreateSubscription(ctx, gen)

			delay := subscriberReceiveErrorBackoffDelay(consecutiveReceiveErrors)
			waitForDelay(lctx, delay)
			continue
		}

		if lctx.Err() != nil {
			// Received just as the listener was stopped: hand it back.
			msg.Nack()
			s.metrics.closeMessage(time.Now(), lctx.Err())
			continue
		}

		consecutiveReceiveErrors = 0

		// Process the received message. Errors from processing (like job submission failure)
		// will be logged by processReceivedMessage. If it's a critical submission error,
		// it will be returned and will stop the whole application.
		if procErr := s.processReceivedMessage(ctx, lctx.Done(), msg); procErr != nil {
			// processReceivedMessage already logs details. This error is for critical failures.
			logger.WithError(procErr).Error("critical error processing message, stopping listener")
			s.SendStopError(ctx, procErr) // procErr
			return                        // Exit listen loop
		}
	}
}

func (s *subscriber) SendStopError(ctx context.Context, err error) {
	if s.workManager != nil {
		s.workManager.StopError(ctx, err)
	}
}

func newSubscriber(
	workPool workerpool.Manager,
	reference string,
	queueURL string,
	handlers ...SubscribeWorker,
) *subscriber {
	return &subscriber{
		reference:         reference,
		url:               queueURL,
		handlers:          handlers,
		claimTrust:        protocol.TrustAll,
		honorInternalSkip: true,
		tracer:            telemetry.NewTracer("queue/subscriber/" + reference),
		metrics: &subscriberMetrics{
			ActiveMessages: &atomic.Int64{},
			LastActivity:   &atomic.Int64{},
			ProcessingTime: &atomic.Int64{},
			MessageCount:   &atomic.Int64{},
			ErrorCount:     &atomic.Int64{},
		},
		workManager: workPool,
	}
}

func isSubscriptionAlreadyShutdownErr(err error) bool {
	if err == nil {
		return false
	}

	return strings.Contains(strings.ToLower(err.Error()), "subscription has been shutdown")
}
