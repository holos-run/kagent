package controller

import (
	"slices"

	atev1 "go.ate.dev/substrate/api/infra/k8s/ate/v1"
	"istio.io/istio/pkg/kube"
	"istio.io/istio/pkg/kube/controllers"
	"istio.io/istio/pkg/kube/kclient"
	"istio.io/istio/pkg/kube/krt"
	corev1 "k8s.io/api/core/v1"

	configv1 "github.com/kagent-dev/kagent/go/api/gen/kagent/config/v1"
	kagentv1alpha3 "github.com/kagent-dev/kagent/go/api/v1alpha3"
	"github.com/kagent-dev/kagent/go/core/internal/translator"
)

// Collections contains shared Kubernetes inputs and compiled Agent state.
type Collections struct {
	watches                  func(namespace string) bool
	live                     *LiveNamespaces
	EgressPolicies           krt.Collection[*kagentv1alpha3.EgressPolicy]
	SandboxTemplates         krt.Collection[*kagentv1alpha3.SandboxTemplate]
	Agents                   krt.Collection[*kagentv1alpha3.Agent]
	AgentTemplates           krt.Collection[*kagentv1alpha3.AgentTemplate]
	Harnesses                krt.Collection[*kagentv1alpha3.Harness]
	ModelConfigs             krt.Collection[*kagentv1alpha3.ModelConfig]
	RemoteMCPServers         krt.Collection[*kagentv1alpha3.RemoteMCPServer]
	ConfigMaps               krt.Collection[*corev1.ConfigMap]
	Secrets                  krt.Collection[*corev1.Secret]
	WorkerPools              krt.Collection[*atev1.WorkerPool]
	AgentRuntimeObservations krt.StaticCollection[AgentRuntimeObservation]
	Reconciliations          krt.Collection[AgentReconciliation]
	ModelConfigStatuses      krt.StatusCollection[*kagentv1alpha3.ModelConfig, kagentv1alpha3.ModelConfigStatus]
	ResolvedModelConfigs     krt.Collection[translator.ResolvedModelConfig]
	AgentStatuses            krt.StatusCollection[*kagentv1alpha3.Agent, kagentv1alpha3.AgentStatus]
}

// AgentRuntimeObservation records a Agent's preparation. The revision prevents a
// cached observation from making changed inputs ready before reconciliation.
type AgentRuntimeObservation struct {
	Namespace  string
	AgentName  string
	RevisionID translator.RevisionID
	Golden     goldenProgress
	Failure    *ReconciliationFailure
}

func (p AgentRuntimeObservation) ResourceName() string {
	return p.Namespace + "/" + p.AgentName
}

// watchesNamespace reports whether the graph has the objects of the namespace.
// Collections without a list of namespaces have every one.
func (c Collections) watchesNamespace(namespace string) bool {
	return c.watches == nil || c.watches(namespace)
}

// inputCollections are the Kubernetes objects that the graph reads.
type inputCollections struct {
	egressPolicies   krt.Collection[*kagentv1alpha3.EgressPolicy]
	sandboxTemplates krt.Collection[*kagentv1alpha3.SandboxTemplate]
	agents           krt.Collection[*kagentv1alpha3.Agent]
	agentTemplates   krt.Collection[*kagentv1alpha3.AgentTemplate]
	harnesses        krt.Collection[*kagentv1alpha3.Harness]
	modelConfigs     krt.Collection[*kagentv1alpha3.ModelConfig]
	remoteMCPServers krt.Collection[*kagentv1alpha3.RemoteMCPServer]
	configMaps       krt.Collection[*corev1.ConfigMap]
	secrets          krt.Collection[*corev1.Secret]
	workerPools      krt.Collection[*atev1.WorkerPool]
}

