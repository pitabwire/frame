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
	// closeDrainTimeout bounds the wait for in-flight handlers when Close is
	// given a context without a deadline.
	closeDrainTimeout = 30 * time.Second
	// drainPollInterval is how often Close checks for in-flight handlers.
	drainPollInterval       = 10 * time.Millisecond
	subscriberReopenTimeout = 30 * time.Second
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
	// stopGen counts stops, so an Init that opened its subscription outside
	// the lock can tell that Stop overtook it.
	stopGen uint64
	// runCtx, when set, is the context handlers run on. The manager sets it
	// to its own lifetime context, which only Close cancels, so a cancelled
	// receive context (SIGTERM) stops intake without cancelling handlers or
	// shutting the subscription down before Close drains them. When nil,
	// handlers run on the Init context.
	runCtx context.Context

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

	// openSubscription opens pull subscriptions; tests override it. nil means
	// pubsub.OpenSubscription.
	openSubscription func(ctx context.Context, url string) (*pubsub.Subscription, error)
}

// errSubscriberStopped is returned by an Init that Stop overtook.
var errSubscriberStopped = errors.New("queue: subscriber stopped during Init")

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

// dialSubscription opens a pull subscription. It holds no lock: a broker
// outage can make it slow, and Stop must never wait behind it.
func (s *subscriber) dialSubscription(ctx context.Context) (*pubsub.Subscription, error) {
	if strings.TrimSpace(s.url) == "" {
		return nil, errors.New("subscriber URL cannot be empty")
	}

	open := s.openSubscription
	if open == nil {
		open = pubsub.OpenSubscription
	}
	subs, err := open(ctx, s.url)
	if err != nil {
		// Drivers echo the full URL (credentials included) in their errors.
		return nil, fmt.Errorf("could not open topic subscription: %w", data.DSN(s.url).ScrubError(err))
	}
	return subs, nil
}

// adoptSubscription stores sub unless a subscription is already set, and
// returns sub when it was not adopted so the caller can discard it.
func (s *subscriber) adoptSubscription(sub *pubsub.Subscription) *pubsub.Subscription {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.subscription != nil {
		return sub
	}
	s.subscription = sub
	return nil
}

// discardSubscription shuts down a subscription nobody will use.
func discardSubscription(ctx context.Context, sub *pubsub.Subscription) {
	if sub == nil {
		return
	}
	sctx, cancel := shutdownContext(ctx)
	defer cancel()
	_ = sub.Shutdown(sctx)
}

// initialisedLocked reports whether Init has nothing left to do.
func (s *subscriber) initialisedLocked() bool {
	return s.isInit.Load() && (s.Mode() == DeliveryModePush || s.loadSubscription() != nil)
}

