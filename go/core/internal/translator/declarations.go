package translator

import (
	"fmt"
	"slices"
	"strings"
)

// HarnessDeclarationDomain is the domain of the annotations by which a platform
// says what a Harness can do. A Harness has no field for it, and an image that
// kagent does not know would ignore a setting in silence. Whoever runs kagent
// keeps projects from writing them, since kagent believes what they say.
const HarnessDeclarationDomain = "harnesses.holos.run"

// ApprovalDeclaration, set to "true", declares that the Harness waits for a
// person before it runs a tool of a server bound with requireApproval.
const ApprovalDeclaration = HarnessDeclarationDomain + "/approval"

// harnessDeclaration is something an Agent may need of its Harness, which the
// Harness has to declare before the Agent compiles.
type harnessDeclaration struct {
	annotation string
	// needs describes what in one agent of the tree needs it, one entry each,
	// or returns nothing.
	needs func(*AgentInput) []string
	// ability completes "Harness x does not declare that it ...".
	ability string
}

// harnessDeclarations holds every Harness type alike: a built-in type may run
// another image, so its type alone says nothing.
var harnessDeclarations = []harnessDeclaration{{
	annotation: ApprovalDeclaration,
	needs:      approvalBindings,
	ability:    "waits for a person before a tool runs",
}}

// UndeclaredHarnessError reports an Agent that needs what its Harness does not
// declare. Unlike other incompatibilities it also withdraws the Agent's last
// good revision, which was built without the need and would pass over it.
type UndeclaredHarnessError struct {
	Harness string
	// Problems has one sentence for each missing declaration.
	Problems []string
}

// Error implements error.
func (e *UndeclaredHarnessError) Error() string {
	return strings.Join(e.Problems, "; ")
}

// checkDeclarations compares what the Agent and its subagents need with what
// the Harness declares.
func checkDeclarations(harness *HarnessConfiguration, root *AgentInput) error {
	var problems []string
	for _, declaration := range harnessDeclarations {
		if harness.Source.Annotations[declaration.annotation] == "true" {
			continue
		}
		if needs := treeNeeds(root, declaration.needs); len(needs) != 0 {
			problems = append(problems, fmt.Sprintf(
				"Harness %q does not declare that it %s (annotation %s), which the Agent needs for %s: name a Harness that declares it",
				harness.Name, declaration.ability, declaration.annotation, strings.Join(needs, ", "),
			))
		}
	}
	if len(problems) == 0 {
		return nil
	}
	return &UndeclaredHarnessError{Harness: harness.Name, Problems: problems}
}

func treeNeeds(agent *AgentInput, needs func(*AgentInput) []string) []string {
	found := needs(agent)
	for _, shared := range agent.Shared {
		found = append(found, treeNeeds(shared.Agent, needs)...)
	}
	slices.Sort(found)
	return slices.Compact(found)
}

func approvalBindings(agent *AgentInput) []string {
	var servers []string
	for _, tool := range agent.MCPTools {
		if tool.Binding.RequireApproval {
			servers = append(servers, fmt.Sprintf("RemoteMCPServer %q with requireApproval", tool.Server.Name))
		}
	}
	return servers
}
