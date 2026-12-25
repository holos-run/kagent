package namespaceauth

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/kagent-dev/kagent/go/api/authorization"
	"github.com/kagent-dev/kagent/go/core/internal/namespacefile"
	"github.com/kagent-dev/kagent/go/core/pkg/auth"
	"github.com/kagent-dev/kagent/go/pkg/logging"
)

// callerResources name the resources that have no namespace of their own
// because the store keeps each caller's records apart. A caller granted any
// namespace may act on them; the store still limits the caller to its own.
var callerResources = map[string]bool{
	"Checkpoint":       true,
	"Memory":           true,
	"Sandbox":          true,
	"ScheduledRun":     true,
	"Session":          true,
	"SystemNamespaces": true,
}

// atespaceResources name the Substrate inventory that is located by atespace,
// not by namespace. A namespace scope cannot describe them, so only admin
// groups may list them.
var atespaceResources = map[string]bool{
	"SubstrateActor":         true,
	"SubstrateActorTemplate": true,
}

// isUse reports whether an action is part of using an agent: reading agents, and
// creating, reading and continuing the caller's own conversations. A group that
// may use a namespace's agents and not change them may take these actions alone,
// so an action that is not named here is closed to it.
//
// Agent, AgentTemplate and Harness are read together, since an Agent is composed
// of the other two. A name with a slash is of something kept under a Session,
// such as its shares, which hands the conversation to somebody else.
func isUse(verb auth.Verb, resource auth.Resource) bool {
	reading := verb == auth.VerbGet || verb == auth.VerbList
	switch resource.Type {
	case "Agent", "AgentTemplate", "Harness", "Namespace", "SystemNamespaces":
		return reading
	case "Session":
		return (reading || verb == auth.VerbCreate || verb == auth.VerbUpdate) && !strings.Contains(resource.Name, "/")
	default:
		return false
	}
}

// Authorizer grants each caller the namespaces its groups are granted in a
// policy file. It reads the file again when the file changes, so a new policy
// takes effect without a restart.
//
// A namespace names the groups that may take any action in it, and the groups that
// may only use its agents (isUse). Admin groups may take any action anywhere. Other
// resources that belong to no namespace, such as the Sessions of every creator,
// need an admin group.
type Authorizer struct {
	path     string
	interval time.Duration

	mu      sync.Mutex
	policy  *policy
	checked time.Time
	modTime time.Time
	size    int64

	// added grants the namespaces that are added while the controller runs.
	added    *namespacefile.File
	merged   *policy
	revision int
}

var _ auth.CollectionAuthorizer = (*Authorizer)(nil)

// NewAuthorizer reads the policy file at path. It checks the file for changes
// at most once per interval. A changed file that fails to parse is logged and
// ignored, and the last valid policy stays in force.
func NewAuthorizer(path string, interval time.Duration) (*Authorizer, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("failed to read authorization policy %s: %w", path, err)
	}
	p, err := loadPolicy(path)
	if err != nil {
		return nil, err
	}
	return &Authorizer{
		path:     path,
		interval: interval,
		policy:   p,
		checked:  time.Now(),
		modTime:  info.ModTime(),
		size:     info.Size(),
	}, nil
}

// Add also grants each namespace of the file to the groups that it names. The file
// cannot name admin groups.
func (a *Authorizer) Add(file *namespacefile.File) { a.added = file }

func (a *Authorizer) Check(ctx context.Context, principal auth.Principal, verb auth.Verb, resource auth.Resource) error {
	if isControlPlane(ctx) {
		return nil
	}
	p := a.current(ctx)
	groups := p.groups(principal)
	using := isUse(verb, resource)
	switch {
	case p.isAdmin(groups):
		return nil
	case resource.Namespace != "":
		if p.allows(resource.Namespace, groups, using) {
			return nil
		}
		return fmt.Errorf("no group of the caller may %s %s in namespace %s", verb, resource.Type, resource.Namespace)
	case callerResources[resource.Type]:
		if len(p.namespaces(groups, using)) > 0 {
			return nil
		}
		return fmt.Errorf("no group of the caller may %s %s in any namespace", verb, resource.Type)
	default:
		return fmt.Errorf("only an admin group may %s %s", verb, resource.Type)
	}
}

