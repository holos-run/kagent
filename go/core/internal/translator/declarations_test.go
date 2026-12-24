package translator_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/kagent-dev/kagent/go/api/v1alpha3"
	"github.com/kagent-dev/kagent/go/core/internal/translator"
)

func TestCompileAgentRequiresDeclarations(t *testing.T) {
	approved := v1alpha3.ToolBinding{MCP: &v1alpha3.MCPToolBinding{
		Server: corev1.TypedObjectReference{Kind: "RemoteMCPServer", Name: "payments"}, RequireApproval: true,
	}}
	plain := v1alpha3.ToolBinding{MCP: &v1alpha3.MCPToolBinding{Server: approved.MCP.Server}}
	listed := v1alpha3.ToolBinding{MCP: &v1alpha3.MCPToolBinding{Server: approved.MCP.Server, Tools: []string{"refund"}}}
	both := v1alpha3.ToolBinding{MCP: &v1alpha3.MCPToolBinding{Server: approved.MCP.Server, Tools: []string{"refund"}, RequireApproval: true}}
	// The server offers this one tool, so the list is complete for now.
	server := remoteMCPServer("payments", "https://pay.example.com/mcp")
	server.Status.DiscoveredTools = []*v1alpha3.MCPTool{{Name: "refund"}}
	child := &v1alpha3.AgentTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: "payer", Namespace: "test"},
		Spec:       v1alpha3.AgentTemplateSpec{ModelConfig: &v1alpha3.ObjectReference{Name: "default-model"}, Tools: []v1alpha3.ToolBinding{approved}},
	}
	subagent := v1alpha3.ToolBinding{SubAgent: &v1alpha3.SubAgentToolBinding{
		Name: "payer", Description: "pays", TemplateRef: &corev1.LocalObjectReference{Name: child.Name},
	}}
	types := map[string]func(*v1alpha3.HarnessSpec){
		"kagent": func(s *v1alpha3.HarnessSpec) { s.Kagent = &v1alpha3.KagentHarness{} },
		"byo": func(s *v1alpha3.HarnessSpec) {
			s.BYO = &v1alpha3.BYOHarness{}
			s.Workload.Command = []string{"/agent"}
		},
	}
	const approval, toolList = translator.ApprovalDeclaration, translator.ToolListDeclaration
	for _, tt := range []struct {
		name     string
		tool     v1alpha3.ToolBinding
		declares map[string]string
		missing  []string
	}{
		{name: "nothing needed", tool: plain},
		{name: "approval declared", tool: approved, declares: map[string]string{approval: "true"}},
		{name: "approval not declared", tool: approved, missing: []string{approval}},
		{name: "approval declared false", tool: approved, declares: map[string]string{approval: "false"}, missing: []string{approval}},
		{name: "subagent approval declared", tool: subagent, declares: map[string]string{approval: "true"}},
		{name: "subagent approval not declared", tool: subagent, missing: []string{approval}},
		{name: "tool list declared", tool: listed, declares: map[string]string{toolList: "true"}},
		{name: "tool list not declared", tool: listed, declares: map[string]string{approval: "true"}, missing: []string{toolList}},
		{name: "both declared", tool: both, declares: map[string]string{approval: "true", toolList: "true"}},
		{name: "neither declared", tool: both, missing: []string{approval, toolList}},
	} {
		for kind, set := range types {
			t.Run(tt.name+"/"+kind, func(t *testing.T) {
				harness := &v1alpha3.Harness{
					ObjectMeta: metav1.ObjectMeta{Name: "runner", Namespace: "test"},
					Spec: v1alpha3.HarnessSpec{
						Workload:  v1alpha3.HarnessWorkload{Image: new("example.com/agent@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")},
						Substrate: v1alpha3.RuntimeSubstratePolicy{WorkerPoolRef: corev1.LocalObjectReference{Name: "default"}, SnapshotPolicy: v1alpha3.RuntimeSnapshotPolicy{Location: "snapshots"}},
					},
				}
				set(&harness.Spec)
				harness.Annotations = tt.declares
				template := &v1alpha3.AgentTemplate{Spec: v1alpha3.AgentTemplateSpec{
					ModelConfig: &v1alpha3.ObjectReference{Name: "default-model"}, Tools: []v1alpha3.ToolBinding{tt.tool},
				}}
				_, err := compiler(t, modelConfig(), harness, child, server).
					CompileAgent(t.Context(), inlineAgent(harness, template))
				if len(tt.missing) == 0 {
					require.NoError(t, err)
					return
				}
				var undeclared *translator.UndeclaredHarnessError
				require.ErrorAs(t, err, &undeclared)
				require.Equal(t, "runner", undeclared.Harness.Name)
				require.False(t, undeclared.Missing)
				require.Len(t, undeclared.Problems, len(tt.missing))
				for _, annotation := range tt.missing {
					require.ErrorContains(t, err, annotation)
				}
				require.ErrorContains(t, err, `RemoteMCPServer "payments"`)
			})
		}
	}
}

