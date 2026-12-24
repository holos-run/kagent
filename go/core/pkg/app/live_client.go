package app

import (
	"context"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/kagent-dev/kagent/go/pkg/logging"
)

// namespacesFileInterval bounds how often the namespaces file is checked for
// changes.
const namespacesFileInterval = 5 * time.Second

// liveClient makes the manager's client for namespaces that change while the
// controller runs. It reads from the API server, since the namespaces of the
// manager's cache are fixed when it starts.
func liveClient(namespaces func() []string) client.NewClientFunc {
	return func(config *rest.Config, options client.Options) (client.Client, error) { //nolint:forbidigo // TODO(#3235): migrate to apiclient.Client
		options.Cache = nil
		direct, err := client.New(config, options)
		if err != nil {
			return nil, err
		}
		return namespacedClient{Client: direct, namespaces: namespaces}, nil
	}
}

// namespacedClient lists in each watched namespace when a list names none, as a
// cache of several namespaces does.
type namespacedClient struct {
	client.Client //nolint:forbidigo // TODO(#3235): migrate to apiclient.Client
	namespaces    func() []string
}

func (c namespacedClient) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	options := client.ListOptions{}
	options.ApplyOptions(opts)
	if _, clusterScoped := list.(*corev1.NamespaceList); clusterScoped || options.Namespace != "" {
		return c.Client.List(ctx, list, opts...)
	}
	var items []k8sruntime.Object
	for _, namespace := range c.namespaces() {
		part := list.DeepCopyObject().(client.ObjectList)
		err := c.Client.List(ctx, part, append(slices.Clip(opts), client.InNamespace(namespace))...)
		if apierrors.IsForbidden(err) {
			// The controller's RoleBinding there is gone, as it is while the
			// namespace is deleted. That must not break the lists of the others.
			logging.FromContext(ctx).WarnContext(ctx, "leave a namespace out of a list", "namespace", namespace, "error", err)
			continue
		}
		if err != nil {
			return err
		}
		found, err := meta.ExtractList(part)
		if err != nil {
			return err
		}
		items = append(items, found...)
	}
	return meta.SetList(list, items)
}
