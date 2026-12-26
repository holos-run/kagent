package database

import (
	"context"
	"fmt"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/jackc/pgx/v5"

	apia2a "github.com/kagent-dev/kagent/go/api/a2a"
	apiv1 "github.com/kagent-dev/kagent/go/api/gen/kagent/api/v1"
)

// AgentSession names a ready session of an Agent and where its actor is. Busy says
// that the store holds work of it that has not settled: a dispatch, an active task,
// or a result, suspension or cleanup that is still pending.
type AgentSession struct {
	ID        string
	AgentName string
	Atespace  string
	Busy      bool
}

// ListNamespaceSessions returns the ready sessions of a namespace's Agents that no
// lifecycle operation owns, by every creator. Only the control plane may call it.
func (c *Client) ListNamespaceSessions(ctx context.Context, namespace string) ([]AgentSession, error) {
	rows, err := queryMany(ctx, c.db, `
		SELECT i.id::text AS id, r.agent_name, r.actor_template_atespace AS atespace,
		    COALESCE(i.dispatch_expires_at > clock_timestamp(), FALSE)
		    OR s.quiescence_requested_at IS NOT NULL
		    OR EXISTS (SELECT 1 FROM session_task t WHERE t.history_id = i.history_id
		        AND t.state IN ('TASK_STATE_SUBMITTED', 'TASK_STATE_WORKING'))
		    OR EXISTS (SELECT 1 FROM session_task_event e WHERE e.history_id = i.history_id
		        AND (NOT e.published OR e.quiescence_pending)) AS busy
		FROM session_record i JOIN session s ON s.id = i.id
		JOIN agent_runtime_revision r ON r.revision = i.prepared_revision
		WHERE r.namespace = $1 AND i.state = 'RUNTIME_STATE_READY' AND i.operation = 'RUNTIME_OPERATION_NONE'
		ORDER BY i.id
	`, pgx.RowToStructByName[AgentSession], namespace)
	if err != nil {
		return nil, fmt.Errorf("list the Sessions of namespace %s: %w", namespace, err)
	}
	return rows, nil
}

// StoppedSession is a session that takes no input until its Agent's stop is lifted.
type StoppedSession struct {
	Session *apiv1.Session
	// ActiveTasks are the tasks that the runtime may still work on.
	ActiveTasks []string
	// Settled says that the store holds no unfinished work of the session.
	Settled bool
}

