package session

import (
	"context"
	"crypto/sha256"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2aclient"
	"github.com/a2aproject/a2a-go/v2/a2apb/v1/pbconv"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	ateapipb "go.ate.dev/substrate/api/ateapi/v1"
	"go.opentelemetry.io/otel/metric/noop"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"k8s.io/apimachinery/pkg/types"

	apiv1 "github.com/kagent-dev/kagent/go/api/gen/kagent/api/v1"
	runtimev1 "github.com/kagent-dev/kagent/go/api/gen/kagent/runtime/v1"
	"github.com/kagent-dev/kagent/go/core/internal/agentstops/agentstopstest"
	"github.com/kagent-dev/kagent/go/core/internal/database"
	"github.com/kagent-dev/kagent/go/core/internal/service/serviceerrors"
	"github.com/kagent-dev/kagent/go/core/internal/service/taskstore"
	"github.com/kagent-dev/kagent/go/core/internal/substrate"
	"github.com/kagent-dev/kagent/go/core/pkg/auth"
)

var stopTestAgent = types.NamespacedName{Namespace: "team-a", Name: "assistant"}

func (a *lifecycleTestActors) ListActorsPage(_ context.Context, atespace string, _ int32, _ string) ([]*ateapipb.Actor, string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	var actors []*ateapipb.Actor
	for _, actor := range a.actors {
		if actor.GetMetadata().GetAtespace() == atespace {
			actors = append(actors, proto.CloneOf(actor))
		}
	}
	return actors, "", nil
}

func (a *lifecycleTestActors) state(session *apiv1.Session) ateapipb.ActorState {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.actors[actorKey("team-a", substrate.ActorName(session.Id))].GetStatus().GetState()
}

// stopTestDialer stands for a runtime. onDial is what it does with a cancellation.
type stopTestDialer struct{ onDial func(context.Context) }

func (d *stopTestDialer) Dial(ctx context.Context, _ *apiv1.Session) (*a2aclient.Client, error) {
	if d.onDial != nil {
		d.onDial(ctx)
	}
	return nil, errors.New("connection closed")
}

type stopTest struct {
	*agentstopstest.Cluster
	store        *lifecycleTestStore
	actors       *lifecycleTestActors
	dialer       *stopTestDialer
	session      *apiv1.Session
	sessions     *Service
	interactions *InteractionService
}

// newStopTest runs a stop worker beside a session that is ready for input.
func newStopTest(t *testing.T) *stopTest {
	t.Helper()
	store, session := lifecycleFixture(t)
	s := &stopTest{
		Cluster: agentstopstest.New(t, "team-a"), store: store, dialer: &stopTestDialer{},
		actors: &lifecycleTestActors{actors: map[string]*ateapipb.Actor{}},
	}
	workflow := NewActorWorkflow(store, s.actors, make(chan struct{}, 1), nil, time.Second, noop.NewMeterProvider())
	var err error
	s.session, err = workflow.Create(t.Context(), session)
	require.NoError(t, err)
	worker := NewStopWorker(store, workflow, s.actors, s.dialer, s.List)
	worker.grace, worker.sweep = 100*time.Millisecond, 50*time.Millisecond
	s.sessions = NewService(store, serviceTestAuthorizer{}, workflow, WithStops(s.List))
	s.interactions = NewInteractionService(store, nil, s.sessions, nil, false, false)
	s.Start(t)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- worker.Start(ctx) }()
	t.Cleanup(func() { cancel(); require.NoError(t, <-done) })
	return s
}

func (s *stopTest) context(t *testing.T) context.Context {
	return auth.AuthSessionTo(t.Context(), serviceTestSession{userID: "alice"})
}

func (s *stopTest) wake(t *testing.T) {
	t.Helper()
	_, err := s.actors.ResumeActor(t.Context(), "team-a", substrate.ActorName(s.session.Id))
	require.NoError(t, err)
}

func (s *stopTest) task(state a2a.TaskState) *a2a.Task {
	message := a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("Read the file."))
	message.ContextID = s.session.ContextId
	task := a2a.NewSubmittedTask(message, message)
	task.Status.State = state
	return task
}

