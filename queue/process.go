package queue

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/pitabwire/util"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
	"gocloud.dev/pubsub"

	"github.com/pitabwire/frame/v3/data"
	"github.com/pitabwire/frame/v3/localization"
	"github.com/pitabwire/frame/v3/queue/protocol"
	"github.com/pitabwire/frame/v3/security"
	"github.com/pitabwire/frame/v3/tenancy"
	"github.com/pitabwire/frame/v3/workerpool"
)

// processDelivery runs context enrichment and all handlers for one message.
// It does not touch Ack/Nack or ActiveMessages metrics.
func (s *subscriber) processDelivery(ctx context.Context, metadata map[string]string, body []byte) error {
	if metadata == nil {
		metadata = map[string]string{}
	}

	// Apply claim trust before reconstruction. TrustTenancyOnly strips roles so
	// forged roles=internal cannot disable RLS. TrustAll is the legacy default.
	md := protocol.ApplyClaimTrust(metadata, s.claimTrust)

	// Reconstruct auth claims so storage-layer tenancy (RLS) can filter.
	pCtx := ctx
	authClaim := security.ClaimsFromMap(md)
	if authClaim != nil {
		var ctcOpts []security.ClaimsToContextOption
		if !s.honorInternalSkip {
			ctcOpts = append(ctcOpts, security.WithoutInternalTenancySkip())
		}
		pCtx = authClaim.ClaimsToContext(pCtx, ctcOpts...)
		pCtx = util.SetTenancy(pCtx, authClaim)
		pCtx = tenancy.WithClaims(pCtx, tenancy.ClaimsFromAuth(pCtx, authClaim,
			tenancy.WithHonorInternalSkip(s.honorInternalSkip)))
	}

	// Extract remote span context for linking, not parenting.
	var carrier propagation.MapCarrier = metadata
	extractedCtx := otel.GetTextMapPropagator().Extract(pCtx, carrier)
	remoteSpanCtx := trace.SpanContextFromContext(extractedCtx)

	var spanOpts []trace.SpanStartOption
	spanOpts = append(spanOpts, trace.WithNewRoot())
	if remoteSpanCtx.IsValid() {
		spanOpts = append(spanOpts, trace.WithLinks(trace.Link{SpanContext: remoteSpanCtx}))
	}

	var err error
	pCtx, span := s.tracer.Start(pCtx, "process", spanOpts...)
	defer func() { s.tracer.End(pCtx, span, err) }()

	languages := localization.FromMap(metadata)
	if len(languages) > 0 {
		pCtx = localization.ToContext(pCtx, languages)
	}

	for _, worker := range s.handlers {
		err = worker.Handle(pCtx, metadata, body)
		if err != nil {
			util.Log(pCtx).
				WithField("name", s.reference).
				WithField("function", "processDelivery").
				WithField("url", data.RedactURL(s.url)).
				WithError(err).
				Warn("could not handle message")
			return err
		}
	}
	return nil
}

// processReceivedMessage is the pull-path entry: submit job, Ack/Nack inside.
// The job runs on ctx; stop (the listener being stopped) only abandons a
// submission still waiting on a full pool.
func (s *subscriber) processReceivedMessage(ctx context.Context, stop <-chan struct{}, msg *pubsub.Message) error {
	job := workerpool.NewJob[any](func(jobCtx context.Context, _ workerpool.JobResultPipe[any]) error {
		return s.runPulledMessage(jobCtx, msg)
	})

	submitErr := s.submitWithBackPressure(ctx, stop, job)
	if submitErr != nil {
		nackIfSupported(msg)
		if ctx.Err() != nil || errors.Is(submitErr, errListenerStopped) {
			// Shutting down while the pool was full: hand the message back and let the
			// listener exit through its own context check.
			s.metrics.closeMessage(time.Now(), submitErr)
			return nil //nolint:nilerr // shutdown, not a listener fault
		}
		logger := util.Log(ctx).
			WithField("name", s.reference).
			WithField("function", "processReceivedMessage").
			WithField("url", data.RedactURL(s.url))
		logger.WithError(submitErr).Error("could not process message, failed to submit job")
		s.metrics.closeMessage(time.Now(), submitErr)
		return submitErr
	}

	return nil
}

// errListenerStopped reports a submission abandoned because Stop ended the listener.
var errListenerStopped = errors.New("queue: listener stopped")

