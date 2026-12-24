package controller

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	"github.com/kagent-dev/kagent/go/api/v1alpha3"
	"github.com/kagent-dev/kagent/go/core/internal/controller/apiclient"
)

// A real API server and RBAC: the namespaces come and go, and so do the rights.
func TestLiveNamespaces(t *testing.T) {
	preserve := true
	workerPools := &apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: "workerpools.ate.dev"},
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{
			Group: "ate.dev", Scope: apiextensionsv1.NamespaceScoped,
			Names: apiextensionsv1.CustomResourceDefinitionNames{Plural: "workerpools", Singular: "workerpool", Kind: "WorkerPool", ListKind: "WorkerPoolList"},
			Versions: []apiextensionsv1.CustomResourceDefinitionVersion{{
				Name: "v1", Served: true, Storage: true,
				Schema: &apiextensionsv1.CustomResourceValidation{OpenAPIV3Schema: &apiextensionsv1.JSONSchemaProps{Type: "object", XPreserveUnknownFields: &preserve}},
			}},
		},
	}
	environment := &envtest.Environment{
		CRDDirectoryPaths:     []string{"../../../../helm/kagent-crds/templates"},
		CRDs:                  []*apiextensionsv1.CustomResourceDefinition{workerPools},
		ErrorIfCRDPathMissing: true,
	}
	config, err := environment.Start()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, environment.Stop()) })
	admin, err := apiclient.New(config)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	_, err = admin.Kube().RbacV1().ClusterRoles().Create(ctx, &rbacv1.ClusterRole{
		ObjectMeta: metav1.ObjectMeta{Name: "kagent"},
		Rules:      []rbacv1.PolicyRule{{APIGroups: []string{"", v1alpha3.GroupVersion.Group, "ate.dev"}, Resources: []string{"*"}, Verbs: []string{"get", "list", "watch"}}},
	}, metav1.CreateOptions{})
	require.NoError(t, err)
	bind := func(namespace string) {
		t.Helper()
		_, err := admin.Kube().RbacV1().RoleBindings(namespace).Create(ctx, &rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "kagent"},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "kagent"},
			Subjects:   []rbacv1.Subject{{Kind: "User", Name: "kagent"}},
		}, metav1.CreateOptions{})
		require.NoError(t, err)
	}
	unbind := func(namespace string) {
		t.Helper()
		require.NoError(t, admin.Kube().RbacV1().RoleBindings(namespace).Delete(ctx, "kagent", metav1.DeleteOptions{}))
	}
	createAgent := func(namespace, name string) {
		t.Helper()
		_, err := admin.Kagent().ApiV1alpha3().Agents(namespace).Create(ctx, &v1alpha3.Agent{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
			Spec:       v1alpha3.AgentSpec{HarnessRef: corev1.LocalObjectReference{Name: "runner"}, Template: v1alpha3.AgentTemplateSource{Inline: &v1alpha3.AgentTemplateSpec{ModelConfig: &v1alpha3.ObjectReference{Name: "model"}}}},
		}, metav1.CreateOptions{})
		require.NoError(t, err)
	}
	for _, namespace := range []string{"team-a", "team-b", "team-c"} {
		_, err := admin.Kube().CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}, metav1.CreateOptions{})
		require.NoError(t, err)
		createAgent(namespace, "first")
	}
	bind("team-a")

	names := &nameList{names: []string{"team-a", "team-b"}} // team-b has no RoleBinding.
	live := NewLiveNamespaces(names.get)
	live.interval = 50 * time.Millisecond
	kagent := rest.CopyConfig(config)
	kagent.Impersonate = rest.ImpersonationConfig{UserName: "kagent", Groups: []string{"system:authenticated"}}
	runtime, err := NewLiveRuntime(kagent, live, ctx.Done(), nil, nil)
	require.NoError(t, err)
	var mu sync.Mutex
	var loads []string
	live.onLoaded(func(namespace string) { mu.Lock(); defer mu.Unlock(); loads = append(loads, namespace) })
	done := make(chan error, 1)
	go func() { done <- runtime.Start(ctx) }()

	agents := runtime.Collections.Agents
	require.True(t, live.WaitUntilSynced(ctx.Done()))
	require.Equal(t, []string{"team-a"}, live.Loaded(), "one missing RoleBinding holds up only its own namespace")
	require.NotNil(t, agents.GetKey("team-a/first"), "the first list is complete once the graph has synced")
	require.True(t, runtime.Collections.watches("team-a"))
	require.False(t, runtime.Collections.watches("team-b"))
	eventually := func(what string, condition func() bool) {
		t.Helper()
		require.Eventually(t, condition, 20*time.Second, 20*time.Millisecond, what)
	}
	eventually("the graph has the first Agent", func() bool { return runtime.Collections.Reconciliations.GetKey("team-a/first") != nil })

	bind("team-b")
	eventually("team-b loads once it is bound", func() bool { return live.watches("team-b") })
	require.NotNil(t, agents.GetKey("team-b/first"))

	bind("team-c")
	names.set("team-a", "team-b", "team-c")
	eventually("team-c loads once it is listed", func() bool { return live.watches("team-c") })
	eventually("the graph has its Agent", func() bool { return runtime.Collections.Reconciliations.GetKey("team-c/first") != nil })
	createAgent("team-c", "second")
	eventually("its watch goes on", func() bool { return agents.GetKey("team-c/second") != nil })
	require.NoError(t, admin.Kagent().ApiV1alpha3().Agents("team-c").Delete(ctx, "second", metav1.DeleteOptions{}))
	eventually("a deleted Agent leaves", func() bool { return agents.GetKey("team-c/second") == nil })

	// Off the list with Agents in place: that must not look like their deletion.
	names.set("team-a", "team-b")
	require.Never(t, func() bool { return agents.GetKey("team-c/first") == nil }, 500*time.Millisecond, 20*time.Millisecond)
	createAgent("team-c", "third")
	eventually("it is still watched", func() bool { return agents.GetKey("team-c/third") != nil })
	unbind("team-c")
	eventually("it is dropped once its rights are gone", func() bool { return !live.watches("team-c") && agents.GetKey("team-c/first") == nil })

	// Off the list with no Agents.
	names.set("team-a")
	require.NoError(t, admin.Kagent().ApiV1alpha3().Agents("team-b").Delete(ctx, "first", metav1.DeleteOptions{}))
	eventually("team-b is dropped", func() bool { return !live.watches("team-b") })

	// Back again.
	createAgent("team-b", "again")
	names.set("team-a", "team-b")
	eventually("team-b loads again", func() bool { return live.watches("team-b") })
	require.NotNil(t, agents.GetKey("team-b/again"))
	require.Nil(t, agents.GetKey("team-b/first"))
	require.NotNil(t, agents.GetKey("team-a/first"))

	mu.Lock()
	require.Equal(t, []string{"team-a", "team-b", "team-c", "team-b"}, loads)
	mu.Unlock()
	cancel()
	require.NoError(t, <-done)
}

type nameList struct {
	mu    sync.Mutex
	names []string
}

func (n *nameList) get(context.Context) []string { n.mu.Lock(); defer n.mu.Unlock(); return n.names }
func (n *nameList) set(names ...string)          { n.mu.Lock(); defer n.mu.Unlock(); n.names = names }
