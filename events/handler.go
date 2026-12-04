package events

import (
	"context"
	"errors"
	"fmt"

	"github.com/pitabwire/util"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/pitabwire/frame/v3/internal"
	"github.com/pitabwire/frame/v3/queue"
	"github.com/pitabwire/frame/v3/telemetry"
)

const EventHeaderName = "frame._internal.event.header"

// ErrUnregisteredEvent is returned by the registry lookup when no
// handler is wired for an incoming event name. The queue handler
// translates this into either a Nack-with-error (strict mode, default)
// or a quiet Ack-and-skip (loose mode) depending on the manager's
// configuration. Exporting it lets callers detect the case rather
// than string-match on the error message.
var ErrUnregisteredEvent = errors.New("event not found in registry")

// errMissingEventHeader rejects a delivery that carries no event name.
var errMissingEventHeader = errors.New("missing event header")

// Reasons recorded on the terminal-failure counter.
const (
	terminalReasonMissingHeader = "missing_header"
	terminalReasonDecode        = "decode"
	terminalReasonValidation    = "validation"
)

//nolint:gochecknoglobals // OpenTelemetry instruments are created once per process.
var terminalFailures = telemetry.DimensionlessMeasure(
	"github.com/pitabwire/frame/events",
	"/terminal_failures",
	"Event deliveries rejected permanently (malformed or invalid payload) and acked without redelivery",
)

type eventQueueHandler struct {
	manager Manager
}

// Handle decodes, validates and executes one event delivery.
//
// A delivery that can never succeed (no event header, an undecodable payload,
// or a payload the event's Validate rejects) fails with an error wrapping
// queue.ErrDecode or queue.ErrNotRetryable, so the pull path acks it once
// instead of redelivering it forever and the push path answers 400/422.
// Execute errors are returned unchanged: the event decides whether they are
// terminal.
func (eq *eventQueueHandler) Handle(ctx context.Context, header map[string]string, payload []byte) error {
	eventName := header[EventHeaderName]
	if eventName == "" {
		return terminal(ctx, header, eventName, terminalReasonMissingHeader,
			fmt.Errorf("%w: %w", queue.ErrDecode, errMissingEventHeader))
	}

	eventHandler, err := eq.manager.Get(eventName)
	if err != nil {
		// When the manager is in non-strict mode (the default for
		// shared-stream consumers that intentionally subscribe to a
		// catch-all subject and only care about a subset of events),
		// an unregistered event is acked-and-skipped here so the
		// stream cursor advances without the consumer needing a
		// per-topic Noop handler in application code. Strict mode
		// preserves the legacy "loud nack" behaviour for callers
		// that maintain a closed handler set (a newer replica may
		// know the event during a rolling deploy).
		if !eq.manager.Strict() && errors.Is(err, ErrUnregisteredEvent) {
			util.Log(ctx).
				WithField("event", eventName).
				Debug("Event not in registry — acking (manager loose mode)")
			return nil
		}
		util.Log(ctx).WithError(err).WithField("event", eventName).Error("Event not found in registry")
		return err
	}

	payloadTemplate := eventHandler.PayloadType()

	err = internal.Unmarshal(payload, payloadTemplate)
	if err != nil {
		if internal.IsHolderError(err) {
			// PayloadType is misdeclared: a code bug a deploy fixes, so keep the
			// delivery for the fixed release instead of dropping it.
			util.Log(ctx).WithError(err).WithField("event", eventName).
				Error("Event payload type is not a usable pointer")
			return fmt.Errorf("event %q: payload type: %w", eventName, err)
		}
		return terminal(ctx, header, eventName, terminalReasonDecode,
			fmt.Errorf("event %q: unmarshal payload: %w: %w", eventName, queue.ErrDecode, err))
	}

	err = eventHandler.Validate(ctx, payloadTemplate)
	if err != nil {
		if ctx.Err() != nil {
			// Cancelled mid-Validate (shutdown): the payload was not judged, so
			// keep the delivery retryable.
			return fmt.Errorf("event %q: validate payload: %w", eventName, err)
		}
		if !queue.IsTerminal(err) {
			err = fmt.Errorf("%w: %w", queue.ErrNotRetryable, err)
		}
		return terminal(ctx, header, eventName, terminalReasonValidation,
			fmt.Errorf("event %q: validate payload: %w", eventName, err))
	}

	err = eventHandler.Execute(ctx, payloadTemplate)
	if err != nil {
		util.Log(ctx).WithError(err).WithField("event", eventName).Error("Event execution failed")
		return err
	}

	return nil
}

// terminal logs and counts a delivery that can never succeed and returns err,
// which wraps a queue terminal sentinel.
func terminal(ctx context.Context, header map[string]string, eventName, reason string, err error) error {
	log := util.Log(ctx).
		WithError(err).
		WithField("event", eventName).
		WithField("reason", reason)
	for _, key := range deliveryIDHeaders {
		if v := header[key]; v != "" {
			log = log.WithField(key, v)
		}
	}
	log.Error("event delivery rejected permanently; it will not be redelivered")

	terminalFailures.Add(ctx, 1, metric.WithAttributes(
		attribute.String("event", eventName),
		attribute.String("reason", reason),
	))
	return err
}

// deliveryIDHeaders are the delivery metadata keys that identify a message
// across the supported transports; any present are logged with a terminal
// failure. The pull path additionally logs the broker message id.
//
//nolint:gochecknoglobals // read-only lookup table
var deliveryIDHeaders = []string{
	"ce-id",
	"pubsub.message_id",
	"cloudtasks.task_name",
	"cloudtasks.execution_count",
	"Nats-Msg-Id",
}
