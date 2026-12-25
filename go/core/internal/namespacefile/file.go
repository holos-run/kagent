// Package namespacefile reads the namespaces that another program adds while the
// controller runs, and the groups that may act in each.
package namespacefile

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	utilvalidation "k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/yaml"

	"github.com/kagent-dev/kagent/go/pkg/logging"
)

// content is the file. It is YAML or JSON:
//
//	namespaces:
//	  team-a: ["/projects/team-a/roles/owner", "/projects/team-a/roles/editor"]
//	  team-b: {change: ["/projects/team-b/roles/owner"], use: ["/projects/team-b/roles/viewer"]}
//	  team-c: []
//
// It has no field for admin groups, so its writer cannot grant more than the
// namespaces that it adds.
type content struct {
	Namespaces map[string]Grants `json:"namespaces,omitempty"`
}

// File is a file of namespaces that is read again when it changes.
type File struct {
	path     string
	interval time.Duration

	mu         sync.Mutex
	namespaces map[string]Grants
	revision   int
	checked    time.Time
	modTime    time.Time
	size       int64
}

// Open reads the file at path, and then checks it for changes at most once per
// interval. The file may be absent, since its writer may start later. A file
// that does not parse is an error here; later it is logged, and the last valid
// content stays in force.
func Open(path string, interval time.Duration) (*File, error) {
	f := &File{path: path, interval: interval}
	if err := f.read(); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	f.checked = time.Now()
	return f, nil
}

// Namespaces returns each namespace with its groups, and a revision that changes
// with them. The caller must not change the map.
func (f *File) Namespaces(ctx context.Context) (map[string]Grants, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if now := time.Now(); now.Sub(f.checked) >= f.interval {
		f.checked = now
		// A file that is gone keeps its last content: a namespace leaves the
		// list only when a file that was read does not name it.
		if err := f.read(); err != nil && (f.revision > 0 || !errors.Is(err, fs.ErrNotExist)) {
			logging.FromContext(ctx).ErrorContext(ctx, "failed to read the namespaces file, keeping the last one read", "path", f.path, "error", err)
		}
	}
	return f.namespaces, f.revision
}

// Names returns the namespaces in sorted order.
func (f *File) Names(ctx context.Context) []string {
	namespaces, _ := f.Namespaces(ctx)
	names := make([]string, 0, len(namespaces))
	for name := range namespaces {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

// read reads the file if it changed. A file that does not parse is reported once
// and not read again until it changes.
func (f *File) read() error {
	info, err := os.Stat(f.path)
	if err != nil {
		return err
	}
	if info.ModTime().Equal(f.modTime) && info.Size() == f.size {
		return nil
	}
	data, err := os.ReadFile(f.path)
	if err != nil {
		return err
	}
	f.modTime, f.size = info.ModTime(), info.Size()
	namespaces, err := parse(data)
	if err != nil {
		return fmt.Errorf("failed to parse namespaces file %s: %w", f.path, err)
	}
	f.namespaces = namespaces
	f.revision++
	return nil
}

func parse(data []byte) (map[string]Grants, error) {
	c := content{}
	if err := yaml.UnmarshalStrict(data, &c); err != nil {
		return nil, err
	}
	for namespace, grants := range c.Namespaces {
		if problems := utilvalidation.IsDNS1123Label(namespace); len(problems) > 0 {
			return nil, fmt.Errorf("namespace %q: %s", namespace, strings.Join(problems, "; "))
		}
		if err := grants.Validate(); err != nil {
			return nil, fmt.Errorf("namespace %q: %w", namespace, err)
		}
	}
	return c.Namespaces, nil
}
