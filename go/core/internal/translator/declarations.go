package translator

import (
	"fmt"
	"slices"
	"strings"

	"istio.io/istio/pkg/kube/krt"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"

	"github.com/kagent-dev/kagent/go/api/v1alpha3"
)

// HarnessDeclarationDomain is the domain of the annotations by which a platform
// says what a Harness can do. A Harness has no field for it, and an image that
// kagent does not know would ignore a setting in silence. Whoever runs kagent
// keeps projects from writing them, since kagent believes what they say.
const HarnessDeclarationDomain = "harnesses.holos.run"

// ApprovalDeclaration, set to "true", declares that the Harness waits for a
// person before it runs a tool of a server bound with requireApproval.
const ApprovalDeclaration = HarnessDeclarationDomain + "/approval"

// ToolListDeclaration, set to "true", declares that the Harness gives an agent
// only the tools that its binding of a server lists. One that does not gives it
// the whole server.
const ToolListDeclaration = HarnessDeclarationDomain + "/tool-list"

// harnessDeclaration is something an Agent may need of its Harness, which the
// Harness has to declare before the Agent compiles.
type harnessDeclaration struct {
	annotation string
	// needs describes what in one template of the tree needs it, one entry
	// each, or returns nothing.
	needs func(*v1alpha3.AgentTemplateSpec) []string
	// ability completes "Harness x does not declare that it ...".
	ability string
	// remedy says what the Agent's author can do.
	remedy string
}

// harnessDeclarations holds every Harness type alike: a built-in type may run
// another image, so its type alone says nothing.
var harnessDeclarations = []harnessDeclaration{{
	annotation: ApprovalDeclaration,
	needs:      approvalBindings,
	ability:    "waits for a person before a tool runs",
	remedy:     "name a Harness that declares it",
}, {
	annotation: ToolListDeclaration,
	needs:      toolListBindings,
	ability:    "keeps an agent to a list of tools",
	remedy:     "name a Harness that declares it, or list no tools, which gives the Agent every tool of the server",
}}

// UndeclaredHarnessError reports an Agent that needs what its Harness does not
// declare, or whose Harness is gone, which declares nothing. Unlike other
// failures it also withdraws the Agent's last good revision, which may have been
// built without the need and would pass over it.
type UndeclaredHarnessError struct {
	Harness types.NamespacedName
	// Missing is whether the Harness does not exist.
	Missing bool
	// Problems has one sentence for each missing declaration.
	Problems []string
}

// Error implements error.
func (e *UndeclaredHarnessError) Error() string {
	problems := strings.Join(e.Problems, "; ")
	if e.Missing {
		return fmt.Sprintf("resolve Harness %q: not found; %s", e.Harness, problems)
	}
	return problems
}

// checkDeclarations compares what the Agent and its subagents need with what
// the Harness declares; harness is nil when it does not exist. It reads the
// templates as written and runs before any other reference is resolved, so that
// no other failure hides a need and leaves the last good revision in use.
func (c *Compiler) checkDeclarations(key types.NamespacedName, harness *v1alpha3.Harness, root *TemplateConfiguration) error {
	specs := c.reachableTemplates(root)
	var problems []string
	for _, declaration := range harnessDeclarations {
		if harness != nil && harness.Annotations[declaration.annotation] == "true" {
			continue
		}
		var needs []string
		for _, spec := range specs {
			needs = append(needs, declaration.needs(spec)...)
		}
		if len(needs) == 0 {
			continue
		}
		slices.Sort(needs)
		problems = append(problems, fmt.Sprintf(
			"Harness %q does not declare that it %s (annotation %s), which the Agent needs for %s: %s",
			key.Name, declaration.ability, declaration.annotation, strings.Join(slices.Compact(needs), ", "), declaration.remedy,
		))
	}
	if len(problems) == 0 {
		return nil
	}
	return &UndeclaredHarnessError{Harness: key, Missing: harness == nil, Problems: problems}
}

// reachableTemplates returns root and each template its subagents name, once,
// leaving out what does not exist. It does not judge the tree; resolveTree does.
func (c *Compiler) reachableTemplates(root *TemplateConfiguration) []*v1alpha3.AgentTemplateSpec {
	specs, seen := []*v1alpha3.AgentTemplateSpec{&root.Spec}, map[string]struct{}{}
	for i := 0; i < len(specs); i++ {
		for _, tool := range specs[i].Tools {
			if tool.SubAgent == nil || tool.SubAgent.TemplateRef == nil {
				continue
			}
			name := tool.SubAgent.TemplateRef.Name
			if _, ok := seen[name]; ok {
				continue
			}
			seen[name] = struct{}{}
			key := types.NamespacedName{Namespace: root.Namespace, Name: name}
			if child := krt.FetchOne(c.ctx, c.collections.AgentTemplates, krt.FilterObjectName(key)); child != nil {
				specs = append(specs, &(*child).Spec)
			}
		}
	}
	return specs
}

func approvalBindings(spec *v1alpha3.AgentTemplateSpec) []string {
	var servers []string
	for _, tool := range spec.Tools {
		if tool.MCP != nil && tool.MCP.RequireApproval {
			servers = append(servers, fmt.Sprintf("%s %q with requireApproval", ptr.Deref(tool.MCP.Server.Kind, "RemoteMCPServer"), tool.MCP.Server.Name))
		}
	}
	return servers
}

// toolListBindings holds each list alike, one that names every tool of the
// server and one of a server that kagent has not read yet too. Whether a list is
// complete is the server's to change: a tool that it adds later would reach an
// agent that does not list it.
func toolListBindings(spec *v1alpha3.AgentTemplateSpec) []string {
	var servers []string
	for _, tool := range spec.Tools {
		if tool.MCP != nil && len(tool.MCP.Tools) != 0 {
			servers = append(servers, fmt.Sprintf("%s %q with a list of tools", ptr.Deref(tool.MCP.Server.Kind, "RemoteMCPServer"), tool.MCP.Server.Name))
		}
	}
	return servers
}
