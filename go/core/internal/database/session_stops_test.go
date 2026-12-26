package database

import (
	"testing"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	apiv1 "github.com/kagent-dev/kagent/go/api/gen/kagent/api/v1"
)

func TestSettleStoppedSessionEndsOnlyRunningWork(t *testing.T) {
	const reason = "Agent assistant is stopped."
	for _, test := range []struct {
		name        string
		state, want a2a.TaskState
		published   bool
		claimed     bool
		cut, says   bool
	}{
		{name: "submitted", state: a2a.TaskStateSubmitted, want: a2a.TaskStateCanceled, says: true},
		{name: "working", state: a2a.TaskStateWorking, want: a2a.TaskStateCanceled, says: true},
		{name: "completed before publication", state: a2a.TaskStateCompleted, want: a2a.TaskStateCompleted},
		{name: "cancelled by the runtime", state: a2a.TaskStateCanceled, want: a2a.TaskStateCanceled, published: true},
		{name: "cancelled by the runtime for the stop", state: a2a.TaskStateCanceled, want: a2a.TaskStateCanceled, published: true, cut: true, says: true},
		{name: "suspension that never finished", state: a2a.TaskStateCanceled, want: a2a.TaskStateCanceled, published: true, claimed: true},
		{name: "waits for a person", state: a2a.TaskStateInputRequired, want: a2a.TaskStateInputRequired, published: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := t.Context()
			client := NewClient(setupTestDB(t), "public")
			sessionFixture(t, client, ctx, "team-a", "revision", "assistant", "kagent")
			session, _, err := client.CreateSession(ctx, newSessionRequest(uuid.NewString(), "assistant", "kagent", ""), uuid.NewString())
			require.NoError(t, err)
			session, err = markSessionReady(ctx, client, session.Id, "runtime.example")
			require.NoError(t, err)
			task := newSessionTask(uuid.NewString(), "original input")
			task.ContextID, task.Status.State = session.ContextId, test.state
			version, err := client.CreateRuntimeTask(ctx, session.Id, taskMutationHash("create"), task, "")
			require.NoError(t, err)
			if test.published {
				require.NoError(t, client.SettleSessionTask(ctx, session.Id, string(task.ID), version))
			}
			if test.claimed {
				_, err := client.ClaimSessionQuiescence(ctx)
				require.NoError(t, err)
				require.ErrorIs(t, client.ReserveSessionDispatch(ctx, session.Id, uuid.New(), "next"), ErrDispatchBusy)
			}
			rows, err := client.ListNamespaceSessions(ctx, session.Agent.Ref.Namespace)
			require.NoError(t, err)
			require.Equal(t, []AgentSession{{ID: session.Id, AgentName: "assistant", Atespace: rows[0].Atespace, Busy: true}}, rows)

			fenced, err := client.FenceStoppedSession(ctx, session.Id)
			require.NoError(t, err)
			require.False(t, fenced.Settled)
			var cut []string
			if test.cut {
				cut = []string{string(task.ID)}
			}
			snapshot := &SessionTaskSnapshot{Atespace: "team-a", URI: "s3://snapshots/stopped", Fidelity: "SNAPSHOT_FIDELITY_VOLUMES"}
			require.NoError(t, client.SettleStoppedSession(ctx, session.Id, reason, cut, snapshot))
			stored, err := client.GetSettledSessionTask(ctx, session.Id, string(task.ID), nil)
			require.NoError(t, err)
			require.Equal(t, test.want, stored.Status.State)
			require.Equal(t, "original input", stored.History[0].ID)
			if test.says {
				require.Equal(t, reason, stored.Status.Message.Parts[0].Text())
			} else {
				require.Nil(t, stored.Status.Message)
			}
			row, err := client.ListNamespaceSessions(ctx, session.Agent.Ref.Namespace)
			require.NoError(t, err)
			require.False(t, row[0].Busy)

			fenced, err = client.FenceStoppedSession(ctx, session.Id)
			require.NoError(t, err)
			require.True(t, fenced.Settled)
			_, settled, err := client.GetVersionedSessionTask(ctx, session.Id, string(task.ID))
			require.NoError(t, err)
			require.NoError(t, client.SettleStoppedSession(ctx, session.Id, reason, cut, snapshot), "another replica may settle it too")
			_, again, err := client.GetVersionedSessionTask(ctx, session.Id, string(task.ID))
			require.NoError(t, err)
			require.Equal(t, settled, again)
			require.NoError(t, client.ReserveSessionDispatch(ctx, session.Id, uuid.New(), "next"), "the conversation goes on when the stop is lifted")
		})
	}
}

func TestFenceStoppedSessionRefusesTheInputInFlight(t *testing.T) {
	ctx := t.Context()
	client := NewClient(setupTestDB(t), "public")
	sessionFixture(t, client, ctx, "team-a", "revision", "assistant", "kagent")
	session, _, err := client.CreateSession(ctx, newSessionRequest(uuid.NewString(), "assistant", "kagent", ""), uuid.NewString())
	require.NoError(t, err)
	_, err = client.FenceStoppedSession(ctx, session.Id)
	require.ErrorIs(t, err, ErrConflict, "its creation still runs")
	session, err = markSessionReady(ctx, client, session.Id, "runtime.example")
	require.NoError(t, err)
	dispatch := uuid.New()
	require.NoError(t, client.ReserveSessionDispatch(ctx, session.Id, dispatch, "input"))
	fenced, err := client.FenceStoppedSession(ctx, session.Id)
	require.NoError(t, err)
	require.True(t, fenced.Settled)
	task := newSessionTask(uuid.NewString(), "input")
	task.ContextID = session.ContextId
	_, err = client.CreateRuntimeTask(ctx, session.Id, taskMutationHash("create"), task, dispatch.String())
	require.ErrorIs(t, err, ErrFailedPrecondition)
	_, err = finishSessionOperation(ctx, client, session.Id, apiv1.RuntimeOperation_RUNTIME_OPERATION_DELETE, "")
	require.NoError(t, err)
	_, err = client.FenceStoppedSession(ctx, session.Id)
	require.ErrorIs(t, err, ErrNotFound)
}
