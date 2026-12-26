package session

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2aclient"
	ateapipb "go.ate.dev/substrate/api/ateapi/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/client-go/util/workqueue"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	apiv1 "github.com/kagent-dev/kagent/go/api/gen/kagent/api/v1"
	"github.com/kagent-dev/kagent/go/core/internal/agentstops"
	"github.com/kagent-dev/kagent/go/core/internal/database"
	"github.com/kagent-dev/kagent/go/core/internal/substrate"
	"github.com/kagent-dev/kagent/go/core/pkg/auth"
	"github.com/kagent-dev/kagent/go/pkg/logging"
)

const (
	// stopGrace is how long a runtime gets to cancel its own turn before its actor
	// is suspended anyway.
	stopGrace = time.Second
	// stopSweep is how often the actors of a namespace with a stop are looked at
	// again, for one that something else woke.
	stopSweep = 5 * time.Second
	// stopAttempt bounds one attempt to stop a session.
	stopAttempt = 30 * time.Second
	stopWorkers = 16
)

type stopStore interface {
	GetSessionByID(context.Context, string) (*apiv1.Session, error)
	ListNamespaceSessions(context.Context, string) ([]database.AgentSession, error)
	FenceStoppedSession(context.Context, string) (*database.StoppedSession, error)
	SettleStoppedSession(context.Context, string, string, []string, *database.SessionTaskSnapshot) error
}

type actorLister interface {
	ListActorsPage(ctx context.Context, atespace string, pageSize int32, pageToken string) ([]*ateapipb.Actor, string, error)
}

// StopWorker ends the work of Agents that are stopped. It cancels the running turn
// of each of their sessions, suspends the actor whether or not the runtime obeyed,
// and settles the turn in the store. It needs nothing from the harness.
//
// Every replica runs it, each after its own list changed: a replica that forwards
// an input checked its list after it reserved the dispatch, so its own worker finds
// that dispatch. Concurrent attempts are harmless.
type StopWorker struct {
	store    stopStore
	workflow *ActorWorkflow
	actors   actorLister
	dialer   runtimeDialer
	stops    *agentstops.List
	grace    time.Duration
	sweep    time.Duration

	namespaces workqueue.TypedRateLimitingInterface[string]
	sessions   workqueue.TypedRateLimitingInterface[string]
}

type runtimeDialer interface {
	Dial(context.Context, *apiv1.Session) (*a2aclient.Client, error)
}

var _ manager.Runnable = (*StopWorker)(nil)
var _ manager.LeaderElectionRunnable = (*StopWorker)(nil)
var _ stopStore = (*database.Client)(nil)

// NewStopWorker follows the list, which must not have started.
func NewStopWorker(store stopStore, workflow *ActorWorkflow, actors actorLister, dialer runtimeDialer, list *agentstops.List) *StopWorker {
	limiter := func() workqueue.TypedRateLimiter[string] {
		return workqueue.NewTypedItemExponentialFailureRateLimiter[string](100*time.Millisecond, stopSweep)
	}
	w := &StopWorker{
		store: store, workflow: workflow, actors: actors, dialer: dialer, stops: list, grace: stopGrace, sweep: stopSweep,
		namespaces: workqueue.NewTypedRateLimitingQueue(limiter()),
		sessions:   workqueue.NewTypedRateLimitingQueue(limiter()),
	}
	list.OnChange(w.namespaces.Add)
	return w
}

func (*StopWorker) NeedLeaderElection() bool { return false }

func (w *StopWorker) Start(ctx context.Context) error {
	ctx = auth.AuthSessionTo(ctx, auth.ControlPlaneSession{})
	var workers sync.WaitGroup
	for range 4 {
		workers.Go(func() { drain(ctx, w.namespaces, "namespace", w.scan) })
	}
	for range stopWorkers {
		workers.Go(func() { drain(ctx, w.sessions, "session", w.stop) })
	}
	<-ctx.Done()
	w.namespaces.ShutDown()
	w.sessions.ShutDown()
	workers.Wait()
	return nil
}

// drain handles queue items until shutdown, and retries the ones that fail.
func drain(ctx context.Context, queue workqueue.TypedRateLimitingInterface[string], what string, handle func(context.Context, string) error) {
	for {
		key, shutdown := queue.Get()
		if shutdown {
			return
		}
		attempt, cancel := context.WithTimeout(ctx, stopAttempt)
		err := handle(attempt, key)
		cancel()
		switch {
		case err == nil:
			queue.Forget(key)
		case ctx.Err() == nil:
			// Lifecycle work and an actor that is just waking up are ordinary.
			if queue.NumRequeues(key) > 5 {
				logging.FromContext(ctx).ErrorContext(ctx, "end the work of stopped agents", "step", what, "key", key, "error", err)
			}
			queue.AddRateLimited(key)
		}
		queue.Done(key)
	}
}

// scan queues each session of a namespace's stopped Agents that has unsettled work or
// whose actor is not at rest, and looks again while the namespace has a stop.
func (w *StopWorker) scan(ctx context.Context, namespace string) error {
	if !w.stops.Holds(namespace) {
		return nil
	}
	rows, err := w.store.ListNamespaceSessions(ctx, namespace)
	if err != nil {
		return err
	}
	idle := map[string][]database.AgentSession{}
	for _, row := range rows {
		switch {
		case w.stops.Stopped(namespace, row.AgentName) == nil:
		case row.Busy:
			w.sessions.Add(row.ID)
		default:
			idle[row.Atespace] = append(idle[row.Atespace], row)
		}
	}
	for atespace, sessions := range idle {
		awake, err := w.awakeActors(ctx, atespace)
		if err != nil {
			return err
		}
		for _, session := range sessions {
			if awake[substrate.ActorName(session.ID)] {
				w.sessions.Add(session.ID)
			}
		}
	}
	w.namespaces.AddAfter(namespace, w.sweep)
	return nil
}