// NewCollections creates the complete read-only input graph. An empty
// watchNamespaces list watches all namespaces.
func NewCollections(client kube.Client, watchNamespaces []string, opts krt.OptionsBuilder, settings *configv1.RuntimeDefaultsConfig, images *configv1.HarnessImagesConfig) Collections {
	collections := newCollections(client, inputCollections{
		egressPolicies:   typedCollection[*kagentv1alpha3.EgressPolicy](client, watchNamespaces, "EgressPolicies", opts),
		sandboxTemplates: typedCollection[*kagentv1alpha3.SandboxTemplate](client, watchNamespaces, "SandboxTemplates", opts),
		agents:           typedCollection[*kagentv1alpha3.Agent](client, watchNamespaces, "Agents", opts),
		agentTemplates:   typedCollection[*kagentv1alpha3.AgentTemplate](client, watchNamespaces, "AgentTemplates", opts),
		harnesses:        typedCollection[*kagentv1alpha3.Harness](client, watchNamespaces, "Harnesses", opts),
		modelConfigs:     typedCollection[*kagentv1alpha3.ModelConfig](client, watchNamespaces, "ModelConfigs", opts),
		remoteMCPServers: typedCollection[*kagentv1alpha3.RemoteMCPServer](client, watchNamespaces, "RemoteMCPServers", opts),
		configMaps:       typedCollection[*corev1.ConfigMap](client, watchNamespaces, "ConfigMaps", opts),
		secrets:          typedCollection[*corev1.Secret](client, watchNamespaces, "Secrets", opts),
		workerPools:      typedCollection[*atev1.WorkerPool](client, watchNamespaces, "WorkerPools", opts),
	}, opts, settings, images)
	namespaces := slices.Clone(watchNamespaces)
	collections.watches = func(namespace string) bool {
		return len(namespaces) == 0 || slices.Contains(namespaces, namespace)
	}
	return collections
}

// newLiveCollections creates the graph over a list of namespaces that changes.
func newLiveCollections(client kube.Client, live *LiveNamespaces, opts krt.OptionsBuilder, settings *configv1.RuntimeDefaultsConfig, images *configv1.HarnessImagesConfig) Collections {
	collections := newCollections(client, live.collections(opts), opts, settings, images)
	collections.watches, collections.live = live.watches, live
	return collections
}

func newCollections(client kube.Client, inputs inputCollections, opts krt.OptionsBuilder, settings *configv1.RuntimeDefaultsConfig, images *configv1.HarnessImagesConfig) Collections {
	agentRuntimeObservations := krt.NewMutableCollection[AgentRuntimeObservation](nil, nil, opts.WithName("AgentRuntimeObservations")...)
	modelConfigStatuses, resolvedModelConfigs := newModelConfigReconciliations(inputs.modelConfigs, inputs.configMaps, inputs.secrets, opts)
	compilerCollections := translator.Collections{
		EgressPolicies: inputs.egressPolicies,
		Harnesses:      inputs.harnesses, AgentTemplates: inputs.agentTemplates, ResolvedModelConfigs: resolvedModelConfigs, RemoteMCPServers: inputs.remoteMCPServers,
		ConfigMaps: inputs.configMaps, Secrets: inputs.secrets, WorkerPools: inputs.workerPools,
	}
	compilerCollections.Namespaces = newReferenceNamespaces(client, inputs.agents, compilerCollections, opts)
	reconciliations := newAgentReconciliations(inputs.agents, compilerCollections, agentRuntimeObservations.AsCollection(), opts, settings, images)
	statuses := newAgentStatuses(inputs.agents, reconciliations, opts)

	return Collections{
		EgressPolicies:           inputs.egressPolicies,
		SandboxTemplates:         inputs.sandboxTemplates,
		Agents:                   inputs.agents,
		AgentTemplates:           inputs.agentTemplates,
		Harnesses:                inputs.harnesses,
		ModelConfigs:             inputs.modelConfigs,
		RemoteMCPServers:         inputs.remoteMCPServers,
		ConfigMaps:               inputs.configMaps,
		Secrets:                  inputs.secrets,
		WorkerPools:              inputs.workerPools,
		AgentRuntimeObservations: agentRuntimeObservations,
		Reconciliations:          reconciliations,
		ModelConfigStatuses:      modelConfigStatuses,
		ResolvedModelConfigs:     resolvedModelConfigs,
		AgentStatuses:            statuses,
	}
}

func typedCollection[T controllers.ComparableObject](client kube.Client, namespaces []string, name string, opts krt.OptionsBuilder) krt.Collection[T] {
	if len(namespaces) == 0 {
		return krt.NewInformer[T](client, opts.WithName(name)...)
	}

	collections := make([]krt.Collection[T], 0, len(namespaces))
	for _, namespace := range namespaces {
		collections = append(collections, krt.NewFilteredInformer[T](client, kclient.Filter{Namespace: namespace}, opts.WithName(name+"/"+namespace)...))
	}
	return krt.JoinCollection(collections, append(opts.WithName(name), krt.WithJoinUnchecked())...)
}
