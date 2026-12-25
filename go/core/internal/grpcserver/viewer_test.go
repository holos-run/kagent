package grpcserver

import (
	"context"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	apiv1 "github.com/kagent-dev/kagent/go/api/gen/kagent/api/v1"
	"github.com/kagent-dev/kagent/go/api/v1alpha3"
	authimpl "github.com/kagent-dev/kagent/go/core/internal/httpserver/auth"
	"github.com/kagent-dev/kagent/go/core/internal/namespaceauth"
	"github.com/kagent-dev/kagent/go/core/internal/service/kubecrud"
	modelservice "github.com/kagent-dev/kagent/go/core/internal/service/model"
	promptservice "github.com/kagent-dev/kagent/go/core/internal/service/prompttemplate"
	pkgauth "github.com/kagent-dev/kagent/go/core/pkg/auth"
)

// groupAuthenticator puts each caller in the group that has their name.
type groupAuthenticator struct {
	authimpl.InsecureAuthenticator
}

func (a *groupAuthenticator) Authenticate(ctx context.Context, headers http.Header, query url.Values) (pkgauth.Session, error) {
	session, err := a.InsecureAuthenticator.Authenticate(ctx, headers, query)
	if err != nil {
		return nil, err
	}
	session.(*authimpl.SimpleSession).P.Claims = map[string]any{"groups": session.Principal().ID}
	return session, nil
}

