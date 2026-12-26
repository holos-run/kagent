package agentstops_test

import (
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/kagent-dev/kagent/go/core/internal/agentstops"
	"github.com/kagent-dev/kagent/go/core/internal/agentstops/agentstopstest"
	"github.com/kagent-dev/kagent/go/core/internal/service/serviceerrors"
)

func TestNoListStopsNothing(t *testing.T) {
	var list *agentstops.List
	require.NoError(t, list.Check("team-a", "assistant"))
	require.NoError(t, agentstops.ServiceError(list, "team-a", "assistant"))
	require.Nil(t, list.Stopped("team-a", "assistant"))
}

func TestCheckSaysWhoStoppedAnAgent(t *testing.T) {
	cluster := agentstopstest.New(t, "team-a").Start(t)
	require.NoError(t, cluster.List.Check("team-a", "assistant"))
	cluster.Stop(t, "team-a", "assistant")
	err := agentstops.ServiceError(cluster.List, "team-a", "assistant")
	require.True(t, serviceerrors.IsCode(err, serviceerrors.CodeFailedPrecondition))
	for _, part := range []string{"assistant", "ann@example.com", "It sends mail.", "lift"} {
		require.Contains(t, serviceerrors.MessageOf(err), part)
	}
	require.NoError(t, cluster.List.Check("team-a", "other"))
	cluster.Stop(t, "team-a", "")
	require.NoError(t, cluster.List.Check("team-a", "assistant"))
}

func TestAnUnreadListRefusesWork(t *testing.T) {
	cluster := agentstopstest.New(t, "team-a")
	require.NoError(t, cluster.List.Start(t.Context(), 10*time.Millisecond), "startup goes on without the list")
	err := agentstops.ServiceError(cluster.List, "team-a", "assistant")
	require.True(t, serviceerrors.IsCode(err, serviceerrors.CodeUnavailable))
	var stopped *agentstops.Error
	require.True(t, errors.As(err, &stopped))
	require.True(t, stopped.Unknown())
	require.Nil(t, cluster.List.Stopped("team-a", "assistant"))
	cluster.Publish(t)
	require.Eventually(t, func() bool { return cluster.List.Check("team-a", "assistant") == nil }, 5*time.Second, time.Millisecond)
}
