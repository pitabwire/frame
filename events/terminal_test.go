package events_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pitabwire/frame/v3"
	"github.com/pitabwire/frame/v3/config"
	"github.com/pitabwire/frame/v3/frametests"
	"github.com/pitabwire/frame/v3/frametests/definition"
	"github.com/stretchr/testify/require"
)

var errRejectedPayload = errors.New("payload rejected")

// rejectingPayload fails to decode, counting each decode attempt.
type rejectingPayload struct{ attempts *atomic.Int64 }

func (p *rejectingPayload) UnmarshalJSON([]byte) error {
	p.attempts.Add(1)
	return errRejectedPayload
}

type undecodableEvent struct{ decodes atomic.Int64 }

func (*undecodableEvent) Name() string                        { return "terminal.undecodable" }
func (e *undecodableEvent) PayloadType() any                  { return &rejectingPayload{attempts: &e.decodes} }
func (*undecodableEvent) Validate(context.Context, any) error { return nil }
func (*undecodableEvent) Execute(context.Context, any) error  { return nil }

type invalidEvent struct{ validations atomic.Int64 }

func (*invalidEvent) Name() string     { return "terminal.invalid" }
func (*invalidEvent) PayloadType() any { return new(string) }
func (e *invalidEvent) Validate(context.Context, any) error {
	e.validations.Add(1)
	return errRejectedPayload
}
func (*invalidEvent) Execute(context.Context, any) error { return nil }

// A delivery whose payload cannot be decoded or fails Validate can never succeed: it
// must be handled once and acked, not redelivered forever. Runs against every queue
// backend the suite provides (in-memory and NATS JetStream, which both redeliver a
// Nack at once).
func (s *EventsTestSuite) TestEventsTerminalFailuresAreNotRedelivered() {
	s.WithTestDependancies(s.T(), func(t *testing.T, dep *definition.DependencyOption) {
		ctx := t.Context()
		cfg := terminalEventsConfig(ctx, t, dep)

		undecodable := &undecodableEvent{}
		invalid := &invalidEvent{}
		ctx, svc := frame.NewService(
			frame.WithName("terminal events"),
			frame.WithConfig(&cfg),
			frame.WithRegisterEvents(undecodable, invalid),
			frametests.WithNoopDriver(),
		)
		require.NoError(t, svc.Run(ctx, ""))
		defer svc.Stop(ctx)

		require.NoError(t, svc.EventsManager().Emit(ctx, undecodable.Name(), map[string]string{"id": "a"}))
		require.NoError(t, svc.EventsManager().Emit(ctx, invalid.Name(), "payload"))

		require.Eventually(t, func() bool {
			return undecodable.decodes.Load() >= 1 && invalid.validations.Load() >= 1
		}, 15*time.Second, 20*time.Millisecond, "both deliveries must reach the handler")

		// Both backends redeliver a Nack immediately, so a nacked message would be
		// handled many times within this window.
		time.Sleep(2 * time.Second)
		require.Equal(t, int64(1), undecodable.decodes.Load(), "an undecodable event must not be redelivered")
		require.Equal(t, int64(1), invalid.validations.Load(), "an invalid event must not be redelivered")
	})
}

func terminalEventsConfig(
	ctx context.Context,
	t *testing.T,
	dep *definition.DependencyOption,
) config.ConfigurationDefault {
	t.Helper()
	cfg, err := config.FromEnv[config.ConfigurationDefault]()
	require.NoError(t, err)
	cfg.EventsQueueName = "terminal_events"

	queueDep := dep.ByIsQueue(ctx)
	if queueDep == nil {
		return cfg
	}
	qDS := queueDep.GetDS(ctx)
	if !qDS.IsNats() {
		cfg.EventsQueueURL = qDS.ExtendPath("svc.frame.internal._terminal").String()
		return cfg
	}
	qDS, err = qDS.WithUser("ant")
	require.NoError(t, err)
	qDS, err = qDS.WithPassword("s3cr3t")
	require.NoError(t, err)
	cfg.EventsQueueURL = qDS.
		ExtendQuery("jetstream", "true").
		ExtendQuery("subject", "svc.frame.internal._terminal").
		ExtendQuery("stream_name", "svc_frame").
		ExtendQuery("stream_subjects", "svc.frame.>").
		ExtendQuery("consumer_durable_name", "svc_frame_internal_terminal").
		ExtendQuery("consumer_filter_subject", "svc.frame.internal._terminal").
		ExtendQuery("consumer_ack_policy", "explicit").
		ExtendQuery("consumer_deliver_policy", "all").
		ExtendQuery("consumer_replay_policy", "instant").
		ExtendQuery("stream_retention", "workqueue").
		ExtendQuery("stream_storage", "file").
		String()
	return cfg
}