func (s *stopTest) save(t *testing.T, task *a2a.Task) int64 {
	t.Helper()
	hash := sha256.Sum256([]byte(task.ID))
	version, err := s.store.CreateRuntimeTask(t.Context(), s.session.Id, hash[:], task, "")
	require.NoError(t, err)
	return version
}

func (s *stopTest) send(id string) *a2a.SendMessageRequest {
	message := a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("Go on."))
	message.ID, message.ContextID = id, s.session.ContextId
	return &a2a.SendMessageRequest{Message: message}
}

func (s *stopTest) requireAtRest(t *testing.T) {
	t.Helper()
	require.Eventually(t, func() bool {
		left, err := s.store.FenceStoppedSession(t.Context(), s.session.Id)
		return err == nil && left.Settled && s.actors.state(s.session) == ateapipb.ActorState_ACTOR_STATE_SUSPENDED
	}, 10*time.Second, 5*time.Millisecond)
}

func requireStopReason(t *testing.T, err error) {
	t.Helper()
	require.ErrorIs(t, err, a2a.ErrUnsupportedOperation)
	require.Contains(t, err.Error(), "ann@example.com")
	require.Contains(t, err.Error(), "It sends mail.")
}

func TestStopEndsARunningTurn(t *testing.T) {
	for _, obeys := range []bool{true, false} {
		t.Run(map[bool]string{true: "the runtime cancels", false: "the runtime does not answer"}[obeys], func(t *testing.T) {
			s := newStopTest(t)
			s.wake(t)
			task := s.task(a2a.TaskStateWorking)
			version := s.save(t, task)
			s.dialer.onDial = func(ctx context.Context) {
				if !obeys {
					<-ctx.Done()
					return
				}
				cancelled := *task
				cancelled.Status = a2a.TaskStatus{State: a2a.TaskStateCanceled}
				hash := sha256.Sum256([]byte("cancel"))
				version, err := s.store.UpdateSessionTask(ctx, s.session.Id, version, hash[:], &cancelled, &cancelled, "")
				if err == nil {
					_ = s.store.SettleSessionTask(ctx, s.session.Id, string(task.ID), version)
				}
			}
			s.Stop(t, "team-a", "assistant")
			s.requireAtRest(t)
			stored, err := s.store.GetSettledSessionTask(t.Context(), s.session.Id, string(task.ID), nil)
			require.NoError(t, err)
			require.Equal(t, a2a.TaskStateCanceled, stored.Status.State)
			require.NotNil(t, stored.Status.Message, "the turn says why it ended")
			require.Contains(t, stored.Status.Message.Parts[0].Text(), "It sends mail.")

			ctx := s.context(t)
			_, err = s.interactions.PrepareSend(ctx, stopTestAgent, s.send("while-stopped"))
			requireStopReason(t, err)
			_, err = s.sessions.Create(ctx, s.session.Agent.Ref, uuid.NewString(), "")
			require.True(t, serviceerrors.IsCode(err, serviceerrors.CodeFailedPrecondition))
			require.Equal(t, ateapipb.ActorState_ACTOR_STATE_SUSPENDED, s.actors.state(s.session))

			s.Stop(t, "team-a", "")
			prepared, err := s.interactions.PrepareSend(ctx, stopTestAgent, s.send("after"))
			require.NoError(t, err)
			require.Nil(t, prepared.AcceptedTask, "nothing starts by itself")
		})
	}
}

func TestStopKeepsATurnThatWaitsForAPerson(t *testing.T) {
	s := newStopTest(t)
	s.wake(t)
	task := s.task(a2a.TaskStateInputRequired)
	version := s.save(t, task)
	require.NoError(t, s.store.SettleSessionTask(t.Context(), s.session.Id, string(task.ID), version))
	s.Stop(t, "team-a", "assistant")
	s.requireAtRest(t)
	ctx := s.context(t)
	_, stored, err := s.interactions.PrepareTaskSubscription(ctx, stopTestAgent, &a2a.SubscribeToTaskRequest{ID: task.ID})
	require.NoError(t, err, "the stored question is still readable")
	require.Equal(t, a2a.TaskStateInputRequired, stored.Status.State)
	_, _, err = s.interactions.PrepareCancelTask(ctx, stopTestAgent, &a2a.CancelTaskRequest{ID: task.ID})
	requireStopReason(t, err)
	answer := s.send("answer")
	answer.Message.TaskID = task.ID
	_, err = s.interactions.PrepareSend(ctx, stopTestAgent, answer)
	requireStopReason(t, err)
	s.Stop(t, "team-a", "")
	_, err = s.interactions.PrepareSend(ctx, stopTestAgent, answer)
	require.NoError(t, err)
}

