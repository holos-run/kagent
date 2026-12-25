package a2agateway

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	a2atype "github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2aclient"
	"github.com/stretchr/testify/require"

	apiv1 "github.com/kagent-dev/kagent/go/api/gen/kagent/api/v1"
	"github.com/kagent-dev/kagent/go/core/internal/namespaceauth"
	"github.com/kagent-dev/kagent/go/core/pkg/auth"
)

// groupPolicy applies a policy file to the test's caller as a member of one group.
type groupPolicy struct {
	*namespaceauth.Authorizer
	group string
}

func (g groupPolicy) Check(ctx context.Context, principal auth.Principal, verb auth.Verb, resource auth.Resource) error {
	principal.Claims = map[string]any{"groups": []string{g.group}}
	return g.Authorizer.Check(ctx, principal, verb, resource)
}

func newGroupPolicy(t *testing.T, group string) groupPolicy {
	t.Helper()
	path := filepath.Join(t.TempDir(), "authorization.yaml")
	require.NoError(t, os.WriteFile(path, []byte("namespaces: {team-a: {change: [editors], use: [viewers]}, team-b: [others]}"), 0o600))
	authorizer, err := namespaceauth.NewAuthorizer(path, 0)
	require.NoError(t, err)
	return groupPolicy{Authorizer: authorizer, group: group}
}

func TestViewerTalksToAnAgentAcrossTransports(t *testing.T) {
	for _, protocol := range []a2atype.TransportProtocol{a2atype.TransportProtocolJSONRPC, a2atype.TransportProtocolGRPC} {
		type fixture struct {
			store     *gatewayTestStore
			transport a2aclient.Transport
			params    a2aclient.ServiceParams
			tenant    string
		}
		setUp := func(t *testing.T, group string) fixture {
			t.Helper()
			store := &gatewayTestStore{created: map[string]*apiv1.Session{}}
			gateway := newTestGateway(store, newGroupPolicy(t, group), &gatewayTestDialer{client: gatewayTestClient(t, &gatewayTestRuntime{})}, "")
			f := fixture{
				store:     store,
				transport: newGatewayTestTransport(t, startCoreTestServer(t, gateway, nil), protocol),
				params:    a2aclient.ServiceParams{a2atype.SvcParamVersion: {string(a2atype.Version)}, "authorization": {"Bearer valid"}},
			}
			if protocol == a2atype.TransportProtocolGRPC {
				f.tenant = gatewayTestAgent
			}
			return f
		}
		send := func(t *testing.T, f fixture, contextID string, push *a2atype.PushConfig) (*a2atype.Task, error) {
			t.Helper()
			message := a2atype.NewMessage(a2atype.MessageRoleUser, a2atype.NewTextPart("hello"))
			message.ContextID = contextID
			result, err := f.transport.SendMessage(t.Context(), f.params, &a2atype.SendMessageRequest{
				Tenant: f.tenant, Message: message, Config: &a2atype.SendMessageConfig{ReturnImmediately: true, PushConfig: push},
			})
			if err != nil {
				return nil, err
			}
			f.store.task = result.(*a2atype.Task)
			return f.store.task, nil
		}

		t.Run(string(protocol)+"/Given a viewer, when they start, read and continue a conversation, assert that each is allowed", func(t *testing.T) {
			f := setUp(t, "viewers")
			first, err := send(t, f, "", nil)
			require.NoError(t, err)
			_, err = f.transport.GetTask(t.Context(), f.params, &a2atype.GetTaskRequest{Tenant: f.tenant, ID: first.ID})
			require.NoError(t, err)
			second, err := send(t, f, first.ContextID, nil)
			require.NoError(t, err)
			require.Equal(t, first.ContextID, second.ContextID)
			require.Len(t, f.store.created, 1)
		})

		t.Run(string(protocol)+"/Given a viewer, when a message names a callback, assert that it is refused and no conversation is made", func(t *testing.T) {
			f := setUp(t, "viewers")
			_, err := send(t, f, "", &a2atype.PushConfig{URL: "https://receiver"})
			require.ErrorIs(t, err, a2atype.ErrUnauthorized)
			require.Empty(t, f.store.created)
			require.Nil(t, f.store.pushConfig)
		})

		t.Run(string(protocol)+"/Given a viewer's conversation, when they add a callback or remove one, assert that both are refused", func(t *testing.T) {
			f := setUp(t, "viewers")
			task, err := send(t, f, "", nil)
			require.NoError(t, err)
			_, err = f.transport.CreateTaskPushConfig(t.Context(), f.params, &a2atype.PushConfig{Tenant: f.tenant, TaskID: task.ID, URL: "https://receiver"})
			require.ErrorIs(t, err, a2atype.ErrUnauthorized)
			err = f.transport.DeleteTaskPushConfig(t.Context(), f.params, &a2atype.DeleteTaskPushConfigRequest{Tenant: f.tenant, TaskID: task.ID, ID: "x"})
			require.ErrorIs(t, err, a2atype.ErrUnauthorized)
		})

		t.Run(string(protocol)+"/Given an editor, when a message names a callback, assert that it is registered", func(t *testing.T) {
			f := setUp(t, "editors")
			_, err := send(t, f, "", &a2atype.PushConfig{URL: "https://receiver"})
			require.NoError(t, err)
			require.NotNil(t, f.store.pushConfig)
		})

		t.Run(string(protocol)+"/Given a member of another team, when they send a message, assert that it is refused", func(t *testing.T) {
			f := setUp(t, "others")
			_, err := send(t, f, "", nil)
			require.ErrorIs(t, err, a2atype.ErrUnauthorized)
			require.Empty(t, f.store.created)
		})
	}
}
