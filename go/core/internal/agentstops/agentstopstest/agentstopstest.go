// Package agentstopstest gives tests a list of stops that they can change.
package agentstopstest

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/holos-run/api/stops"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/kagent-dev/kagent/go/core/internal/agentstops"
)

const (
	namespace = "stops"
	name      = "stops"
)

// Cluster holds the stops of a fake cluster.
type Cluster struct {
	List   *agentstops.List
	client *fake.Clientset
}

// New returns a cluster with the namespaces and no stops. Its List has not started.
func New(t *testing.T, namespaces ...string) *Cluster {
	t.Helper()
	c := &Cluster{client: fake.NewClientset()}
	for _, ns := range namespaces {
		_, err := c.client.CoreV1().Namespaces().Create(t.Context(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}, metav1.CreateOptions{})
		require.NoError(t, err)
	}
	c.List = agentstops.NewList(t.Context(), c.client, namespace, name)
	return c
}

// Start publishes the list and starts to read it.
func (c *Cluster) Start(t *testing.T) *Cluster {
	t.Helper()
	c.Publish(t)
	require.NoError(t, c.List.Start(t.Context(), 5*time.Second))
	return c
}

// Publish makes the ConfigMap of the stops in Git, which stops nothing.
func (c *Cluster) Publish(t *testing.T) {
	t.Helper()
	_, err := c.client.CoreV1().ConfigMaps(namespace).Create(t.Context(), &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name}, Data: map[string]string{stops.ListKey: `{"projects":{}}`},
	}, metav1.CreateOptions{})
	require.NoError(t, err)
}

// Stop stops an Agent, or lifts every stop of its namespace when agent is empty, and
// waits until the List knows.
func (c *Cluster) Stop(t *testing.T, ns, agent string) {
	t.Helper()
	value := ""
	if agent != "" {
		data, err := json.Marshal([]stops.Stop{{Kind: agentstops.Kind, Name: agent, Authority: stops.Owner, Reason: "It sends mail.", Person: "ann", Email: "ann@example.com", Time: time.Now()}})
		require.NoError(t, err)
		value = string(data)
	}
	_, err := c.client.CoreV1().Namespaces().Update(t.Context(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns, Annotations: map[string]string{stops.Annotation: value}}}, metav1.UpdateOptions{})
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		if agent == "" {
			return !c.List.Holds(ns)
		}
		return c.List.Stopped(ns, agent) != nil
	}, 5*time.Second, time.Millisecond)
}
