package mcp

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	authimpl "github.com/kagent-dev/kagent/go/core/internal/httpserver/auth"
	"github.com/kagent-dev/kagent/go/core/internal/namespaceauth"
	"github.com/kagent-dev/kagent/go/core/internal/service/checkpoint"
	sessionsvc "github.com/kagent-dev/kagent/go/core/internal/service/session"
	"github.com/kagent-dev/kagent/go/core/pkg/auth"
)

// groupAuthenticator takes the caller's groups from the X-Test-Group header.
type groupAuthenticator struct {
	authimpl.InsecureAuthenticator
}

func (a *groupAuthenticator) Authenticate(ctx context.Context, headers http.Header, query url.Values) (auth.Session, error) {
	session, err := a.InsecureAuthenticator.Authenticate(ctx, headers, query)
	if err != nil {
		return nil, err
	}
	session.(*authimpl.SimpleSession).P.Claims = map[string]any{"groups": headers.Get("X-Test-Group")}
	return session, nil
}

func TestViewerConversesAndChangesNothing(t *testing.T) {
	path := filepath.Join(t.TempDir(), "authorization.yaml")
	require.NoError(t, os.WriteFile(path, []byte("namespaces: {team-a: {change: [editors], use: [viewers]}, team-b: [editors]}"), 0o600))
	authorizer, err := namespaceauth.NewAuthorizer(path, 0)
	require.NoError(t, err)
	store := newSessionStore()
	handler, err := New(Config{
		Agents:   testAgentService(t),
		Sessions: sessionsvc.NewService(store, authorizer, &fakeSessionWorkflow{}),
		// A viewer is refused before the service reaches its store.
		Checkpoints: checkpoint.NewService(nil, authorizer, nil, nil),
		Gateway:     &fakeGateway{},
	})
	require.NoError(t, err)
	server := httptest.NewServer(auth.AuthnMiddleware(&groupAuthenticator{})(handler))
	t.Cleanup(server.Close)
	call := func(t *testing.T, group, tool string, arguments map[string]any) map[string]any {
		t.Helper()
		response := rawMCPCall(t, server.URL, "tools/call", map[string]any{"name": tool, "arguments": arguments}, false,
			http.Header{"X-User-Id": {"reader"}, "X-Test-Group": {group}})
		result, ok := response["result"].(map[string]any)
		require.True(t, ok, "response: %v", response)
		return result
	}
	agent := func(namespace string) map[string]any {
		return map[string]any{"agent": map[string]any{"namespace": namespace, "name": "agent"}}
	}

	created := call(t, "viewers", createSessionToolName, agent("team-a"))
	require.NotEqual(t, true, created["isError"], "result: %v", created)
	id := created["structuredContent"].(map[string]any)["session"].(map[string]any)["id"].(string)
	session := map[string]any{"session_id": id}

	t.Run("Given a viewer's own conversation, when they rename it, assert that it is allowed", func(t *testing.T) {
		result := call(t, "viewers", renameSessionToolName, map[string]any{"session_id": id, "name": "mine"})
		require.NotEqual(t, true, result["isError"], "result: %v", result)
	})
	for _, refused := range []struct {
		name      string
		tool      string
		arguments map[string]any
	}{
		{"start a conversation in a namespace they are not granted", createSessionToolName, agent("team-b")},
		{"delete their conversation", deleteSessionToolName, session},
		{"save a checkpoint", createCheckpointToolName, map[string]any{"session_id": id, "expected_head_task_id": uuid.NewString()}},
		{"list checkpoints", listCheckpointsToolName, session},
		{"delete a checkpoint", deleteCheckpointToolName, map[string]any{"checkpoint_id": uuid.NewString()}},
		{"fork a conversation", forkSessionToolName, map[string]any{"checkpoint_id": uuid.NewString()}},
	} {
		t.Run("Given a viewer, when they "+refused.name+", assert that it is refused", func(t *testing.T) {
			result := call(t, "viewers", refused.tool, refused.arguments)
			require.Equal(t, true, result["isError"], "result: %v", result)
			require.Contains(t, jsonText(t, result["content"]), "Not authorized")
			require.Len(t, store.byID, 1)
		})
	}
	t.Run("Given an editor, when they delete their conversation, assert that it is allowed", func(t *testing.T) {
		result := call(t, "editors", deleteSessionToolName, session)
		require.NotEqual(t, true, result["isError"], "result: %v", result)
	})
}