func (w *StopWorker) awakeActors(ctx context.Context, atespace string) (map[string]bool, error) {
	awake := map[string]bool{}
	for token := ""; ; {
		actors, next, err := w.actors.ListActorsPage(ctx, atespace, 1000, token)
		if err != nil {
			return nil, fmt.Errorf("list the actors of %s: %w", atespace, err)
		}
		for _, actor := range actors {
			if !atRest(actor.GetStatus().GetState()) {
				awake[actor.GetMetadata().GetName()] = true
			}
		}
		if token, err = substrate.AdvancePageToken(token, next); err != nil || token == "" {
			return awake, err
		}
	}
}

// atRest reports a state in which an actor runs nothing and nothing is on its way to.
func atRest(state ateapipb.ActorState) bool {
	switch state {
	case ateapipb.ActorState_ACTOR_STATE_SUSPENDED, ateapipb.ActorState_ACTOR_STATE_CRASHED,
		ateapipb.ActorState_ACTOR_STATE_DELETING, ateapipb.ActorState_ACTOR_STATE_REVERTING:
		return true
	default:
		return false
	}
}

// stop brings one session to rest. An error keeps it in the queue.
func (w *StopWorker) stop(ctx context.Context, sessionID string) error {
	session, err := w.store.GetSessionByID(ctx, sessionID)
	if errors.Is(err, database.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	ref := session.GetAgent().GetRef()
	stopped := w.stops.Stopped(ref.GetNamespace(), ref.GetName())
	if stopped == nil {
		return nil
	}
	fenced, err := w.store.FenceStoppedSession(ctx, sessionID)
	if errors.Is(err, database.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	state, snapshot, err := w.workflow.actorAtRest(ctx, fenced.Session)
	if err != nil {
		return err
	}
	switch state {
	case ateapipb.ActorState_ACTOR_STATE_CRASHED, ateapipb.ActorState_ACTOR_STATE_REVERTING, ateapipb.ActorState_ACTOR_STATE_DELETING:
		// It runs nothing, and the recovery of its crash settles the turn.
		return nil
	case ateapipb.ActorState_ACTOR_STATE_UNSPECIFIED, ateapipb.ActorState_ACTOR_STATE_SUSPENDED:
	default:
		if state == ateapipb.ActorState_ACTOR_STATE_RUNNING {
			w.cancel(ctx, fenced)
		}
		if snapshot, err = w.workflow.Quiesce(ctx, fenced.Session); err != nil {
			return err
		}
		// The runtime may have saved a result since the first look.
		fenced.Settled = false
		logging.FromContext(ctx).InfoContext(ctx, "suspended the session of a stopped agent", "session_id", sessionID, "agent", ref.GetNamespace()+"/"+ref.GetName(), "active_tasks", len(fenced.ActiveTasks))
	}
	if fenced.Settled {
		return nil
	}
	return w.store.SettleStoppedSession(ctx, sessionID, stopped.Error(), fenced.ActiveTasks, snapshot)
}

// cancel asks the runtime to end its active tasks, so that a harness that can end a
// turn cleanly does. It waits only for the grace period.
func (w *StopWorker) cancel(ctx context.Context, session *database.StoppedSession) {
	if len(session.ActiveTasks) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, w.grace)
	defer cancel()
	client, err := w.dialer.Dial(ctx, session.Session)
	if err == nil {
		defer client.Destroy() //nolint:errcheck // The actor is suspended next.
		for _, id := range session.ActiveTasks {
			_, cancelErr := client.CancelTask(ctx, &a2a.CancelTaskRequest{ID: a2a.TaskID(id)})
			err = errors.Join(err, cancelErr)
		}
	}
	if err != nil {
		logging.FromContext(ctx).InfoContext(ctx, "the runtime of a stopped agent did not cancel its turn in time", "session_id", session.Session.GetId(), "error", err)
	}
}

// actorAtRest reads the state of the session's actor, and its last snapshot when it is
// suspended. An actor that does not exist has the unspecified state.
func (w *ActorWorkflow) actorAtRest(ctx context.Context, session *apiv1.Session) (ateapipb.ActorState, *database.SessionTaskSnapshot, error) {
	revision, err := w.store.GetRuntimeRevision(ctx, session.GetPreparedRevision())
	if err != nil {
		return 0, nil, fmt.Errorf("load prepared revision: %w", err)
	}
	actor, err := w.actors.GetActor(ctx, revision.ActorTemplateAtespace, substrate.ActorName(session.GetId()))
	if status.Code(err) == codes.NotFound {
		return ateapipb.ActorState_ACTOR_STATE_UNSPECIFIED, nil, nil
	}
	if err != nil {
		return 0, nil, err
	}
	if err := w.verifyActor(ctx, session, revision, actor); err != nil {
		return 0, nil, err
	}
	state := actor.GetStatus().GetState()
	if state == ateapipb.ActorState_ACTOR_STATE_UNSPECIFIED {
		return 0, nil, fmt.Errorf("actor of Session %s has no state", session.GetId())
	}
	snapshot := substrate.LatestActorSnapshot(actor)
	if state != ateapipb.ActorState_ACTOR_STATE_SUSPENDED || substrate.SnapshotURI(snapshot) == "" {
		return state, nil, nil
	}
	return state, &database.SessionTaskSnapshot{
		Atespace: revision.ActorTemplateAtespace, URI: substrate.SnapshotURI(snapshot), Fidelity: snapshot.GetFidelity().String(),
	}, nil
}
