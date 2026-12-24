package controller

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	atev1 "go.ate.dev/substrate/api/infra/k8s/ate/v1"
	"istio.io/istio/pkg/kube"
	"istio.io/istio/pkg/kube/controllers"
	"istio.io/istio/pkg/kube/kclient"
	"istio.io/istio/pkg/kube/krt"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	kagentv1alpha3 "github.com/kagent-dev/kagent/go/api/v1alpha3"
	"github.com/kagent-dev/kagent/go/pkg/logging"
)

const (
	// liveNamespaceInterval bounds how long a change of the list, or a permission
	// that arrives late, waits.
	liveNamespaceInterval = 5 * time.Second
	// liveNamespaceTimeout is the longest that the first list of one namespace may
	// take before it is given up and tried again.
	liveNamespaceTimeout = 30 * time.Second
	// liveNamespaceLoads is how many namespaces load at the same time.
	liveNamespaceLoads = 8
)

// watchedResources are the resources that the graph lists and watches in each
// namespace.
var watchedResources = []authorizationv1.ResourceAttributes{
	{Group: kagentv1alpha3.GroupVersion.Group, Resource: "egresspolicies"},
	{Group: kagentv1alpha3.GroupVersion.Group, Resource: "sandboxtemplates"},
	{Group: kagentv1alpha3.GroupVersion.Group, Resource: "agents"},
	{Group: kagentv1alpha3.GroupVersion.Group, Resource: "agenttemplates"},
	{Group: kagentv1alpha3.GroupVersion.Group, Resource: "harnesses"},
	{Group: kagentv1alpha3.GroupVersion.Group, Resource: "modelconfigs"},
	{Group: kagentv1alpha3.GroupVersion.Group, Resource: "remotemcpservers"},
	{Resource: "configmaps"},
	{Resource: "secrets"},
	{Group: atev1.GroupVersion.Group, Resource: "workerpools"},
}

// LiveNamespaces keeps the graph's inputs for a list of namespaces that changes
// while the controller runs. Each namespace has its own client and informers, so
// one that cannot be read, such as one whose RoleBinding is missing, holds up
// only itself.
//
// Loading a namespace is all or nothing: its objects enter the graph only after
// every one of its informers has synced, and its Agents enter last. So an Agent is
// never compiled against inputs that are still arriving.
//
// A namespace that leaves the list is not dropped at once, since an Agent that
// leaves the graph is an Agent that was deleted: its identities are retired. It is
// dropped when it has no Agents and no SandboxTemplates, or when the controller
// has lost its rights there, which is how the end of a project looks.
type LiveNamespaces struct {
	names     func(context.Context) []string
	newClient func() (kube.Client, error)
	missing   func(ctx context.Context, namespace string) ([]string, error)
	interval  time.Duration
	timeout   time.Duration

	inputs []liveInput
	agents *liveInputOf[*kagentv1alpha3.Agent]
	// sandboxTemplates is one of inputs.
	sandboxTemplates *liveInputOf[*kagentv1alpha3.SandboxTemplate]
	opts             krt.OptionsBuilder
	first            chan struct{}

	mu       sync.Mutex
	loaded   map[string]func() // stops the informers of the namespace
	busy     map[string]bool
	reported map[string]string // the last reason that a namespace is not loaded
	onLoad   []func(namespace string)
}

// NewLiveNamespaces follows names, which is called again at each interval.
func NewLiveNamespaces(names func(context.Context) []string) *LiveNamespaces {
	return &LiveNamespaces{
		names: names, interval: liveNamespaceInterval, timeout: liveNamespaceTimeout,
		first: make(chan struct{}), loaded: map[string]func(){}, busy: map[string]bool{}, reported: map[string]string{},
	}
}

// Loaded returns the namespaces in the graph, in sorted order.
func (l *LiveNamespaces) Loaded() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	names := make([]string, 0, len(l.loaded))
	for name := range l.loaded {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

// watches reports whether the graph has the objects of the namespace.
func (l *LiveNamespaces) watches(namespace string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.loaded[namespace] != nil
}

// onLoaded calls f for each namespace that loads from now on.
func (l *LiveNamespaces) onLoaded(f func(namespace string)) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.onLoad = append(l.onLoad, f)
}

// HasSynced reports whether every namespace of the first list has loaded or failed
// to. The graph waits for it, so that what is deleted can be told from what
// has not been read.
func (l *LiveNamespaces) HasSynced() bool {
	select {
	case <-l.first:
		return true
	default:
		return false
	}
}

// WaitUntilSynced waits for HasSynced.
func (l *LiveNamespaces) WaitUntilSynced(stop <-chan struct{}) bool {
	select {
	case <-l.first:
		return true
	case <-stop:
		return false
	}
}

