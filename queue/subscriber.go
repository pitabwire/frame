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

	// lifecycleMu serialises Init and Stop so concurrent Init calls cannot
	// start duplicate listeners and Stop cannot interleave with Init.
	lifecycleMu sync.Mutex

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
		go s.listen(ctx)
	}

	s.isInit.Store(true)
	return nil
}

func parseURLQuiet(raw string) (*url.URL, error) {
	return url.Parse(raw)
}

func (s *subscriber) recreateSubscription(ctx context.Context) {
	log := util.Log(ctx).WithField("subscriber", s.reference)

	if !s.isInit.Load() {
		log.Error("only initialised subscriptions can be recreated")
		return
	}

	log.Warn("recreating subscription")

	s.mu.Lock()
	sub := s.subscription
	s.subscription = nil
	s.mu.Unlock()

	if sub != nil {
		if err := sub.Shutdown(ctx); err != nil && !isSubscriptionAlreadyShutdownErr(err) {
			log.WithError(err).Error("could not recreate subscription, stopping listener")
			s.workManager.StopError(ctx, err)
		}
	}

	if err := s.createSubscription(ctx); err != nil {
		log.WithError(err).Error("could not recreate subscription, stopping listener")
		s.workManager.StopError(ctx, err)
		return
	}

	// If Stop() ran while we were recreating, drop the new subscription so we
	// don't leak it past the shutdown boundary.
	if !s.isInit.Load() {
		s.mu.Lock()
		orphan := s.subscription
		s.subscription = nil
		s.mu.Unlock()
		if orphan != nil {
			_ = orphan.Shutdown(ctx)
		}
	}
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

func (s *subscriber) Stop(ctx context.Context) error {
	// TODO: incooporate trace information in shutdown context
	var sctx context.Context
	var cancelFunc context.CancelFunc

	select {
	case <-ctx.Done():
		sctx = context.Background()
	default:
		sctx = ctx
	}

	sctx, cancelFunc = context.WithTimeout(sctx, time.Second*1)
	defer cancelFunc()

	s.lifecycleMu.Lock()
	defer s.lifecycleMu.Unlock()

	s.isInit.Store(false)

	// Detach the subscription under lock so concurrent Stop() / listen() callers
	// each get either the live pointer (exactly once) or nil.
	s.mu.Lock()
	sub := s.subscription
	s.subscription = nil
	s.mu.Unlock()

	if sub == nil {
		return nil
	}

	if err := sub.Shutdown(sctx); err != nil {
		if isSubscriptionAlreadyShutdownErr(err) {
			return nil
		}
		return err
	}
	return nil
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

func (s *subscriber) listen(ctx context.Context) {
	logger := util.Log(ctx).
		WithField("name", s.reference).
		WithField("function", "subscription").
		WithField("url", data.RedactURL(s.url))
	logger.Debug("starting to listen for messages")

	var consecutiveReceiveErrors int
	for {
		if ctx.Err() != nil {
			err := s.Stop(ctx)
			if err != nil {
				logger.WithError(err).Error("could not stop subscription")
				return
			}
			logger.Debug("exiting due to canceled context")
			return
		}

		msg, err := s.Receive(detachedTraceContext(ctx))
		if err != nil {
			if ctx.Err() != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
				// Context cancelled or deadline exceeded, loop again to check ctx.Done()
				continue
			}

			// Other errors from Receive are critical for the listener.
			consecutiveReceiveErrors++
			if consecutiveReceiveErrors > subscriberReceiveErrorBackoffMaxConsecutiveErrs {
				consecutiveReceiveErrors = subscriberReceiveErrorBackoffMaxConsecutiveErrs
			}
			logger.WithError(err).Error("could not pull message")

			// Recreate subscription
			s.recreateSubscription(ctx)

			delay := subscriberReceiveErrorBackoffDelay(consecutiveReceiveErrors)
			waitForDelay(ctx, delay)
			continue
		}

		consecutiveReceiveErrors = 0

		// Process the received message. Errors from processing (like job submission failure)
		// will be logged by processReceivedMessage. If it's a critical submission error,
		// it will be returned and will stop the whole application.
		if procErr := s.processReceivedMessage(ctx, msg); procErr != nil {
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
