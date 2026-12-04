package events

import (
	"context"
	"errors"
	"testing"

	"github.com/pitabwire/frame/v3/queue"
	"github.com/stretchr/testify/require"
)

type recordPayload struct {
	ID string `json:"id"`
}

type stubEvent struct {
	validateErr error
	executeErr  error
}

func (*stubEvent) Name() string     { return "stub.event" }
func (*stubEvent) PayloadType() any { return &recordPayload{} }

func (e *stubEvent) Validate(context.Context, any) error { return e.validateErr }

func (e *stubEvent) Execute(context.Context, any) error { return e.executeErr }

func TestEventQueueHandler_ClassifiesFailures(t *testing.T) {
	errDB := errors.New("db unavailable")
	errInvalid := errors.New("id is required")
	validHeader := map[string]string{EventHeaderName: "stub.event", "ce-id": "evt-1"}

	cases := []struct {
		name       string
		event      *stubEvent
		header     map[string]string
		payload    string
		wantErr    error
		wantSentry error
		terminal   bool
	}{
		{name: "success", event: &stubEvent{}, header: validHeader, payload: `{"id":"a"}`},
		{
			name: "missing header is a decode failure", event: &stubEvent{},
			header: map[string]string{}, payload: `{"id":"a"}`,
			wantErr: errMissingEventHeader, wantSentry: queue.ErrDecode, terminal: true,
		},
		{
			name: "malformed payload is a decode failure", event: &stubEvent{},
			header: validHeader, payload: `{"id":`,
			wantSentry: queue.ErrDecode, terminal: true,
		},
		{
			name: "wrong payload shape is a decode failure", event: &stubEvent{},
			header: validHeader, payload: `{"id":42}`,
			wantSentry: queue.ErrDecode, terminal: true,
		},
		{
			name: "validation failure is not retryable", event: &stubEvent{validateErr: errInvalid},
			header: validHeader, payload: `{"id":""}`,
			wantErr: errInvalid, wantSentry: queue.ErrNotRetryable, terminal: true,
		},
		{
			name:   "validation failure keeps an explicit decode sentinel",
			event:  &stubEvent{validateErr: errors.Join(queue.ErrDecode, errInvalid)},
			header: validHeader, payload: `{"id":""}`,
			wantErr: errInvalid, wantSentry: queue.ErrDecode, terminal: true,
		},
		{
			name: "transient execute failure stays retryable", event: &stubEvent{executeErr: errDB},
			header: validHeader, payload: `{"id":"a"}`,
			wantErr: errDB,
		},
		{
			name:   "terminal execute failure is passed through",
			event:  &stubEvent{executeErr: errors.Join(queue.ErrNotRetryable, errInvalid)},
			header: validHeader, payload: `{"id":"a"}`,
			wantErr: errInvalid, wantSentry: queue.ErrNotRetryable, terminal: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mgr := NewManager(t.Context(), nil, nil)
			mgr.Add(tc.event)

			err := mgr.Handler().Handle(t.Context(), tc.header, []byte(tc.payload))

			if tc.wantErr == nil && tc.wantSentry == nil {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
			}
			if tc.wantSentry != nil {
				require.ErrorIs(t, err, tc.wantSentry)
			}
			require.Equal(t, tc.terminal, queue.IsTerminal(err))
		})
	}
}

// An unknown event in strict mode stays retryable: a newer replica may handle it
// during a rolling deploy.
func TestEventQueueHandler_UnregisteredStrictEventIsRetryable(t *testing.T) {
	mgr := NewManager(t.Context(), nil, nil)

	err := mgr.Handler().Handle(t.Context(), map[string]string{EventHeaderName: "unknown"}, []byte(`{}`))

	require.ErrorIs(t, err, ErrUnregisteredEvent)
	require.False(t, queue.IsTerminal(err))
}

type nonPointerPayloadEvent struct{ stubEvent }

func (*nonPointerPayloadEvent) PayloadType() any { return recordPayload{} }

// A misdeclared PayloadType is a code bug a deploy fixes: the delivery stays
// retryable instead of being dropped as undecodable.
func TestEventQueueHandler_PayloadTypeBugIsRetryable(t *testing.T) {
	mgr := NewManager(t.Context(), nil, nil)
	mgr.Add(&nonPointerPayloadEvent{})

	err := mgr.Handler().Handle(t.Context(), map[string]string{EventHeaderName: "stub.event"}, []byte(`{"id":"a"}`))

	require.Error(t, err)
	require.False(t, queue.IsTerminal(err))
}

// A Validate failure caused by cancellation (shutdown) did not judge the payload,
// so the delivery stays retryable.
func TestEventQueueHandler_CancelledValidateIsRetryable(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	mgr := NewManager(ctx, nil, nil)
	mgr.Add(&stubEvent{validateErr: context.Canceled})

	err := mgr.Handler().Handle(ctx, map[string]string{EventHeaderName: "stub.event"}, []byte(`{"id":"a"}`))

	require.ErrorIs(t, err, context.Canceled)
	require.False(t, queue.IsTerminal(err))
}