// Init classifies the URL, opens the subscription and starts the listener.
// The open runs outside lifecycleMu so a wedged broker cannot block Stop; an
// Init that Stop overtook discards what it opened and returns
// errSubscriberStopped.
func (s *subscriber) Init(ctx context.Context) error {
	s.lifecycleMu.Lock()
	if s.initialisedLocked() {
		s.lifecycleMu.Unlock()
		return nil
	}

	mode, query, classErr := ClassifySubscriberURL(s.url)
	if classErr != nil {
		s.lifecycleMu.Unlock()
		return classErr
	}
	s.mode.Store(int64(mode))

	if mode == DeliveryModePush {
		defer s.lifecycleMu.Unlock()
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

	stopGen := s.stopGen
	needSub := s.loadSubscription() == nil
	s.lifecycleMu.Unlock()

	var opened *pubsub.Subscription
	if needSub {
		sub, err := s.dialSubscription(ctx)
		if err != nil {
			return err
		}
		opened = sub
	}

	unused, err := s.finishInit(ctx, stopGen, opened)
	discardSubscription(ctx, unused)
	return err
}

// finishInit completes an Init whose subscription was opened outside the lock.
// It returns the subscription to discard, if any.
func (s *subscriber) finishInit(
	ctx context.Context,
	stopGen uint64,
	opened *pubsub.Subscription,
) (*pubsub.Subscription, error) {
	s.lifecycleMu.Lock()
	defer s.lifecycleMu.Unlock()

	if s.stopGen != stopGen {
		return opened, errSubscriberStopped
	}
	if s.initialisedLocked() {
		// A concurrent Init finished first.
		return opened, nil
	}

	var unused *pubsub.Subscription
	if opened != nil {
		unused = s.adoptSubscription(opened)
	}

	if len(s.handlers) > 0 {
		s.startListenerLocked(ctx)
	}

	s.isInit.Store(true)
	return unused, nil
}

// setRunContext sets the context handlers run on; see runCtx.
func (s *subscriber) setRunContext(ctx context.Context) {
	s.lifecycleMu.Lock()
	s.runCtx = ctx
	s.lifecycleMu.Unlock()
}

// startListenerLocked replaces any running listener with a new one. The new
// listener's receive loop is bound to a child of ctx that Stop cancels;
// message handlers run on runCtx (or ctx) so Stop does not abort in-flight
// work.
func (s *subscriber) startListenerLocked(ctx context.Context) {
	s.cancelListenerLocked()

	jobCtx := s.runCtx
	if jobCtx == nil {
		jobCtx = ctx
	}
	lctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	gen := s.listenGen
	s.listenCancel = cancel
	s.listenDone = done

	go func() {
		defer close(done)
		s.listen(jobCtx, lctx, gen)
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
func (s *subscriber) recreateSubscription(ctx, lctx context.Context, gen uint64) {
	log := util.Log(ctx).WithField("subscriber", s.reference)

	if err := s.recreateSubscriptionFor(ctx, lctx, gen); err != nil {
		log.WithError(err).Error("could not recreate subscription, stopping listener")
		s.SendStopError(ctx, err)
	}
}

// recreateSubscriptionFor detaches the failing subscription under the lock,
// then shuts it down and opens a replacement without holding it, so Stop and
// Init never wait on broker I/O. The open is bounded by lctx (cancelled by
// Stop or re-Init) and subscriberReopenTimeout. The replacement is adopted
// only if gen is still current.
func (s *subscriber) recreateSubscriptionFor(ctx, lctx context.Context, gen uint64) error {
	s.lifecycleMu.Lock()
	if gen != s.listenGen || !s.isInit.Load() {
		s.lifecycleMu.Unlock()
		return nil
	}
	s.mu.Lock()
	old := s.subscription
	s.subscription = nil
	s.mu.Unlock()
	s.lifecycleMu.Unlock()

	util.Log(ctx).WithField("subscriber", s.reference).Warn("recreating subscription")

	if old != nil {
		sctx, cancel := shutdownContext(lctx)
		err := old.Shutdown(sctx)
		cancel()
		if err != nil && !isSubscriptionAlreadyShutdownErr(err) && lctx.Err() == nil {
			return err
		}
	}

	octx, cancel := context.WithTimeout(lctx, subscriberReopenTimeout)
	defer cancel()
	sub, err := s.dialSubscription(octx)
	if err != nil {
		if lctx.Err() != nil {
			return nil // stopped or superseded while reopening
		}
		return err
	}

	s.lifecycleMu.Lock()
	if gen == s.listenGen && s.isInit.Load() {
		sub = s.adoptSubscription(sub)
	}
	s.lifecycleMu.Unlock()

	discardSubscription(ctx, sub)
	return nil
}

// stopFromListener runs when listener generation gen exits because its
// receive context ended. Unless Stop or a re-Init has already taken over, it
// retires the listener and, when handlers can no longer run either (ctx
// ended), shuts the subscription down. While ctx is alive the subscription
// is left open for Close, which drains in-flight handlers so their Acks
// still reach the broker.
func (s *subscriber) stopFromListener(ctx context.Context, gen uint64) error {
	s.lifecycleMu.Lock()
	defer s.lifecycleMu.Unlock()

	if gen != s.listenGen {
		return nil
	}
	s.stopGen++
	// This goroutine is the listener, so do not wait for it to exit.
	_ = s.cancelListenerLocked()
	if ctx.Err() == nil {
		return nil
	}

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

// cancelListener ends the listener and returns a channel closed once it has
// exited (nil if none was running). The subscription stays open, so handlers
// already running can still Ack; Stop shuts it down.
func (s *subscriber) cancelListener() <-chan struct{} {
	s.lifecycleMu.Lock()
	defer s.lifecycleMu.Unlock()
	s.stopGen++
	return s.cancelListenerLocked()
}

// waitInFlight waits until no received message is still being handled, or
// ctx ends. ActiveMessages drops only after a handled message is settled, so
// a nil return means every Ack or Nack has been issued.
func (s *subscriber) waitInFlight(ctx context.Context) error {
	if s.metrics.ActiveMessages.Load() <= 0 {
		return nil
	}
	ticker := time.NewTicker(drainPollInterval)
	defer ticker.Stop()
	for s.metrics.ActiveMessages.Load() > 0 {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
	return nil
}

// Stop ends the listener, shuts the subscription down and waits (bounded by
// the shutdown timeout) for the listener goroutine to exit.
func (s *subscriber) Stop(ctx context.Context) error {
	sctx, cancel := shutdownContext(ctx)
	defer cancel()

	s.lifecycleMu.Lock()
	s.stopGen++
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

			s.recreateSubscription(ctx, lctx, gen)

			delay := subscriberReceiveErrorBackoffDelay(consecutiveReceiveErrors)
			waitForDelay(lctx, delay)
			continue
		}

		if lctx.Err() != nil {
			// Received just as the listener was stopped: hand it back.
			nackIfSupported(msg)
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
