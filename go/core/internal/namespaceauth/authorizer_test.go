package namespaceauth

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/kagent-dev/kagent/go/api/authorization"
	"github.com/kagent-dev/kagent/go/core/internal/namespacefile"
	"github.com/kagent-dev/kagent/go/core/pkg/auth"
)

const testPolicy = `
adminGroups: ["/platform/owners"]
namespaces:
  team-a: ["/projects/team-a/roles/owner", "/projects/team-a/roles/editor"]
  team-b: ["/projects/team-b/roles/owner", "/projects/team-b/roles/editor"]
`

func TestCheck(t *testing.T) {
	scenarios := []struct {
		name     string
		groups   []any
		verb     auth.Verb
		resource auth.Resource
		allowed  bool
	}{
		{
			name:     "Given an owner of team-a, when it creates a ModelConfig in team-a, assert that it is allowed",
			groups:   []any{"/projects/team-a/roles/owner"},
			verb:     auth.VerbCreate,
			resource: auth.Resource{Type: "ModelConfig", Namespace: "team-a", Name: "m"},
			allowed:  true,
		},
		{
			name:     "Given an editor of team-a, when it gets an Agent in team-a, assert that it is allowed",
			groups:   []any{"/projects/team-a/roles/editor"},
			verb:     auth.VerbGet,
			resource: auth.Resource{Type: "Agent", Namespace: "team-a", Name: "a"},
			allowed:  true,
		},
		{
			name:     "Given a viewer of team-a, when it gets an Agent in team-a, assert that it is denied",
			groups:   []any{"/projects/team-a/roles/viewer"},
			verb:     auth.VerbGet,
			resource: auth.Resource{Type: "Agent", Namespace: "team-a", Name: "a"},
		},
		{
			name:     "Given an owner of team-a, when it creates a ModelConfig in team-b, assert that it is denied",
			groups:   []any{"/projects/team-a/roles/owner"},
			verb:     auth.VerbCreate,
			resource: auth.Resource{Type: "ModelConfig", Namespace: "team-b", Name: "m"},
		},
		{
			name:     "Given an owner of team-a, when it creates a Harness in a namespace not in the policy, assert that it is denied",
			groups:   []any{"/projects/team-a/roles/owner"},
			verb:     auth.VerbCreate,
			resource: auth.Resource{Type: "Harness", Namespace: "kagent", Name: "h"},
		},
		{
			name:     "Given an admin, when it creates a Harness in a namespace not in the policy, assert that it is allowed",
			groups:   []any{"/platform/owners"},
			verb:     auth.VerbCreate,
			resource: auth.Resource{Type: "Harness", Namespace: "kagent", Name: "h"},
			allowed:  true,
		},
		{
			name:     "Given a caller with no groups, when it gets an Agent in team-a, assert that it is denied",
			verb:     auth.VerbGet,
			resource: auth.Resource{Type: "Agent", Namespace: "team-a", Name: "a"},
		},
		{
			name:     "Given an editor of team-a, when it gets its own Session, assert that it is allowed",
			groups:   []any{"/projects/team-a/roles/editor"},
			verb:     auth.VerbGet,
			resource: auth.Resource{Type: "Session", Name: "0190"},
			allowed:  true,
		},
		{
			name:     "Given a viewer of team-a, when it lists its own Sessions, assert that it is denied",
			groups:   []any{"/projects/team-a/roles/viewer"},
			verb:     auth.VerbList,
			resource: auth.Resource{Type: "Session"},
		},
		{
			name:     "Given an owner of team-a, when it lists the Sessions of every creator, assert that it is denied",
			groups:   []any{"/projects/team-a/roles/owner"},
			verb:     auth.VerbList,
			resource: auth.Resource{Type: "SessionAllCreators"},
		},
		{
			name:     "Given an admin, when it lists the Sessions of every creator, assert that it is allowed",
			groups:   []any{"/platform/owners"},
			verb:     auth.VerbList,
			resource: auth.Resource{Type: "SessionAllCreators"},
			allowed:  true,
		},
	}
	authorizer := newTestAuthorizer(t, testPolicy)
	for _, scenario := range scenarios {
		t.Run(scenario.name, func(t *testing.T) {
			err := authorizer.Check(t.Context(), principal(scenario.groups...), scenario.verb, scenario.resource)
			if scenario.allowed {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
		})
	}

	t.Run("Given a control-plane session, when it gets an Agent in a namespace not in the policy, assert that it is allowed", func(t *testing.T) {
		ctx := auth.AuthSessionTo(t.Context(), auth.ControlPlaneSession{})
		require.NoError(t, authorizer.Check(ctx, auth.Principal{}, auth.VerbGet, auth.Resource{Type: "Agent", Namespace: "kagent", Name: "a"}))
	})
}

func TestScope(t *testing.T) {
	scenarios := []struct {
		name         string
		groups       []any
		resourceType string
		want         authorization.AuthorizationScope
	}{
		{
			name:         "Given an owner of team-a and an editor of team-b, when it lists Agents, assert that the scope is both namespaces",
			groups:       []any{"/projects/team-a/roles/owner", "/projects/team-b/roles/editor"},
			resourceType: "Agent",
			want:         namespaceScope("team-a", "team-b"),
		},
		{
			name:         "Given an editor of team-b, when it lists ModelConfigs, assert that the scope is team-b",
			groups:       []any{"/projects/team-b/roles/editor"},
			resourceType: "ModelConfig",
			want:         namespaceScope("team-b"),
		},
		{
			name:         "Given a viewer of team-a, when it lists Agents, assert that the scope is empty",
			groups:       []any{"/projects/team-a/roles/viewer"},
			resourceType: "Agent",
			want:         authorization.AuthorizationScope{Kind: authorization.ScopeNone},
		},
		{
			name:         "Given a caller with no groups, when it lists Agents, assert that the scope is empty",
			resourceType: "Agent",
			want:         authorization.AuthorizationScope{Kind: authorization.ScopeNone},
		},
		{
			name:         "Given an admin, when it lists Agents, assert that the scope is everything",
			groups:       []any{"/platform/owners"},
			resourceType: "Agent",
			want:         authorization.AuthorizationScope{Kind: authorization.ScopeAll},
		},
		{
			name:         "Given an owner of team-a, when it lists Substrate actors, assert that the scope is empty",
			groups:       []any{"/projects/team-a/roles/owner"},
			resourceType: "SubstrateActor",
			want:         authorization.AuthorizationScope{Kind: authorization.ScopeNone},
		},
	}
	authorizer := newTestAuthorizer(t, testPolicy)
	for _, scenario := range scenarios {
		t.Run(scenario.name, func(t *testing.T) {
			got, err := authorizer.Scope(t.Context(), principal(scenario.groups...), auth.VerbList, scenario.resourceType)
			require.NoError(t, err)
			require.Equal(t, scenario.want, got)
		})
	}
}

const viewerPolicy = `
adminGroups: ["/platform/owners"]
namespaces:
  team-a:
    change: ["/projects/team-a/roles/owner", "/projects/team-a/roles/editor"]
    use: ["/projects/team-a/roles/viewer"]
  team-b: ["/projects/team-b/roles/owner"]
`

// Every type that a service checks, so that a viewer's rights are the ones listed
// here and no more.
func TestViewerMayUseAgentsAndNothingElse(t *testing.T) {
	const session = "0190"
	named := func(kind string) auth.Resource { return auth.Resource{Type: kind, Namespace: "team-a", Name: "x"} }
	verbs := []auth.Verb{auth.VerbGet, auth.VerbList, auth.VerbCreate, auth.VerbUpdate, auth.VerbDelete, "stop"}
	reading := []auth.Verb{auth.VerbGet, auth.VerbList}
	talking := []auth.Verb{auth.VerbGet, auth.VerbList, auth.VerbCreate, auth.VerbUpdate}
	scenarios := []struct {
		resource auth.Resource
		allowed  []auth.Verb
	}{
		{resource: named("Agent"), allowed: reading},
		{resource: named("AgentTemplate"), allowed: reading},
		{resource: named("Harness"), allowed: reading},
		{resource: auth.Resource{Type: "SystemNamespaces"}, allowed: reading},
		{resource: auth.Resource{Type: "Session"}, allowed: talking},
		{resource: auth.Resource{Type: "Session", Name: session}, allowed: talking},
		{resource: auth.Resource{Type: "Session", Namespace: "team-a"}, allowed: talking},
		{resource: auth.Resource{Type: "Session", Namespace: "team-a", Name: session}, allowed: talking},
		{resource: auth.Resource{Type: "Session", Name: session + "/shares"}},
		{resource: auth.Resource{Type: "Session", Name: "shares/" + session}},
		{resource: auth.Resource{Type: "Session", Namespace: "team-a", Name: session + "/shares"}},
		{resource: auth.Resource{Type: "Session", Namespace: "team-a", Name: session + "/pushNotificationConfigs"}},
		{resource: auth.Resource{Type: "Session", Namespace: "team-a", Name: "/pushNotificationConfigs"}},
		{resource: auth.Resource{Type: "Session", Namespace: "team-b", Name: session}},
		{resource: auth.Resource{Type: "Agent", Namespace: "team-b", Name: "x"}},
		{resource: auth.Resource{Type: "SessionAllCreators"}},
		{resource: auth.Resource{Type: "SystemSummary"}},
		{resource: auth.Resource{Type: "Checkpoint", Name: "x"}},
		{resource: auth.Resource{Type: "Memory", Name: "team-a/x"}},
		{resource: auth.Resource{Type: "Sandbox", Name: "x"}},
		{resource: auth.Resource{Type: "ScheduledRun"}},
		{resource: named("ScheduledRun")},
		{resource: named("ModelConfig")},
		{resource: named("ModelProviderConfig")},
		{resource: named("ToolServer")},
		{resource: named("PromptTemplate")},
		{resource: named("SandboxTemplate")},
		{resource: named("EgressPolicy")},
		{resource: named("WorkerPool")},
		{resource: named("NewKindOfKagent")},
	}
	authorizer := newTestAuthorizer(t, viewerPolicy)
	viewer := principal("/projects/team-a/roles/viewer")
	for _, scenario := range scenarios {
		for _, verb := range verbs {
			name := fmt.Sprintf("Given a viewer of team-a, when it asks to %s %+v, assert that only using agents is allowed", verb, scenario.resource)
			t.Run(name, func(t *testing.T) {
				err := authorizer.Check(t.Context(), viewer, verb, scenario.resource)
				if slices.Contains(scenario.allowed, verb) {
					require.NoError(t, err)
				} else {
					require.Error(t, err)
				}
			})
		}
	}
}

func TestViewerScope(t *testing.T) {
	authorizer := newTestAuthorizer(t, viewerPolicy)
	none := authorization.AuthorizationScope{Kind: authorization.ScopeNone}
	viewer := []any{"/projects/team-a/roles/viewer"}
	both := []any{"/projects/team-a/roles/viewer", "/projects/team-b/roles/owner"}
	scenarios := []struct {
		name         string
		groups       []any
		resourceType string
		want         authorization.AuthorizationScope
	}{
		{name: "Given a viewer of team-a, when it lists Agents, assert that the scope is team-a", groups: viewer, resourceType: "Agent", want: namespaceScope("team-a")},
		{name: "Given a viewer of team-a, when it lists namespaces, assert that the scope is team-a", groups: viewer, resourceType: "Namespace", want: namespaceScope("team-a")},
		{name: "Given a viewer of team-a, when it lists ModelConfigs, assert that the scope is empty", groups: viewer, resourceType: "ModelConfig", want: none},
		{name: "Given a viewer of team-a, when it lists Substrate workers, assert that the scope is empty", groups: viewer, resourceType: "SubstrateWorker", want: none},
		{name: "Given a viewer of team-a who owns team-b, when it lists Agents, assert that the scope is both", groups: both, resourceType: "Agent", want: namespaceScope("team-a", "team-b")},
		{name: "Given a viewer of team-a who owns team-b, when it lists ModelConfigs, assert that the scope is team-b", groups: both, resourceType: "ModelConfig", want: namespaceScope("team-b")},
	}
	for _, scenario := range scenarios {
		t.Run(scenario.name, func(t *testing.T) {
			got, err := authorizer.Scope(t.Context(), principal(scenario.groups...), auth.VerbList, scenario.resourceType)
			require.NoError(t, err)
			require.Equal(t, scenario.want, got)
		})
	}
}

func TestPolicyReload(t *testing.T) {
	owner := principal("/projects/team-c/roles/owner")
	agent := auth.Resource{Type: "Agent", Namespace: "team-c", Name: "a"}

	t.Run("Given a policy without team-c, when the file grants team-c, assert that its owner is allowed", func(t *testing.T) {
		authorizer := newTestAuthorizer(t, testPolicy)
		require.Error(t, authorizer.Check(t.Context(), owner, auth.VerbGet, agent))

		replacePolicy(t, authorizer.path, testPolicy+`  team-c: ["/projects/team-c/roles/owner"]`+"\n")
		require.NoError(t, authorizer.Check(t.Context(), owner, auth.VerbGet, agent))
	})

	t.Run("Given a policy granting team-c, when the file becomes invalid, assert that the last valid policy stays in force", func(t *testing.T) {
		authorizer := newTestAuthorizer(t, testPolicy+`  team-c: ["/projects/team-c/roles/owner"]`+"\n")

		replacePolicy(t, authorizer.path, "namespaces: [not, a, map]\n")
		require.NoError(t, authorizer.Check(t.Context(), owner, auth.VerbGet, agent))
	})

	t.Run("Given an invalid policy file, when it is replaced by a valid one, assert that the valid one takes effect", func(t *testing.T) {
		authorizer := newTestAuthorizer(t, testPolicy)
		replacePolicy(t, authorizer.path, "namespaces: [not, a, map]\n")
		require.Error(t, authorizer.Check(t.Context(), owner, auth.VerbGet, agent))

		replacePolicy(t, authorizer.path, testPolicy+`  team-c: ["/projects/team-c/roles/owner"]`+"\n")
		require.NoError(t, authorizer.Check(t.Context(), owner, auth.VerbGet, agent))
	})

	t.Run("Given a changed policy file that cannot be read, when it becomes readable, assert that the change takes effect", func(t *testing.T) {
		authorizer := newTestAuthorizer(t, testPolicy)
		replacePolicy(t, authorizer.path, testPolicy+`  team-c: ["/projects/team-c/roles/owner"]`+"\n")
		require.NoError(t, os.Chmod(authorizer.path, 0))
		if _, err := os.ReadFile(authorizer.path); err == nil {
			t.Skip("file permissions do not restrict this user")
		}
		require.Error(t, authorizer.Check(t.Context(), owner, auth.VerbGet, agent))

		require.NoError(t, os.Chmod(authorizer.path, 0o600))
		require.NoError(t, authorizer.Check(t.Context(), owner, auth.VerbGet, agent))
	})

	t.Run("Given a long reload interval, when the file changes, assert that the policy read first stays in force", func(t *testing.T) {
		path := writePolicy(t, testPolicy)
		authorizer, err := NewAuthorizer(path, time.Hour)
		require.NoError(t, err)

		replacePolicy(t, path, testPolicy+`  team-c: ["/projects/team-c/roles/owner"]`+"\n")
		require.Error(t, authorizer.Check(t.Context(), owner, auth.VerbGet, agent))
	})
}

func TestNewAuthorizerRejectsInvalidPolicies(t *testing.T) {
	scenarios := []struct {
		name   string
		policy string
	}{
		{name: "Given an unknown field, when the policy is read, assert that it is rejected", policy: "adminGroup: [x]\n"},
		{name: "Given an empty group, when the policy is read, assert that it is rejected", policy: "namespaces: {team-a: [\"\"]}\n"},
		{name: "Given an invalid namespace, when the policy is read, assert that it is rejected", policy: "namespaces: {Team_A: [x]}\n"},
		{name: "Given an unknown list of a namespace, when the policy is read, assert that it is rejected", policy: "namespaces: {team-a: {view: [x]}}\n"},
		{name: "Given an empty group that may use agents, when the policy is read, assert that it is rejected", policy: "namespaces: {team-a: {use: [\"\"]}}\n"},
	}
	for _, scenario := range scenarios {
		t.Run(scenario.name, func(t *testing.T) {
			_, err := NewAuthorizer(writePolicy(t, scenario.policy), 0)
			require.Error(t, err)
		})
	}

	t.Run("Given no file, when the policy is read, assert that it is rejected", func(t *testing.T) {
		_, err := NewAuthorizer(filepath.Join(t.TempDir(), "missing.yaml"), 0)
		require.Error(t, err)
	})
}

func TestGroupsClaim(t *testing.T) {
	authorizer := newTestAuthorizer(t, "groupsClaim: roles\nnamespaces: {team-a: [editors]}\n")
	agent := auth.Resource{Type: "Agent", Namespace: "team-a", Name: "a"}

	t.Run("Given a custom groups claim, when the caller lists the group in it, assert that it is allowed", func(t *testing.T) {
		caller := auth.Principal{ID: "u", Claims: map[string]any{"roles": []string{"editors"}}}
		require.NoError(t, authorizer.Check(t.Context(), caller, auth.VerbGet, agent))
	})

	t.Run("Given a custom groups claim, when the caller lists the group in the groups claim, assert that it is denied", func(t *testing.T) {
		require.Error(t, authorizer.Check(t.Context(), principal("editors"), auth.VerbGet, agent))
	})
}

func TestGroupsClaimAsString(t *testing.T) {
	t.Run("Given a groups claim that is one string, when the caller presents it, assert that the group is granted", func(t *testing.T) {
		authorizer := newTestAuthorizer(t, testPolicy)
		caller := auth.Principal{ID: "u", Claims: map[string]any{"groups": "/projects/team-a/roles/owner"}}
		require.NoError(t, authorizer.Check(t.Context(), caller, auth.VerbGet, auth.Resource{Type: "Agent", Namespace: "team-a", Name: "a"}))
	})
}

func TestEmpty(t *testing.T) {
	t.Run("Given a policy with no grants, when it is read, assert that it is empty", func(t *testing.T) {
		require.True(t, newTestAuthorizer(t, "{}\n").Empty())
	})
	t.Run("Given a policy with grants, when it is read, assert that it is not empty", func(t *testing.T) {
		require.False(t, newTestAuthorizer(t, testPolicy).Empty())
	})
}

func newTestAuthorizer(t *testing.T, policy string) *Authorizer {
	t.Helper()
	authorizer, err := NewAuthorizer(writePolicy(t, policy), 0)
	require.NoError(t, err)
	return authorizer
}

func writePolicy(t *testing.T, policy string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "authorization.yaml")
	require.NoError(t, os.WriteFile(path, []byte(policy), 0o600))
	return path
}

