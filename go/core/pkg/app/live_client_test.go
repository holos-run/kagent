package app

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestNamespacedClientLists(t *testing.T) {
	configMap := func(namespace, name string) *corev1.ConfigMap {
		return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name, Labels: map[string]string{"name": name}}}
	}
	failures := map[string]error{}
	base := fake.NewClientBuilder().
		WithObjects(configMap("a", "one"), configMap("a", "two"), configMap("b", "one"), configMap("c", "one")).
		WithInterceptorFuncs(interceptor.Funcs{List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			options := client.ListOptions{}
			options.ApplyOptions(opts)
			if err := failures[options.Namespace]; err != nil {
				return err
			}
			require.NotEmpty(t, options.Namespace, "a list of the whole cluster")
			return c.List(ctx, list, opts...)
		}}).Build()
	watched := []string{"a", "b"}
	c := namespacedClient{Client: base, namespaces: func() []string { return watched }}
	keys := func(opts ...client.ListOption) []string {
		var list corev1.ConfigMapList
		require.NoError(t, c.List(t.Context(), &list, opts...))
		found := []string{}
		for _, item := range list.Items {
			found = append(found, item.Namespace+"/"+item.Name)
		}
		return found
	}

	require.Equal(t, []string{"a/one", "a/two", "b/one"}, keys())
	require.Equal(t, []string{"a/one", "b/one"}, keys(client.MatchingLabels{"name": "one"}))
	require.Equal(t, []string{"c/one"}, keys(client.InNamespace("c")), "a list that names a namespace")

	watched = append(watched, "c")
	require.Equal(t, []string{"a/one", "a/two", "b/one", "c/one"}, keys(), "a namespace that was added")

	failures["b"] = apierrors.NewForbidden(schema.GroupResource{Resource: "configmaps"}, "", errors.New("no RoleBinding"))
	require.Equal(t, []string{"a/one", "a/two", "c/one"}, keys(), "a namespace without a RoleBinding")

	failures["b"] = errors.New("the server is away")
	require.ErrorContains(t, c.List(t.Context(), &corev1.ConfigMapList{}), "the server is away")
}
