package a2agateway

import (
	"context"
	"errors"
	"iter"
	"testing"

	a2atype "github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2aclient"
	"github.com/stretchr/testify/require"

	"github.com/kagent-dev/kagent/go/core/internal/agentstops/agentstopstest"
	"github.com/kagent-dev/kagent/go/core/internal/database"
	sessionsvc "github.com/kagent-dev/kagent/go/core/internal/service/session"
)

// A stop breaks the connection of whoever follows the turn. They get the settled
// task, or the refusal when the runtime never accepted their input.
func TestGatewaySaysThatAStopCutTheTurnOff(t *testing.T) {
	for _, accepted := range []bool{true, false} {
		for _, stream := range []bool{true, false} {
			session := gatewayTestSession()
			ref := session.Agent.Ref
			cluster := agentstopstest.New(t, ref.Namespace).Start(t)
			working := &a2atype.Task{ID: "task", ContextID: session.ContextId, Status: a2atype.TaskStatus{State: a2atype.TaskStateWorking}}
			store := &gatewayTestStore{session: session, task: working}
			reads := 0
			store.settledRead = func() error {
				// The worker settles the task a moment after the connection broke.
				if reads++; reads == 3 {
					store.task = &a2atype.Task{ID: "task", ContextID: session.ContextId, Status: a2atype.TaskStatus{State: a2atype.TaskStateCanceled}}
				}
				return nil
			}
			runtime := brokenRuntime{&gatewayTestRuntime{onSend: func() error {
				cluster.Stop(t, ref.Namespace, ref.Name)
				if accepted {
					store.replay = working
				}
				return a2atype.NewError(a2atype.ErrInternalError, "upstream call failed: broken pipe")
			}}}
			if !accepted {
				store.taskErr = database.ErrNotFound
			}
			authorizer := &gatewayTestAuthorizer{}
			sessions := sessionsvc.NewService(store, authorizer, nil, sessionsvc.WithStops(cluster.List))
			gateway := New(sessionsvc.NewInteractionService(store, gatewayTestAgents{store, authorizer}, sessions, nil, false, false),
				&gatewayTestDialer{client: gatewayTestClient(t, runtime)}, gatewayTestURL)
			var result any
			var err error
			send := func(ctx context.Context) {
				if !stream {
					result, err = gateway.SendMessage(ctx, gatewayTestRequest())
					return
				}
				for event, streamErr := range gateway.SendStreamingMessage(ctx, gatewayTestRequest()) {
					result, err = event, streamErr
				}
			}
			send(gatewayTestContext())
			if accepted {
				require.NoError(t, err)
				require.Equal(t, a2atype.TaskStateCanceled, result.(*a2atype.Task).Status.State)
			} else {
				requireStopped(t, err)
			}
			dials := store.reserveCalls
			store.replay, store.taskErr = nil, database.ErrNotFound
			send(gatewayTestContext())
			requireStopped(t, err)
			require.Equal(t, dials, store.reserveCalls, "a refused message reserves nothing")
		}
	}
}

// brokenRuntime ends both kinds of send with the error of onSend.
type brokenRuntime struct{ *gatewayTestRuntime }

func (r brokenRuntime) SendStreamingMessage(context.Context, a2aclient.ServiceParams, *a2atype.SendMessageRequest) iter.Seq2[a2atype.Event, error] {
	return func(yield func(a2atype.Event, error) bool) { yield(nil, r.onSend()) }
}

func requireStopped(t *testing.T, err error) {
	t.Helper()
	require.ErrorIs(t, err, a2atype.ErrUnsupportedOperation)
	require.Contains(t, err.Error(), "It sends mail.")
	var protocolError *a2atype.Error
	require.True(t, errors.As(err, &protocolError))
}
