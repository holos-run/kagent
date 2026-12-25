package translator_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/kagent-dev/kagent/go/api/v1alpha3"
	"github.com/kagent-dev/kagent/go/core/internal/translator"
)

func TestCompileAgentRefusesAWayAroundApproval(t *testing.T) {
	bind := func(server string, approval bool, tools ...string) v1alpha3.ToolBinding {
		return v1alpha3.ToolBinding{MCP: &v1alpha3.MCPToolBinding{
			Server: corev1.TypedObjectReference{Kind: "RemoteMCPServer", Name: server}, Tools: tools, RequireApproval: approval,
		}}
	}
	const address = "http://pay.test.svc.cluster.local/mcp"
	helper := func(tool v1alpha3.ToolBinding) (*v1alpha3.AgentTemplate, v1alpha3.ToolBinding) {
		return &v1alpha3.AgentTemplate{
			ObjectMeta: metav1.ObjectMeta{Name: "helper", Namespace: "test"},
			Spec:       v1alpha3.AgentTemplateSpec{ModelConfig: &v1alpha3.ObjectReference{Name: "default-model"}, Tools: []v1alpha3.ToolBinding{tool}},
		}, v1alpha3.ToolBinding{SubAgent: &v1alpha3.SubAgentToolBinding{
			Name: "helper", Description: "helps", TemplateRef: &corev1.LocalObjectReference{Name: "helper"},
		}}
	}
	free, viaFree := helper(bind("second", false))
	listed, viaListed := helper(bind("first", false, "read"))

	for _, tt := range []struct {
		name string
		// second is the address of the server second; first has address.
		second  string
		tools   []v1alpha3.ToolBinding
		objects []any
		want    string
	}{
		{name: "two servers with two addresses", second: "http://pay.test.svc.cluster.local/other", tools: []v1alpha3.ToolBinding{bind("first", true), bind("second", false)}},
		{name: "another port", second: "http://pay.test.svc.cluster.local:8080/mcp", tools: []v1alpha3.ToolBinding{bind("first", true), bind("second", false)}},
		{name: "no approval", second: address, tools: []v1alpha3.ToolBinding{bind("first", false), bind("second", false)}},
		{name: "approval on both", second: address, tools: []v1alpha3.ToolBinding{bind("first", true), bind("second", true)}},
		{name: "one address", second: address, tools: []v1alpha3.ToolBinding{bind("first", true, "pay"), bind("second", false, "read")}, want: `RemoteMCPServers "first" and "second" have the same address http://pay.test:80/mcp`},
		{name: "one address, the other order", second: address, tools: []v1alpha3.ToolBinding{bind("second", false), bind("first", true)}, want: `only the binding of "first" has requireApproval`},
		{name: "a short name", second: "http://pay/mcp", tools: []v1alpha3.ToolBinding{bind("first", true), bind("second", false)}, want: "the same address"},
		{name: "a port, a slash and a query", second: "HTTP://Pay.test.svc:80/mcp/?token=hidden", tools: []v1alpha3.ToolBinding{bind("first", true), bind("second", false)}, want: "the same address http://pay.test:80/mcp,"},
		{name: "in a subagent", second: address, tools: []v1alpha3.ToolBinding{bind("first", true), viaFree}, objects: []any{free}, want: "the same address"},
		{name: "one server with a list for each", second: "http://other/mcp", tools: []v1alpha3.ToolBinding{bind("first", true, "pay"), viaListed}, objects: []any{listed}},
		{name: "one server with a tool in both lists", second: "http://other/mcp", tools: []v1alpha3.ToolBinding{bind("first", true, "pay", "read"), viaListed}, objects: []any{listed}, want: `RemoteMCPServer "first" is bound with requireApproval and without it`},
		{name: "one server with no list", second: "http://other/mcp", tools: []v1alpha3.ToolBinding{bind("first", true), viaListed}, objects: []any{listed}, want: "give each binding a list of tools"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			harness := &v1alpha3.Harness{
				ObjectMeta: metav1.ObjectMeta{Name: "runner", Namespace: "test", Annotations: map[string]string{
					translator.ApprovalDeclaration: "true", translator.ToolListDeclaration: "true",
				}},
				Spec: v1alpha3.HarnessSpec{
					Kagent:    &v1alpha3.KagentHarness{},
					Substrate: v1alpha3.RuntimeSubstratePolicy{WorkerPoolRef: corev1.LocalObjectReference{Name: "default"}, SnapshotPolicy: v1alpha3.RuntimeSnapshotPolicy{Location: "snapshots"}},
				},
			}
			template := &v1alpha3.AgentTemplate{Spec: v1alpha3.AgentTemplateSpec{ModelConfig: &v1alpha3.ObjectReference{Name: "default-model"}, Tools: tt.tools}}
			objects := append([]any{modelConfig(), harness, remoteMCPServer("first", address), remoteMCPServer("second", tt.second)}, tt.objects...)
			_, err := compiler(t, objects...).CompileAgent(t.Context(), inlineAgent(harness, template))
			if tt.want == "" {
				require.NoError(t, err)
				return
			}
			var shared *translator.SharedAddressError
			require.ErrorAs(t, err, &shared)
			require.ErrorContains(t, err, tt.want)
			require.NotContains(t, err.Error(), "hidden")

			// A fault elsewhere does not hide it.
			_, err = compiler(t, objects[1:]...).CompileAgent(t.Context(), inlineAgent(harness, template))
			require.ErrorAs(t, err, &shared)
		})
	}
}