// Another failure must not hide the need, since it would leave the last good
// revision in use.
func TestCompileAgentChecksApprovalBeforeOtherReferences(t *testing.T) {
	harness := &v1alpha3.Harness{
		ObjectMeta: metav1.ObjectMeta{Name: "runner", Namespace: "test"},
		Spec:       v1alpha3.HarnessSpec{Kagent: &v1alpha3.KagentHarness{}},
	}
	approved := v1alpha3.ToolBinding{MCP: &v1alpha3.MCPToolBinding{
		Server: corev1.TypedObjectReference{Kind: "RemoteMCPServer", Name: "payments"}, RequireApproval: true,
	}}
	gone := v1alpha3.ToolBinding{SubAgent: &v1alpha3.SubAgentToolBinding{Name: "gone", TemplateRef: &corev1.LocalObjectReference{Name: "gone"}}}
	template := &v1alpha3.AgentTemplate{Spec: v1alpha3.AgentTemplateSpec{
		ModelConfig: &v1alpha3.ObjectReference{Name: "missing-model"}, Tools: []v1alpha3.ToolBinding{gone, approved},
	}}
	for name, objects := range map[string][]any{"harness exists": {harness}, "harness is gone": nil} {
		t.Run(name, func(t *testing.T) {
			_, err := compiler(t, objects...).CompileAgent(t.Context(), inlineAgent(harness, template))
			var undeclared *translator.UndeclaredHarnessError
			require.ErrorAs(t, err, &undeclared)
			require.Equal(t, objects == nil, undeclared.Missing)
			require.ErrorContains(t, err, `RemoteMCPServer "payments"`)
		})
	}

	plain := template.DeepCopy()
	plain.Spec.Tools = nil
	_, err := compiler(t).CompileAgent(t.Context(), inlineAgent(harness, plain))
	require.ErrorContains(t, err, "not found")
	var undeclared *translator.UndeclaredHarnessError
	require.NotErrorAs(t, err, &undeclared, "an Agent that needs nothing keeps its last good revision")
}

// Whether a list is complete changes with the server, so kagent does not look.
func TestCompileAgentToolListDoesNotDependOnTheServer(t *testing.T) {
	harness := &v1alpha3.Harness{
		ObjectMeta: metav1.ObjectMeta{Name: "runner", Namespace: "test"},
		Spec:       v1alpha3.HarnessSpec{Claude: &v1alpha3.ClaudeHarness{}},
	}
	template := &v1alpha3.AgentTemplate{Spec: v1alpha3.AgentTemplateSpec{Tools: []v1alpha3.ToolBinding{{MCP: &v1alpha3.MCPToolBinding{
		Server: corev1.TypedObjectReference{Kind: "RemoteMCPServer", Name: "payments"}, Tools: []string{"refund"},
	}}}}}
	server := func(tools ...string) *v1alpha3.RemoteMCPServer {
		server := remoteMCPServer("payments", "https://pay.example.com/mcp")
		for _, tool := range tools {
			server.Status.DiscoveredTools = append(server.Status.DiscoveredTools, &v1alpha3.MCPTool{Name: tool})
		}
		return server
	}
	for name, objects := range map[string][]any{
		"some of its tools": {harness, server("pay", "refund")},
		"all of its tools":  {harness, server("refund")},
		"not read yet":      {harness, server()},
		"gone":              {harness},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := compiler(t, objects...).CompileAgent(t.Context(), inlineAgent(harness, template))
			var undeclared *translator.UndeclaredHarnessError
			require.ErrorAs(t, err, &undeclared)
			require.EqualError(t, err, `Harness "runner" does not declare that it keeps an agent to a list of tools (annotation harnesses.holos.run/tool-list), which the Agent needs for RemoteMCPServer "payments" with a list of tools: name a Harness that declares it, or list no tools, which gives the Agent every tool of the server`)
		})
	}
}
