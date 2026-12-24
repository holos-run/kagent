package translator_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/kagent-dev/kagent/go/api/v1alpha3"
	"github.com/kagent-dev/kagent/go/core/internal/translator"
)

func TestCompileAgentRequiresDeclaredApproval(t *testing.T) {
	approved := v1alpha3.ToolBinding{MCP: &v1alpha3.MCPToolBinding{
		Server: corev1.TypedObjectReference{Kind: "RemoteMCPServer", Name: "payments"}, RequireApproval: true,
	}}
	plain := v1alpha3.ToolBinding{MCP: &v1alpha3.MCPToolBinding{Server: approved.MCP.Server}}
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
	for _, tt := range []struct {
		name        string
		tool        v1alpha3.ToolBinding
		declaration string
		wantErr     bool
	}{
		{name: "no approval needs no declaration", tool: plain},
		{name: "declared", tool: approved, declaration: "true"},
		{name: "not declared", tool: approved, wantErr: true},
		{name: "declared false", tool: approved, declaration: "false", wantErr: true},
		{name: "subagent declared", tool: subagent, declaration: "true"},
		{name: "subagent not declared", tool: subagent, wantErr: true},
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
				if tt.declaration != "" {
					harness.Annotations = map[string]string{translator.ApprovalDeclaration: tt.declaration}
				}
				template := &v1alpha3.AgentTemplate{Spec: v1alpha3.AgentTemplateSpec{
					ModelConfig: &v1alpha3.ObjectReference{Name: "default-model"}, Tools: []v1alpha3.ToolBinding{tt.tool},
				}}
				_, err := compiler(t, modelConfig(), harness, child, remoteMCPServer("payments", "https://pay.example.com/mcp")).
					CompileAgent(t.Context(), inlineAgent(harness, template))
				if !tt.wantErr {
					require.NoError(t, err)
					return
				}
				var undeclared *translator.UndeclaredHarnessError
				require.ErrorAs(t, err, &undeclared)
				require.Equal(t, "runner", undeclared.Harness)
				require.ErrorContains(t, err, translator.ApprovalDeclaration)
				require.ErrorContains(t, err, `RemoteMCPServer "payments"`)
			})
		}
	}
}
