package namespaceauth_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/kagent-dev/kagent/go/api/v1alpha3"
	authimpl "github.com/kagent-dev/kagent/go/core/internal/httpserver/auth"
	"github.com/kagent-dev/kagent/go/core/internal/namespaceauth"
	"github.com/kagent-dev/kagent/go/core/internal/service/kubecrud"
	"github.com/kagent-dev/kagent/go/core/internal/service/model"
	"github.com/kagent-dev/kagent/go/core/internal/service/serviceerrors"
	"github.com/kagent-dev/kagent/go/core/pkg/auth"
)

const servicePolicy = `
adminGroups: ["/platform/owners"]
namespaces:
  team-a: ["/projects/team-a/roles/owner", "/projects/team-a/roles/editor"]
  team-b: ["/projects/team-b/roles/owner", "/projects/team-b/roles/editor"]
`

func TestServicesApplyNamespacePolicy(t *testing.T) {
	t.Run("Given Agents in three namespaces, when an editor of team-a lists every namespace, assert that only team-a's Agent is returned", func(t *testing.T) {
		fixture := newServiceFixture(t)
		agents := kubecrud.NewService(fixture.kube, fixture.authorizer, &v1alpha3.Agent{}, &v1alpha3.AgentList{}, "Agent")

		listed, err := agents.List(fixture.as("/projects/team-a/roles/editor"), "")
		require.NoError(t, err)
		require.Len(t, listed, 1)
		require.Equal(t, "team-a", listed[0].Namespace)
	})

	t.Run("Given Agents in three namespaces, when an admin lists every namespace, assert that every Agent is returned", func(t *testing.T) {
		fixture := newServiceFixture(t)
		agents := kubecrud.NewService(fixture.kube, fixture.authorizer, &v1alpha3.Agent{}, &v1alpha3.AgentList{}, "Agent")

		listed, err := agents.List(fixture.as("/platform/owners"), "")
		require.NoError(t, err)
		require.Len(t, listed, 3)
	})

	t.Run("Given an owner of team-a, when it creates a ModelConfig in team-b, assert that it is refused and nothing is written", func(t *testing.T) {
		fixture := newServiceFixture(t)
		models := model.NewService(fixture.kube, fixture.authorizer, "kagent")

		_, err := models.Create(fixture.as("/projects/team-a/roles/owner"), model.CreateRequest{
			Ref:    "team-b/stolen",
			APIKey: "secret",
			Spec:   v1alpha3.ModelConfigSpec{Provider: v1alpha3.ModelProviderOpenAI, Model: "gpt"},
		})
		require.True(t, serviceerrors.IsCode(err, serviceerrors.CodePermissionDenied), "error = %v", err)
		list := &v1alpha3.ModelConfigList{}
		require.NoError(t, fixture.kube.List(t.Context(), list))
		require.Empty(t, list.Items)
	})

	t.Run("Given an owner of team-a, when it creates a ModelConfig in team-a, assert that it is created", func(t *testing.T) {
		fixture := newServiceFixture(t)
		models := model.NewService(fixture.kube, fixture.authorizer, "kagent")

		created, err := models.Create(fixture.as("/projects/team-a/roles/owner"), model.CreateRequest{
			Ref:  "team-a/mine",
			Spec: v1alpha3.ModelConfigSpec{Provider: v1alpha3.ModelProviderOllama, Model: "llama"},
		})
		require.NoError(t, err)
		require.Equal(t, "team-a", created.Namespace)
	})
}

type serviceFixture struct {
	t          *testing.T
	kube       client.Client
	authorizer *namespaceauth.Authorizer
}

func newServiceFixture(t *testing.T) serviceFixture {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, v1alpha3.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	kube := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		&v1alpha3.Agent{ObjectMeta: metav1.ObjectMeta{Namespace: "team-a", Name: "a"}},
		&v1alpha3.Agent{ObjectMeta: metav1.ObjectMeta{Namespace: "team-b", Name: "b"}},
		&v1alpha3.Agent{ObjectMeta: metav1.ObjectMeta{Namespace: "kagent", Name: "k"}},
	).Build()
	path := filepath.Join(t.TempDir(), "authorization.yaml")
	require.NoError(t, os.WriteFile(path, []byte(servicePolicy), 0o600))
	authorizer, err := namespaceauth.NewAuthorizer(path, 0)
	require.NoError(t, err)
	return serviceFixture{t: t, kube: kube, authorizer: authorizer}
}

// as returns a context authenticated as a caller holding groups, shaped as the
// trusted-proxy authenticator shapes JWT claims.
func (f serviceFixture) as(groups ...any) context.Context {
	return auth.AuthSessionTo(f.t.Context(), &authimpl.SimpleSession{P: auth.Principal{
		ID:     "user",
		Claims: map[string]any{"sub": "user", "groups": groups},
	}})
}
