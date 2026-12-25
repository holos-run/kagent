package translator

import (
	"fmt"
	"net"
	"net/url"
	"slices"
	"strings"

	"istio.io/istio/pkg/kube/krt"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"

	"github.com/kagent-dev/kagent/go/api/v1alpha3"
)

// SharedAddressError reports an Agent that could pass by a requireApproval,
// since another binding without it reaches the same MCP server. Like
// UndeclaredHarnessError it withdraws the Agent's last good revision, which may
// be the same Agent from before kagent looked for this.
type SharedAddressError struct {
	Problem string
}

// Error implements error.
func (e *SharedAddressError) Error() string { return e.Problem }

// checkSharedAddresses compares the MCP bindings of the Agent and its subagents
// that ask for approval with those that do not, by the address of the server.
//
// Two RemoteMCPServers with one address are one server under two names, and a
// Harness may give an agent all of a server that it binds. So a tool that waits
// for a person under one name would run without one under the other. One
// RemoteMCPServer may be bound twice, with and without approval, when each binding
// lists tools of its own.
//
// It reads the templates as written, and leaves out what does not exist, so that no
// other failure hides the problem.
func (c *Compiler) checkSharedAddresses(root *TemplateConfiguration) error {
	type binding struct {
		server  types.NamespacedName
		address string
		tools   []string
	}
	var approved, free []binding
	for _, spec := range c.reachableTemplates(root) {
		for _, tool := range spec.Tools {
			if tool.MCP == nil {
				continue
			}
			key := (v1alpha3.ObjectReference{Name: tool.MCP.Server.Name, Namespace: ptr.Deref(tool.MCP.Server.Namespace, "")}).NamespacedName(root.Namespace)
			server := krt.FetchOne(c.ctx, c.collections.RemoteMCPServers, krt.FilterObjectName(key))
			if server == nil {
				continue
			}
			b := binding{server: key, address: serverAddress((*server).Spec.URL, key.Namespace), tools: tool.MCP.Tools}
			if tool.MCP.RequireApproval {
				approved = append(approved, b)
			} else {
				free = append(free, b)
			}
		}
	}
	for _, a := range approved {
		for _, f := range free {
			if a.address != f.address {
				continue
			}
			if a.server != f.server {
				return &SharedAddressError{Problem: fmt.Sprintf(
					"RemoteMCPServers %q and %q have the same address %s, and only the binding of %q has requireApproval, so its tools could run without a person through %q: bind one of the two, or set requireApproval on both",
					a.server.Name, f.server.Name, a.address, a.server.Name, f.server.Name,
				)}
			}
			if len(a.tools) == 0 || len(f.tools) == 0 || slices.ContainsFunc(a.tools, func(t string) bool { return slices.Contains(f.tools, t) }) {
				return &SharedAddressError{Problem: fmt.Sprintf(
					"RemoteMCPServer %q is bound with requireApproval and without it, and the two bindings share tools, which could run without a person: give each binding a list of tools, with no tool in both",
					a.server.Name,
				)}
			}
		}
	}
	return nil
}

// serverAddress is raw in the one form that two spellings of an address share.
// It leaves out the user, the query and the fragment, which do not say which
// server answers and can hold a secret. A name with no dot, and one that ends in
// .svc, is a Service of the cluster. It cannot see that two names lead to one
// server.
func serverAddress(raw, namespace string) string {
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Hostname() == "" {
		return raw
	}
	scheme, host, port := strings.ToLower(parsed.Scheme), strings.TrimSuffix(strings.ToLower(parsed.Hostname()), "."), parsed.Port()
	host = strings.TrimSuffix(strings.TrimSuffix(host, ".cluster.local"), ".svc")
	if !strings.Contains(host, ".") && !strings.Contains(host, ":") {
		host += "." + namespace
	}
	if port == "" {
		port = map[string]string{"http": "80", "https": "443"}[scheme]
	}
	return scheme + "://" + net.JoinHostPort(host, port) + strings.TrimSuffix(parsed.JoinPath().EscapedPath(), "/")
}