func TestStopSuspendsAnActorThatSomethingWoke(t *testing.T) {
	s := newStopTest(t)
	s.Stop(t, "team-a", "assistant")
	s.wake(t)
	s.requireAtRest(t)
	s.Stop(t, "team-a", "other")
	s.wake(t)
	time.Sleep(200 * time.Millisecond)
	require.Equal(t, ateapipb.ActorState_ACTOR_STATE_RUNNING, s.actors.state(s.session), "another agent's stop leaves it alone")
}

func TestStopReleasesASuspensionThatNeverFinished(t *testing.T) {
	s := newStopTest(t)
	s.wake(t)
	task := s.task(a2a.TaskStateCompleted)
	version := s.save(t, task)
	require.NoError(t, s.store.SettleSessionTask(t.Context(), s.session.Id, string(task.ID), version))
	// Another worker's claim, whose suspension failed since the stop held the actor.
	_, err := s.store.ClaimSessionQuiescence(t.Context())
	require.NoError(t, err)
	s.Stop(t, "team-a", "assistant")
	s.requireAtRest(t)
	s.Stop(t, "team-a", "")
	require.NoError(t, s.store.ReserveSessionDispatch(t.Context(), s.session.Id, uuid.New(), "next"))
}

// stopAfterReservation stops the agent between the two checks of a send.
type stopAfterReservation struct {
	*database.Client
	stop func()
}

func (s *stopAfterReservation) ReserveSessionDispatch(ctx context.Context, id string, dispatch uuid.UUID, message string) error {
	err := s.Client.ReserveSessionDispatch(ctx, id, dispatch, message)
	s.stop()
	return err
}

func TestStopAfterTheReservationRevokesIt(t *testing.T) {
	s := newStopTest(t)
	store := &stopAfterReservation{Client: s.store.Client, stop: func() { s.Stop(t, "team-a", "assistant") }}
	_, err := NewInteractionService(store, nil, s.sessions, nil, false, false).PrepareSend(s.context(t), stopTestAgent, s.send("racing"))
	requireStopReason(t, err)
	s.Stop(t, "team-a", "")
	require.NoError(t, s.store.ReserveSessionDispatch(t.Context(), s.session.Id, uuid.New(), "next"), "the refused message holds nothing")
}

func TestStopRefusesAnUpgrade(t *testing.T) {
	s := newStopTest(t)
	s.Stop(t, "team-a", "assistant")
	_, err := s.sessions.Upgrade(s.context(t), s.session.Id)
	require.Equal(t, serviceerrors.CodeFailedPrecondition, serviceerrors.CodeOf(err))
	require.ErrorContains(t, err, "ann@example.com")
}