// runPulledMessage handles one pulled message on the worker pool and settles it.
func (s *subscriber) runPulledMessage(ctx context.Context, msg *pubsub.Message) error {
	var err error
	start := time.Now()
	// A closure, so the error is read when the job ends, not when the defer is set.
	defer func() { s.metrics.closeMessage(start, err) }()

	err = s.processDelivery(ctx, msg.Metadata, msg.Body)
	if err != nil {
		if IsTerminal(err) {
			// Redelivery cannot succeed, and a broker without MaxDeliver (or one that
			// redelivers a Nack at once) would hand the message back forever. Ack it to
			// end its deliveries; the handler owns recording the failure.
			util.Log(ctx).
				WithField("name", s.reference).
				WithField("function", "runPulledMessage").
				WithField("url", data.RedactURL(s.url)).
				WithField("message_id", msg.LoggableID).
				WithError(err).
				Error("message failed permanently; acked so it is not redelivered")
			msg.Ack()
			return err
		}
		nackIfSupported(msg)
		return err
	}
	msg.Ack()
	return nil
}

// nackIfSupported hands msg back for redelivery. Drivers that cannot Nack
// (core NATS) panic on Nack; their messages are left unacked instead.
func nackIfSupported(msg *pubsub.Message) {
	if msg.Nackable() {
		msg.Nack()
	}
}

const (
	submitBackoffInitial = 5 * time.Millisecond
	submitBackoffMax     = 250 * time.Millisecond
	submitBackoffFactor  = 2
)

// submitWithBackPressure submits job, waiting with back-off for as long as the worker pool
// stays full and ctx is alive. The caller receives nothing more while it waits, so a
// saturated pool slows consumption instead of failing it.
//
// It never gives up on its own: handing the message back (Nack) would count as a delivery
// attempt, and under sustained overload messages would reach MaxDeliver or the
// dead-letter queue without ever being processed. A message held past its ack deadline
// (GCP Pub/Sub's default is 10s, a JetStream consumer's ack_wait 30s) may be redelivered
// meanwhile, which at-least-once handlers already tolerate. Returns ctx's error on
// shutdown, errListenerStopped once stop is closed, or any submit error other than a
// full pool. A nil stop never fires.
func (s *subscriber) submitWithBackPressure(
	ctx context.Context,
	stop <-chan struct{},
	job workerpool.Job[any],
) error {
	err := workerpool.SubmitJob[any](ctx, s.workManager, job)
	if !workerpool.IsPoolOverload(err) {
		return err
	}

	delay := submitBackoffInitial
	timer := time.NewTimer(delay)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-stop:
			return errListenerStopped
		case <-timer.C:
		}

		err = workerpool.SubmitJob[any](ctx, s.workManager, job)
		if !workerpool.IsPoolOverload(err) {
			return err
		}
		delay = min(delay*submitBackoffFactor, submitBackoffMax)
		timer.Reset(delay)
	}
}

// processDeliverySync runs processDelivery on the worker pool and waits for completion.
// Used by the HTTP push handler so status can be returned on the same request.
//
// The message counts as in flight (ActiveMessages) until the job itself ends,
// not until the request stops waiting: a job outlives a request whose context
// ends, and Close must wait for it before stopping the publishers it may use.
func (s *subscriber) processDeliverySync(ctx context.Context, metadata map[string]string, body []byte) error {
	s.storeState(SubscriberStateProcessing)
	start := time.Now()
	s.metrics.LastActivity.Store(start.UnixNano())
	s.metrics.ActiveMessages.Add(1)

	defer func() {
		s.storeState(SubscriberStateWaiting)
	}()

	done := make(chan error, 1)
	job := workerpool.NewJobWithRetry[any](
		func(jobCtx context.Context, _ workerpool.JobResultPipe[any]) error {
			var jobErr error
			defer func() {
				if rec := recover(); rec != nil {
					jobErr = fmt.Errorf("queue: handler panic: %v", rec)
				}
				s.metrics.closeMessage(start, jobErr)
				done <- jobErr // buffered, and the only send
			}()
			jobErr = s.processDelivery(jobCtx, metadata, body)
			return jobErr
		},
		0,
	) // retries explicitly 0 — one HTTP request must not multi-execute

	// Wait for capacity like the pull path; the request's context bounds the wait.
	if submitErr := s.submitWithBackPressure(ctx, nil, job); submitErr != nil {
		s.metrics.closeMessage(start, submitErr)
		return submitErr
	}

	select {
	case procErr := <-done:
		return procErr
	case <-ctx.Done():
		// The job keeps running and settles the metrics when it ends.
		return ctx.Err()
	}
}

// ProcessPush implements PushTarget for HTTP push delivery. It rejects
// deliveries once the subscriber is stopped (Close shut it down, or it was
// never initialised); the pusher retries them elsewhere or later.
//
// During Close, deliveries that arrive after the pull listeners are stopped
// but before the subscriptions are shut down are still processed and counted
// in the drain. Service.Stop shuts the HTTP server down before closing the
// queue manager, so this window only matters when Close is called directly
// while push traffic is still being served.
func (s *subscriber) ProcessPush(ctx context.Context, metadata map[string]string, body []byte) error {
	if !s.Initiated() {
		return ErrSubscriberNotRunning
	}
	return s.processDeliverySync(ctx, metadata, body)
}