// FenceStoppedSession revokes the session's dispatch, so that the runtime cannot
// accept an input that it did not save before, and returns the work that is left.
// It returns ErrConflict while a lifecycle operation owns the session.
func (c *Client) FenceStoppedSession(ctx context.Context, sessionID string) (*StoppedSession, error) {
	result := &StoppedSession{}
	err := c.withTx(ctx, func(tx pgx.Tx) error {
		row, err := lockReadySession(ctx, tx, sessionID)
		if err != nil {
			return err
		}
		if result.Session, err = toSession(row); err != nil {
			return err
		}
		if err := execSQL(ctx, tx, `
			UPDATE session SET dispatch_id = NULL, dispatch_expires_at = NULL WHERE id = $1 AND dispatch_id IS NOT NULL
		`, row.ID); err != nil {
			return err
		}
		result.ActiveTasks, err = queryMany(ctx, tx, `
			SELECT id FROM session_task WHERE history_id = $1
			    AND state IN ('TASK_STATE_SUBMITTED', 'TASK_STATE_WORKING') ORDER BY position
		`, pgx.RowTo[string], row.HistoryID)
		if err != nil {
			return err
		}
		pending, err := queryOne(ctx, tx, `
			SELECT EXISTS (SELECT 1 FROM session_task_event WHERE history_id = $1 AND (NOT published OR quiescence_pending))
			    OR EXISTS (SELECT 1 FROM session WHERE history_id = $1 AND quiescence_requested_at IS NOT NULL)
		`, pgx.RowTo[bool], row.HistoryID)
		result.Settled = !pending && len(result.ActiveTasks) == 0
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("fence stopped Session %s: %w", sessionID, err)
	}
	return result, nil
}

// SettleStoppedSession ends the work that suspending a stopped Agent's actor cut
// off. It publishes the results that the runtime saved, cancels each task that is
// still active with reason as its last message, and retires pending suspensions,
// so that the session takes its next message once the stop is lifted. Tasks that
// wait for a person keep waiting. The tasks in cut are the ones that the caller asked
// the runtime to cancel. One that the runtime cancelled without a word gets reason as
// its last message too, so that its person sees why it ended. The caller has
// confirmed that the actor is suspended or absent; snapshot is its last snapshot, or
// nil without one.
func (c *Client) SettleStoppedSession(ctx context.Context, sessionID, reason string, cut []string, snapshot *SessionTaskSnapshot) error {
	err := c.withTx(ctx, func(tx pgx.Tx) error {
		row, err := lockReadySession(ctx, tx, sessionID)
		if err != nil {
			return err
		}
		if err := publishSavedSessionResults(ctx, tx, row); err != nil {
			return err
		}
		type boundary struct {
			TaskID   string
			Sequence int64
		}
		boundaries, err := queryMany(ctx, tx, `
			SELECT task_id, sequence FROM session_task_event WHERE history_id = $1 AND quiescence_pending
		`, pgx.RowToStructByName[boundary], row.HistoryID)
		if err != nil {
			return err
		}
		type activeTask struct {
			Data    []byte
			Pending [][]byte
		}
		tasks, err := queryMany(ctx, tx, `
			SELECT t.data,
			    ARRAY(SELECT e.data FROM session_task_event e
			      WHERE e.history_id = t.history_id AND e.task_id = t.id AND e.sequence > t.projected_sequence
			        AND e.message_id IS NULL AND e.published ORDER BY e.sequence) AS pending
			FROM session_task t WHERE t.history_id = $1 AND (t.state IN ('TASK_STATE_SUBMITTED', 'TASK_STATE_WORKING')
			    OR t.state = 'TASK_STATE_CANCELED' AND t.id = ANY($2))
		`, pgx.RowToStructByName[activeTask], row.HistoryID, cut)
		if err != nil {
			return err
		}
		for _, active := range tasks {
			task, err := currentSessionTask(active.Data, active.Pending)
			if err != nil {
				return err
			}
			ended := task.Status.State == a2a.TaskStateCanceled
			if ended && task.Status.Message != nil {
				continue
			}
			task.Status = a2a.TaskStatus{State: a2a.TaskStateCanceled, Timestamp: new(time.Now().UTC()),
				Message: a2a.NewMessage(a2a.MessageRoleAgent, a2a.NewTextPart(reason))}
			apia2a.SetTimelinePosition(task.Status.Message, *task.Status.Timestamp)
			event := &a2a.TaskStatusUpdateEvent{TaskID: task.ID, ContextID: task.ContextID, Status: task.Status}
			if err := storeSessionTaskEvent(ctx, tx, row, task, event, false); err != nil {
				return err
			}
			if ended {
				// Its end was published before, and this only says why.
				continue
			}
			version, err := taskVersion(ctx, tx, row.HistoryID, string(task.ID))
			if err != nil {
				return err
			}
			if err := publishPushBoundary(ctx, tx, row.HistoryID, string(task.ID), version, task); err != nil {
				return err
			}
			boundaries = append(boundaries, boundary{TaskID: string(task.ID), Sequence: version})
		}
		if snapshot != nil {
			for _, settled := range boundaries {
				if err := recordTaskSnapshot(ctx, tx, row.HistoryID, settled.TaskID, settled.Sequence, snapshot); err != nil {
					return err
				}
			}
		}
		return clearSessionQuiescence(ctx, tx, row)
	})
	if err != nil {
		return fmt.Errorf("settle stopped Session %s: %w", sessionID, err)
	}
	return nil
}

// lockReadySession locks a session that no lifecycle operation owns.
func lockReadySession(ctx context.Context, tx pgx.Tx, sessionID string) (sessionRow, error) {
	row, err := lockSession(ctx, tx, sessionID)
	if err != nil {
		return row, notFoundOr(err)
	}
	if row.State == "RUNTIME_STATE_DELETED" {
		return row, ErrNotFound
	}
	if row.State != "RUNTIME_STATE_READY" || row.Operation != "RUNTIME_OPERATION_NONE" {
		return row, ErrConflict
	}
	return row, nil
}
