package queue

import (
	"context"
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
func (s *subscriber) processReceivedMessage(ctx context.Context, msg *pubsub.Message) error {
	job := workerpool.NewJob[any](func(jobCtx context.Context, _ workerpool.JobResultPipe[any]) error {
		var err error
		defer s.metrics.closeMessage(time.Now(), err)

		err = s.processDelivery(jobCtx, msg.Metadata, msg.Body)
		if err != nil {
			msg.Nack()
			return err
		}
		msg.Ack()
		return nil
	})

	submitErr := s.submitWithBackPressure(ctx, job)
	if submitErr != nil {
		msg.Nack()
		if workerpool.IsPoolOverload(submitErr) || ctx.Err() != nil {
			// Still full after waiting, or shutting down: hand the message back for
			// redelivery and keep the listener alive. A busy pool is not a fault.
			util.Log(ctx).
				WithField("name", s.reference).
				WithField("url", data.RedactURL(s.url)).
				WithError(submitErr).
				Warn("worker pool busy, message returned for redelivery")
			s.metrics.closeMessage(time.Now(), submitErr)
			return nil //nolint:nilerr // a busy pool is handled by redelivery, not a listener fault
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

const (
	submitBackoffInitial = 5 * time.Millisecond
	submitBackoffMax     = 250 * time.Millisecond
	submitBackoffFactor  = 2
	// submitMaxWait bounds how long a received message is held while the pool is full,
	// well inside typical ack deadlines, so the broker does not redeliver it meanwhile.
	submitMaxWait = 10 * time.Second
)

// submitWithBackPressure submits job, waiting with back-off while the worker pool is full.
// The listener does not receive further messages while it waits, so a saturated pool
// slows consumption instead of failing it. Returns the overload error if the pool stays
// full for submitMaxWait, or the context error on shutdown.
func (s *subscriber) submitWithBackPressure(ctx context.Context, job workerpool.Job[any]) error {
	err := workerpool.SubmitJob[any](ctx, s.workManager, job)
	if !workerpool.IsPoolOverload(err) {
		return err
	}

	deadline := time.Now().Add(submitMaxWait)
	delay := submitBackoffInitial
	timer := time.NewTimer(delay)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
		}

		err = workerpool.SubmitJob[any](ctx, s.workManager, job)
		if !workerpool.IsPoolOverload(err) || time.Now().After(deadline) {
			return err
		}
		delay = min(delay*submitBackoffFactor, submitBackoffMax)
		timer.Reset(delay)
	}
}

// processDeliverySync runs processDelivery on the worker pool and waits for completion.
// Used by the HTTP push handler so status can be returned on the same request.
func (s *subscriber) processDeliverySync(ctx context.Context, metadata map[string]string, body []byte) error {
	s.storeState(SubscriberStateProcessing)
	s.metrics.LastActivity.Store(time.Now().UnixNano())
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
				select {
				case done <- jobErr:
				default:
				}
			}()
			jobErr = s.processDelivery(jobCtx, metadata, body)
			return jobErr
		},
		0,
	) // retries explicitly 0 — one HTTP request must not multi-execute

	if submitErr := workerpool.SubmitJob[any](ctx, s.workManager, job); submitErr != nil {
		s.metrics.closeMessage(time.Now(), submitErr)
		return submitErr
	}

	select {
	case procErr := <-done:
		s.metrics.closeMessage(time.Now(), procErr)
		return procErr
	case <-ctx.Done():
		s.metrics.closeMessage(time.Now(), ctx.Err())
		return ctx.Err()
	}
}

// ProcessPush implements PushTarget for HTTP push delivery.
func (s *subscriber) ProcessPush(ctx context.Context, metadata map[string]string, body []byte) error {
	return s.processDeliverySync(ctx, metadata, body)
}