// replacePolicy writes a new policy and moves its modification time forward,
// so the change is seen on file systems with a coarse clock.
func replacePolicy(t *testing.T, path, policy string) {
	t.Helper()
	info, err := os.Stat(path)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, []byte(policy), 0o600))
	later := info.ModTime().Add(time.Second)
	require.NoError(t, os.Chtimes(path, later, later))
}

func principal(groups ...any) auth.Principal {
	claims := map[string]any{"sub": "user"}
	if len(groups) > 0 {
		claims["groups"] = groups
	}
	return auth.Principal{ID: "user", Claims: claims}
}

func namespaceScope(namespaces ...string) authorization.AuthorizationScope {
	return authorization.AuthorizationScope{
		Kind: authorization.ScopeAnyOf,
		AnyOf: []authorization.ScopeClause{{All: []authorization.ScopePredicate{{
			Attribute: authorization.AttributeNamespace,
			Operator:  authorization.ScopeIn,
			Values:    namespaces,
		}}}},
	}
}

func TestAdd(t *testing.T) {
	path := filepath.Join(t.TempDir(), "namespaces.yaml")
	file, err := namespacefile.Open(path, 0)
	require.NoError(t, err)
	authorizer := newTestAuthorizer(t, testPolicy)
	authorizer.Add(file)
	allowed := func(group, namespace string) bool {
		return authorizer.Check(t.Context(), principal(group), auth.VerbCreate, auth.Resource{Type: "Agent", Namespace: namespace, Name: "a"}) == nil
	}
	require.True(t, allowed("/projects/team-a/roles/owner", "team-a"))
	require.False(t, allowed("/projects/team-c/roles/owner", "team-c"))

	require.NoError(t, os.WriteFile(path, []byte(`namespaces: {team-c: ["/projects/team-c/roles/owner"], team-a: ["/projects/team-a/roles/viewer"]}`), 0o600))
	require.True(t, allowed("/projects/team-c/roles/owner", "team-c"))
	require.False(t, allowed("/projects/team-c/roles/owner", "team-b"))
	require.True(t, allowed("/projects/team-a/roles/viewer", "team-a"))
	require.True(t, allowed("/projects/team-a/roles/owner", "team-a"), "the policy's own grants stay")
	scope, err := authorizer.Scope(t.Context(), principal("/projects/team-c/roles/owner"), auth.VerbGet, "Agent")
	require.NoError(t, err)
	require.Equal(t, namespaceScope("team-c"), scope)

	replacePolicy(t, path, `namespaces: {team-c: {change: ["/projects/team-c/roles/owner"], use: ["/projects/team-c/roles/viewer"]}, team-a: {use: ["/projects/team-a/roles/viewer"]}}`)
	reads := func(group, namespace string) bool {
		return authorizer.Check(t.Context(), principal(group), auth.VerbGet, auth.Resource{Type: "Agent", Namespace: namespace, Name: "a"}) == nil
	}
	for _, team := range []string{"team-a", "team-c"} {
		require.True(t, allowed("/projects/"+team+"/roles/owner", team))
		require.True(t, reads("/projects/"+team+"/roles/viewer", team))
		require.False(t, allowed("/projects/"+team+"/roles/viewer", team))
	}

	replacePolicy(t, path, "namespaces: {}")
	require.False(t, allowed("/projects/team-c/roles/owner", "team-c"))
	require.False(t, allowed("/projects/team-a/roles/viewer", "team-a"))
	require.True(t, allowed("/projects/team-a/roles/owner", "team-a"))
}