// A message and a stop at the same moment: whichever comes first, nothing runs after.
func TestStopRacesAMessage(t *testing.T) {
	s := newStopTest(t)
	var accepted, refused atomic.Int32
	for i := range 60 {
		var race sync.WaitGroup
		race.Go(func() {
			time.Sleep(time.Duration(i%12) * time.Millisecond)
			prepared, err := s.interactions.PrepareSend(s.context(t), stopTestAgent, s.send(uuid.NewString()))
			if err != nil {
				refused.Add(1)
				return
			}
			// The gateway dials, which wakes the actor, and the runtime saves the input.
			_, _ = s.actors.ResumeActor(t.Context(), "team-a", substrate.ActorName(s.session.Id))
			task := s.task(a2a.TaskStateWorking)
			hash := sha256.Sum256([]byte(task.ID))
			if _, err := s.store.CreateRuntimeTask(t.Context(), s.session.Id, hash[:], task, prepared.DispatchID.String()); err == nil {
				accepted.Add(1)
			}
		})
		time.Sleep(time.Duration(i%7) * time.Millisecond)
		s.Stop(t, "team-a", "assistant")
		race.Wait()
		s.requireAtRest(t)
		_, err := s.interactions.PrepareSend(s.context(t), stopTestAgent, s.send(uuid.NewString()))
		requireStopReason(t, err)
		s.Stop(t, "team-a", "")
	}
	tasks, _, err := s.store.ListSessionTasks(t.Context(), s.session.Id, "", "", nil, 100, nil)
	require.NoError(t, err)
	require.Len(t, tasks, int(accepted.Load()))
	require.Positive(t, accepted.Load(), "some messages have to come before their stop")
	require.Positive(t, refused.Load(), "some stops have to come before their message")
	t.Logf("accepted %d, refused %d, revoked in flight %d", accepted.Load(), refused.Load(), 60-accepted.Load()-refused.Load())
	for _, task := range tasks {
		require.Equal(t, a2a.TaskStateCanceled, task.Status.State)
	}
}

func TestStopRefusesATaskThatTheRuntimeSavesLate(t *testing.T) {
	s := newStopTest(t)
	tasks := taskstore.NewService(s.store, nil, nil, false)
	tasks.ObeyStops(s.List)
	wire, err := pbconv.ToProtoTask(s.task(a2a.TaskStateWorking))
	require.NoError(t, err)
	request := &runtimev1.TaskStoreServiceCreateTaskRequest{SessionId: s.session.Id, Task: wire}
	ctx := settlementContext(t, s.session)
	s.Stop(t, "team-a", "assistant")
	_, err = tasks.CreateTask(ctx, request)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	s.Stop(t, "team-a", "")
	_, err = tasks.CreateTask(ctx, request)
	require.NoError(t, err)
}

func TestStopKeepsIdleConversations(t *testing.T) {
	s := newStopTest(t)
	expiration, err := NewExpirationWorker(s.store, NewActorWorkflow(s.store, s.actors, make(chan struct{}, 1), nil, time.Second, noop.NewMeterProvider()), time.Nanosecond, time.Minute)
	require.NoError(t, err)
	expiration.ObeyStops(s.List)
	s.Stop(t, "team-a", "assistant")
	require.NoError(t, expiration.expire(t.Context(), s.session.Id, time.Now()))
	_, err = s.store.GetSessionByID(t.Context(), s.session.Id)
	require.NoError(t, err)
	s.Stop(t, "team-a", "")
	require.NoError(t, expiration.expire(t.Context(), s.session.Id, time.Now()))
	_, err = s.store.GetSessionByID(t.Context(), s.session.Id)
	require.ErrorIs(t, err, database.ErrNotFound)
}

func TestNothingStartsBeforeTheStopsAreRead(t *testing.T) {
	store, session := lifecycleFixture(t)
	actors := &lifecycleTestActors{actors: map[string]*ateapipb.Actor{}}
	session, err := NewActorWorkflow(store, actors, make(chan struct{}, 1), nil, time.Second, noop.NewMeterProvider()).Create(t.Context(), session)
	require.NoError(t, err)
	cluster := agentstopstest.New(t, "team-a")
	require.NoError(t, cluster.List.Start(t.Context(), time.Millisecond))
	interactions := NewInteractionService(store, nil, NewService(store, serviceTestAuthorizer{}, nil, WithStops(cluster.List)), nil, false, false)
	s := &stopTest{store: store, session: session}
	_, err = interactions.PrepareSend(s.context(t), stopTestAgent, s.send("early"))
	require.ErrorIs(t, err, a2a.ErrUnsupportedOperation)
	require.Contains(t, err.Error(), "Try again")
	cluster.Publish(t)
	require.Eventually(t, func() bool {
		_, err = interactions.PrepareSend(s.context(t), stopTestAgent, s.send("early"))
		return err == nil
	}, 5*time.Second, 10*time.Millisecond)
}