// collections makes the input collections, which are empty until run loads them.
func (l *LiveNamespaces) collections(opts krt.OptionsBuilder) inputCollections {
	l.opts = opts
	l.agents = newLiveInput[*kagentv1alpha3.Agent](l, "Agents")
	l.sandboxTemplates = newLiveInput[*kagentv1alpha3.SandboxTemplate](l, "SandboxTemplates")
	l.inputs = append(l.inputs, l.sandboxTemplates)
	return inputCollections{
		egressPolicies:   addLiveInput[*kagentv1alpha3.EgressPolicy](l, "EgressPolicies"),
		sandboxTemplates: l.sandboxTemplates.out.AsCollection(),
		agents:           l.agents.out.AsCollection(),
		agentTemplates:   addLiveInput[*kagentv1alpha3.AgentTemplate](l, "AgentTemplates"),
		harnesses:        addLiveInput[*kagentv1alpha3.Harness](l, "Harnesses"),
		modelConfigs:     addLiveInput[*kagentv1alpha3.ModelConfig](l, "ModelConfigs"),
		remoteMCPServers: addLiveInput[*kagentv1alpha3.RemoteMCPServer](l, "RemoteMCPServers"),
		configMaps:       addLiveInput[*corev1.ConfigMap](l, "ConfigMaps"),
		secrets:          addLiveInput[*corev1.Secret](l, "Secrets"),
		workerPools:      addLiveInput[*atev1.WorkerPool](l, "WorkerPools"),
	}
}

// run loads the first list, and then follows it until ctx ends.
func (l *LiveNamespaces) run(ctx context.Context) {
	loads := make(chan struct{}, liveNamespaceLoads)
	l.pass(ctx, loads).Wait()
	close(l.first)
	ticker := time.NewTicker(l.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			l.pass(ctx, loads)
		}
	}
}

