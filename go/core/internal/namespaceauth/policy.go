// Package namespaceauth authorizes callers by the groups their credential
// carries. A policy file grants each namespace to a list of groups and names
// admin groups that may act in every namespace.
package namespaceauth

import (
	"fmt"
	"os"
	"slices"
	"strings"

	utilvalidation "k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/yaml"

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
type policy struct {
	// GroupsClaim names the principal claim that lists the caller's groups.
	// Empty selects "groups".
	GroupsClaim string `json:"groupsClaim,omitempty"`
	// AdminGroups may take every action in every namespace, and on resources
	// that belong to no namespace.
	AdminGroups []string `json:"adminGroups,omitempty"`
	// Namespaces grants each namespace to the groups that may act in it.
	Namespaces map[string][]string `json:"namespaces,omitempty"`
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
	if err := validateGroups(p.AdminGroups); err != nil {
		return nil, fmt.Errorf("adminGroups: %w", err)
	}
	for namespace, groups := range p.Namespaces {
		if problems := utilvalidation.IsDNS1123Label(namespace); len(problems) > 0 {
			return nil, fmt.Errorf("namespace %q: %s", namespace, strings.Join(problems, "; "))
		}
		if err := validateGroups(groups); err != nil {
			return nil, fmt.Errorf("namespace %q: %w", namespace, err)
		}
	}
	return p, nil
}

// with returns the policy with each of namespaces also granted to its groups.
func (p *policy) with(namespaces map[string][]string) *policy {
	merged := *p
	merged.Namespaces = make(map[string][]string, len(p.Namespaces)+len(namespaces))
	for _, grants := range []map[string][]string{p.Namespaces, namespaces} {
		for namespace, groups := range grants {
			merged.Namespaces[namespace] = slices.Concat(merged.Namespaces[namespace], groups)
		}
	}
	return &merged
}

func validateGroups(groups []string) error {
	if slices.Contains(groups, "") {
		return fmt.Errorf("group names must not be empty")
	}
	return nil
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

// allows reports whether groups include a group granted the namespace.
func (p *policy) allows(namespace string, groups []string) bool {
	return containsAny(p.Namespaces[namespace], groups)
}

// namespaces returns, in sorted order, the namespaces granted to groups.
func (p *policy) namespaces(groups []string) []string {
	var namespaces []string
	for namespace, granted := range p.Namespaces {
		if containsAny(granted, groups) {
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