func (a *Authorizer) Scope(ctx context.Context, principal auth.Principal, verb auth.Verb, resourceType string) (authorization.AuthorizationScope, error) {
	if isControlPlane(ctx) {
		return authorization.AuthorizationScope{Kind: authorization.ScopeAll}, nil
	}
	p := a.current(ctx)
	groups := p.groups(principal)
	if p.isAdmin(groups) {
		return authorization.AuthorizationScope{Kind: authorization.ScopeAll}, nil
	}
	namespaces := p.namespaces(groups, isUse(verb, auth.Resource{Type: resourceType}))
	if len(namespaces) == 0 || atespaceResources[resourceType] {
		return authorization.AuthorizationScope{Kind: authorization.ScopeNone}, nil
	}
	return authorization.AuthorizationScope{
		Kind: authorization.ScopeAnyOf,
		AnyOf: []authorization.ScopeClause{{All: []authorization.ScopePredicate{{
			Attribute: authorization.AttributeNamespace,
			Operator:  authorization.ScopeIn,
			Values:    namespaces,
		}}}},
	}, nil
}

// current returns the policy in force, with the namespaces of the added file.
func (a *Authorizer) current(ctx context.Context) *policy {
	a.mu.Lock()
	defer a.mu.Unlock()
	last := a.policy
	a.reload(ctx)
	if a.added == nil {
		return a.policy
	}
	namespaces, revision := a.added.Namespaces(ctx)
	if a.merged == nil || last != a.policy || revision != a.revision {
		a.merged, a.revision = a.policy.with(namespaces), revision
	}
	return a.merged
}

// reload reads the policy file again if the interval has passed and the file's
// modification time or size changed. Kubernetes replaces a mounted ConfigMap's
// files rather than writing them in place, so either changes when the ConfigMap
// does.
//
// A file that cannot be read is tried again at the next interval. A file that
// cannot be parsed is reported once and not read again until it changes.
func (a *Authorizer) reload(ctx context.Context) {
	now := time.Now()
	if now.Sub(a.checked) < a.interval {
		return
	}
	a.checked = now
	info, err := os.Stat(a.path)
	if err != nil {
		logging.FromContext(ctx).ErrorContext(ctx, "failed to check authorization policy, keeping the last one read", "path", a.path, "error", err)
		return
	}
	if info.ModTime().Equal(a.modTime) && info.Size() == a.size {
		return
	}
	data, err := os.ReadFile(a.path)
	if err != nil {
		logging.FromContext(ctx).ErrorContext(ctx, "failed to read authorization policy, keeping the last one read", "path", a.path, "error", err)
		return
	}
	a.modTime, a.size = info.ModTime(), info.Size()
	p, err := parsePolicy(data)
	if err != nil {
		logging.FromContext(ctx).ErrorContext(ctx, "failed to parse authorization policy, keeping the last one read", "path", a.path, "error", err)
		return
	}
	a.policy = p
	logging.FromContext(ctx).InfoContext(ctx, "reloaded authorization policy", "path", a.path)
}

// Empty reports whether the policy in force grants nothing to anyone, so that
// every caller other than the controller itself is denied.
func (a *Authorizer) Empty() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.policy.AdminGroups) == 0 && len(a.policy.Namespaces) == 0
}

// isControlPlane reports whether the call comes from the controller itself,
// such as a scheduled run, rather than from a person or an agent.
func isControlPlane(ctx context.Context) bool {
	session, ok := auth.AuthSessionFrom(ctx)
	if !ok {
		return false
	}
	_, controlPlane := session.(auth.ControlPlaneSession)
	return controlPlane
}