func TestViewerReadsAgentsAndChangesNothing(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, v1alpha3.AddToScheme(scheme))
	meta := metav1.ObjectMeta{Namespace: "team", Name: "present"}
	agent := &v1alpha3.Agent{ObjectMeta: meta, Spec: v1alpha3.AgentSpec{
		Template:   v1alpha3.AgentTemplateSource{Ref: &corev1.LocalObjectReference{Name: "present"}},
		HarnessRef: corev1.LocalObjectReference{Name: "present"},
	}}
	objects := []ctrlclient.Object{
		agent,
		testAgentTemplate("team", "present", "gpt"),
		testHarness("team", "present", "pool"),
		&v1alpha3.SandboxTemplate{ObjectMeta: meta},
		&v1alpha3.EgressPolicy{ObjectMeta: meta},
		&v1alpha3.ModelConfig{ObjectMeta: meta},
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "team", Name: "present", Labels: map[string]string{"kagent.dev/prompt-library": "true"}}},
	}
	kube := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()

	path := filepath.Join(t.TempDir(), "authorization.yaml")
	require.NoError(t, os.WriteFile(path, []byte("namespaces: {team: {change: [editors], use: [viewers]}}"), 0o600))
	authorizer, err := namespaceauth.NewAuthorizer(path, 0)
	require.NoError(t, err)
	connection := newConfigurationConnection(t, kube, func(config *Config) {
		config.Authenticator = &groupAuthenticator{}
		config.AgentService = kubecrud.NewService(kube, authorizer, &v1alpha3.Agent{}, &v1alpha3.AgentList{}, "Agent")
		config.AgentTemplateService = kubecrud.NewService(kube, authorizer, &v1alpha3.AgentTemplate{}, &v1alpha3.AgentTemplateList{}, "AgentTemplate")
		config.HarnessService = kubecrud.NewService(kube, authorizer, &v1alpha3.Harness{}, &v1alpha3.HarnessList{}, "Harness")
		config.SandboxTemplateService = kubecrud.NewService(kube, authorizer, &v1alpha3.SandboxTemplate{}, &v1alpha3.SandboxTemplateList{}, v1alpha3.SandboxTemplateKind)
		config.EgressPolicyService = kubecrud.NewService(kube, authorizer, &v1alpha3.EgressPolicy{}, &v1alpha3.EgressPolicyList{}, v1alpha3.EgressPolicyKind)
		config.ModelService = modelservice.NewService(kube, authorizer, "team")
		config.PromptTemplateService = promptservice.NewService(kube, authorizer)
	})
	as := func(group string) context.Context {
		return metadata.NewOutgoingContext(t.Context(), metadata.Pairs("x-user-id", group))
	}
	present := &apiv1.ResourceReference{Namespace: "team", Name: "present"}
	added := &apiv1.ResourceReference{Namespace: "team", Name: "added"}
	agents := apiv1.NewAgentServiceClient(connection)
	templates := apiv1.NewAgentTemplateServiceClient(connection)
	harnesses := apiv1.NewHarnessServiceClient(connection)
	models := apiv1.NewModelServiceClient(connection)

	t.Run("Given a viewer, when they read Agents and what Agents are made of, assert that it is allowed", func(t *testing.T) {
		listed, err := agents.ListAgents(as("viewers"), &apiv1.ListAgentsRequest{})
		require.NoError(t, err)
		require.Len(t, listed.Agents, 1)
		_, err = agents.GetAgent(as("viewers"), &apiv1.GetAgentRequest{Ref: present})
		require.NoError(t, err)
		_, err = templates.GetAgentTemplate(as("viewers"), &apiv1.GetAgentTemplateRequest{Ref: present})
		require.NoError(t, err)
		runtimes, err := harnesses.ListHarnesses(as("viewers"), &apiv1.ListHarnessesRequest{})
		require.NoError(t, err)
		require.Len(t, runtimes.Harnesses, 1)
	})

	created := agent.DeepCopy()
	created.Name, created.ResourceVersion = "added", ""
	template := testAgentTemplate("team", "added", "gpt")
	harness := testHarness("team", "added", "pool")
	for _, write := range []struct {
		name string
		call func(context.Context) error
	}{
		{"create an Agent", func(ctx context.Context) error {
			_, err := agents.CreateAgent(ctx, &apiv1.CreateAgentRequest{Ref: added, Resource: structured(t, created, "Agent")})
			return err
		}},
		{"update an Agent", func(ctx context.Context) error {
			_, err := agents.UpdateAgent(ctx, &apiv1.UpdateAgentRequest{Ref: present, Resource: structured(t, agent, "Agent")})
			return err
		}},
		{"delete an Agent", func(ctx context.Context) error {
			_, err := agents.DeleteAgent(ctx, &apiv1.DeleteAgentRequest{Ref: present})
			return err
		}},
		{"create an AgentTemplate", func(ctx context.Context) error {
			_, err := templates.CreateAgentTemplate(ctx, &apiv1.CreateAgentTemplateRequest{Ref: added, Resource: structured(t, template, agentTemplateKind)})
			return err
		}},
		{"delete an AgentTemplate", func(ctx context.Context) error {
			_, err := templates.DeleteAgentTemplate(ctx, &apiv1.DeleteAgentTemplateRequest{Ref: present})
			return err
		}},
		{"create a Harness", func(ctx context.Context) error {
			_, err := harnesses.CreateHarness(ctx, &apiv1.CreateHarnessRequest{Ref: added, Resource: structured(t, harness, harnessKind)})
			return err
		}},
		{"delete a Harness", func(ctx context.Context) error {
			_, err := harnesses.DeleteHarness(ctx, &apiv1.DeleteHarnessRequest{Ref: present})
			return err
		}},
		{"delete a SandboxTemplate", func(ctx context.Context) error {
			_, err := apiv1.NewSandboxTemplateServiceClient(connection).DeleteSandboxTemplate(ctx, &apiv1.DeleteSandboxTemplateRequest{Ref: present})
			return err
		}},
		{"delete an EgressPolicy", func(ctx context.Context) error {
			_, err := apiv1.NewEgressPolicyServiceClient(connection).DeleteEgressPolicy(ctx, &apiv1.DeleteEgressPolicyRequest{Ref: present})
			return err
		}},
		{"delete a ModelConfig", func(ctx context.Context) error {
			_, err := models.DeleteModelConfig(ctx, &apiv1.DeleteModelConfigRequest{Ref: present})
			return err
		}},
		{"delete a PromptTemplate", func(ctx context.Context) error {
			_, err := apiv1.NewPromptTemplateServiceClient(connection).DeletePromptTemplate(ctx, &apiv1.DeletePromptTemplateRequest{Ref: present})
			return err
		}},
	} {
		t.Run("Given a viewer, when they "+write.name+", assert that it is refused", func(t *testing.T) {
			assertGRPCCode(t, write.call(as("viewers")), codes.PermissionDenied)
		})
	}
	t.Run("Given a viewer's refused writes, when an editor lists Agents, assert that nothing was changed", func(t *testing.T) {
		listed, err := agents.ListAgents(as("editors"), &apiv1.ListAgentsRequest{})
		require.NoError(t, err)
		require.Len(t, listed.Agents, 1)
		for _, object := range objects {
			require.NoError(t, kube.Get(t.Context(), ctrlclient.ObjectKeyFromObject(object), object))
		}
	})
	t.Run("Given an editor, when they create an Agent, assert that it is allowed", func(t *testing.T) {
		_, err := agents.CreateAgent(as("editors"), &apiv1.CreateAgentRequest{Ref: added, Resource: structured(t, created, "Agent")})
		require.NoError(t, err)
	})
}
