// Package namespaceauth authorizes callers by the groups their credential
// carries. A policy file grants each namespace to the groups that may change what
// is in it and to the groups that may only talk to its agents, and names admin
// groups that may act in every namespace.
package namespaceauth

import (
	"fmt"
	"os"
	"slices"
	"strings"

	utilvalidation "k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/yaml"

	"github.com/kagent-dev/kagent/go/core/internal/namespacefile"
	"github.com/kagent-dev/kagent/go/core/pkg/auth"
)

// defaultGroupsClaim is the principal claim that lists the caller's groups.
const defaultGroupsClaim = "groups"

// policy is the authorization file. It is YAML or JSON:
//
//	groupsClaim: groups
//	adminGroups: ["/platform/owners"]
//	namespaces:
//	  team-a: ["/projects/team-a/roles/owner", "/projects/team-a/roles/editor"]
//	  team-b:
//	    change: ["/projects/team-b/roles/owner"]
//	    use: ["/projects/team-b/roles/viewer"]
type policy struct {
	// GroupsClaim names the principal claim that lists the caller's groups.
	// Empty selects "groups".
	GroupsClaim string `json:"groupsClaim,omitempty"`
	// AdminGroups may take every action in every namespace, and on resources
	// that belong to no namespace.
	AdminGroups []string `json:"adminGroups,omitempty"`
	// Namespaces grants each namespace to the groups that may act in it.
	Namespaces map[string]namespacefile.Grants `json:"namespaces,omitempty"`
}

// loadPolicy reads and validates the policy file at path.
func loadPolicy(path string) (*policy, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("failed to read authorization policy %s: %w", path, err)
	}
	p, err := parsePolicy(data)
	if err != nil {
		return nil, fmt.Errorf("failed to parse authorization policy %s: %w", path, err)
	}
	return p, nil
}

// parsePolicy decodes and validates a policy. Unknown fields are errors, so a
// misspelled key cannot silently grant or withhold access.
func parsePolicy(data []byte) (*policy, error) {
	p := &policy{}
	if err := yaml.UnmarshalStrict(data, p); err != nil {
		return nil, err
	}
	if p.GroupsClaim == "" {
		p.GroupsClaim = defaultGroupsClaim
	}
	if slices.Contains(p.AdminGroups, "") {
		return nil, fmt.Errorf("adminGroups: group names must not be empty")
	}
	for namespace, grants := range p.Namespaces {
		if problems := utilvalidation.IsDNS1123Label(namespace); len(problems) > 0 {
			return nil, fmt.Errorf("namespace %q: %s", namespace, strings.Join(problems, "; "))
		}
		if err := grants.Validate(); err != nil {
			return nil, fmt.Errorf("namespace %q: %w", namespace, err)
		}
	}
	return p, nil
}

// with returns the policy with each of namespaces also granted to its groups.
func (p *policy) with(namespaces map[string]namespacefile.Grants) *policy {
	merged := *p
	merged.Namespaces = make(map[string]namespacefile.Grants, len(p.Namespaces)+len(namespaces))
	for _, added := range []map[string]namespacefile.Grants{p.Namespaces, namespaces} {
		for namespace, grants := range added {
			merged.Namespaces[namespace] = merged.Namespaces[namespace].With(grants)
		}
	}
	return &merged
}

// groups returns the groups listed in the principal's groups claim, which may
// be one string or a list of strings. Any other claim yields no groups.
func (p *policy) groups(principal auth.Principal) []string {
	switch claim := principal.Claims[p.GroupsClaim].(type) {
	case string:
		return []string{claim}
	case []string:
		return claim
	case []any:
		groups := make([]string, 0, len(claim))
		for _, value := range claim {
			if group, ok := value.(string); ok {
				groups = append(groups, group)
			}
		}
		return groups
	default:
		return nil
	}
}

// isAdmin reports whether groups include an admin group.
func (p *policy) isAdmin(groups []string) bool {
	return containsAny(p.AdminGroups, groups)
}

// allows reports whether groups include a group granted the namespace. A group
// that may use its agents counts only when using is true.
func (p *policy) allows(namespace string, groups []string, using bool) bool {
	grants := p.Namespaces[namespace]
	return containsAny(grants.Change, groups) || using && containsAny(grants.Use, groups)
}

// namespaces returns, in sorted order, the namespaces that allows permits.
func (p *policy) namespaces(groups []string, using bool) []string {
	var namespaces []string
	for namespace := range p.Namespaces {
		if p.allows(namespace, groups, using) {
			namespaces = append(namespaces, namespace)
		}
	}
	slices.Sort(namespaces)
	return namespaces
}

func containsAny(set, values []string) bool {
	for _, value := range values {
		if slices.Contains(set, value) {
			return true
		}
	}
	return false
}