// pass starts to load what the list names and the graph lacks, and to drop what
// has left the list. The loads run beside each other, so a slow one holds up no
// other; the returned group ends with them.
func (l *LiveNamespaces) pass(ctx context.Context, loads chan struct{}) *sync.WaitGroup {
	listed := map[string]bool{}
	for _, name := range l.names(ctx) {
		listed[name] = true
	}
	work := &sync.WaitGroup{}
	start := func(namespace string, f func(context.Context, string)) {
		l.busy[namespace] = true
		work.Go(func() {
			defer func() {
				l.mu.Lock()
				delete(l.busy, namespace)
				l.mu.Unlock()
			}()
			select {
			case loads <- struct{}{}:
				defer func() { <-loads }()
				f(ctx, namespace)
			case <-ctx.Done():
			}
		})
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	for name := range listed {
		if l.loaded[name] == nil && !l.busy[name] {
			start(name, l.load)
		}
	}
	for name := range l.loaded {
		if !listed[name] && !l.busy[name] {
			start(name, l.drop)
		}
	}
	for name := range l.reported {
		if !listed[name] {
			delete(l.reported, name)
		}
	}
	return work
}

// load puts the objects of one namespace in the graph.
func (l *LiveNamespaces) load(ctx context.Context, namespace string) {
	missing, err := l.missing(ctx, namespace)
	if err != nil {
		l.report(ctx, namespace, fmt.Sprintf("check the controller's rights: %v", err))
		return
	}
	if len(missing) > 0 {
		l.report(ctx, namespace, "the controller may not list and watch "+strings.Join(missing, ", "))
		return
	}
	client, err := l.newClient()
	if err != nil {
		l.report(ctx, namespace, err.Error())
		return
	}
	watchCtx, cancel := context.WithCancel(ctx)
	stop := sync.OnceFunc(func() {
		cancel()
		client.Shutdown()
	})
	follows := make([]func() krt.HandlerRegistration, 0, len(l.inputs))
	for _, input := range l.inputs {
		follows = append(follows, input.open(watchCtx, client, namespace))
	}
	followAgents := l.agents.open(watchCtx, client, namespace)

	timer := time.AfterFunc(l.timeout, cancel)
	defer timer.Stop()
	if !client.RunAndWait(watchCtx.Done()) {
		stop()
		if ctx.Err() == nil {
			l.report(ctx, namespace, fmt.Sprintf("its objects were not all listed within %s", l.timeout))
		}
		return
	}
	registrations := make([]krt.HandlerRegistration, 0, len(follows))
	for _, follow := range follows {
		registrations = append(registrations, follow())
	}
	for _, registration := range registrations {
		if !registration.WaitUntilSynced(watchCtx.Done()) {
			break
		}
	}
	if watchCtx.Err() == nil {
		followAgents().WaitUntilSynced(watchCtx.Done())
	}
	if !timer.Stop() || ctx.Err() != nil {
		// What has reached the graph stays, since nothing was deleted. The next load
		// brings it up to date.
		stop()
		return
	}

	l.mu.Lock()
	l.loaded[namespace] = stop
	delete(l.reported, namespace)
	onLoad := slices.Clone(l.onLoad)
	l.mu.Unlock()
	logging.FromContext(ctx).InfoContext(ctx, "watching a namespace", "namespace", namespace)
	for _, f := range onLoad {
		f(namespace)
	}
}

// drop takes a namespace that left the list out of the graph, if that cannot be
// taken for the deletion of Agents that are still there.
func (l *LiveNamespaces) drop(ctx context.Context, namespace string) {
	if l.agents.holds(namespace) || l.sandboxTemplates.holds(namespace) {
		missing, err := l.missing(ctx, namespace)
		if err != nil {
			l.report(ctx, namespace, fmt.Sprintf("check the controller's rights: %v", err))
			return
		}
		if len(missing) == 0 {
			return
		}
	}
	l.mu.Lock()
	stop := l.loaded[namespace]
	delete(l.loaded, namespace)
	l.mu.Unlock()
	stop()
	l.agents.drop(namespace)
	for _, input := range l.inputs {
		input.drop(namespace)
	}
	logging.FromContext(ctx).InfoContext(ctx, "no longer watching a namespace", "namespace", namespace)
}

// report logs why a namespace is not followed, once for each reason.
func (l *LiveNamespaces) report(ctx context.Context, namespace, reason string) {
	l.mu.Lock()
	known := l.reported[namespace] == reason
	l.reported[namespace] = reason
	l.mu.Unlock()
	if !known {
		logging.FromContext(ctx).WarnContext(ctx, "cannot watch a namespace yet, trying again", "namespace", namespace, "reason", reason)
	}
}

// missingRights returns the resources that the controller may not list and watch
// in the namespace.
func missingRights(client kubernetes.Interface) func(context.Context, string) ([]string, error) {
	return func(ctx context.Context, namespace string) ([]string, error) {
		var missing []string
		for _, attributes := range watchedResources {
			attributes.Namespace = namespace
			for _, verb := range []string{"list", "watch"} {
				attributes.Verb = verb
				review, err := client.AuthorizationV1().SelfSubjectAccessReviews().Create(ctx, &authorizationv1.SelfSubjectAccessReview{
					Spec: authorizationv1.SelfSubjectAccessReviewSpec{ResourceAttributes: &attributes},
				}, metav1.CreateOptions{})
				if err != nil {
					return nil, err
				}
				if !review.Status.Allowed {
					missing = append(missing, attributes.Resource)
					break
				}
			}
		}
		return missing, nil
	}
}

// liveInput is one type of object of the graph's inputs.
type liveInput interface {
	// open registers the informer of one namespace with client. The returned
	// function, called after the informer has synced, puts its objects in the
	// collection and keeps them current.
	open(ctx context.Context, client kube.Client, namespace string) func() krt.HandlerRegistration
	// drop takes the objects of the namespace out of the collection. The informer
	// must have stopped.
	drop(namespace string)
}

type liveInputOf[T controllers.ComparableObject] struct {
	out  krt.StaticCollection[T]
	name string
	opts krt.OptionsBuilder
}

func newLiveInput[T controllers.ComparableObject](l *LiveNamespaces, name string) *liveInputOf[T] {
	return &liveInputOf[T]{out: krt.NewMutableCollection[T](l, nil, l.opts.WithName(name)...), name: name, opts: l.opts}
}

func addLiveInput[T controllers.ComparableObject](l *LiveNamespaces, name string) krt.Collection[T] {
	input := newLiveInput[T](l, name)
	l.inputs = append(l.inputs, input)
	return input.out.AsCollection()
}

func (i *liveInputOf[T]) open(ctx context.Context, client kube.Client, namespace string) func() krt.HandlerRegistration {
	source := krt.NewFilteredInformer[T](client, kclient.Filter{Namespace: namespace},
		append(i.opts.WithName(i.name+"/"+namespace), krt.WithStop(ctx.Done()))...)
	return func() krt.HandlerRegistration {
		// Objects that a load that was given up left behind may be gone.
		i.out.DeleteObjects(func(object T) bool {
			return object.GetNamespace() == namespace && source.GetKey(krt.GetKey(object)) == nil
		})
		return source.Register(func(event krt.Event[T]) {
			if ctx.Err() != nil {
				return
			}
			if event.Event == controllers.EventDelete {
				i.out.DeleteObject(krt.GetKey(event.Latest()))
				return
			}
			i.out.ConditionalUpdateObject(event.Latest())
		})
	}
}

// holds reports whether the collection has an object of the namespace.
func (i *liveInputOf[T]) holds(namespace string) bool {
	return slices.ContainsFunc(i.out.List(), func(object T) bool { return object.GetNamespace() == namespace })
}

func (i *liveInputOf[T]) drop(namespace string) {
	i.out.DeleteObjects(func(object T) bool { return object.GetNamespace() == namespace })
}
