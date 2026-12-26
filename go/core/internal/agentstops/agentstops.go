// Package agentstops answers whether an Agent is stopped by the people of the
// platform, from the cluster's list of stops. kagent never writes that list.
package agentstops

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/holos-run/api/stops"
	"k8s.io/client-go/kubernetes"

	"github.com/kagent-dev/kagent/go/core/internal/service/serviceerrors"
	"github.com/kagent-dev/kagent/go/pkg/logging"
)

// Kind is the kind of an Agent in the list of stops.
const Kind = "Agent"

// Error says why an Agent takes no work. Its text is for the people who use the
// Agent, so callers return it only after they authorized the caller.
type Error struct {
	message string
	unknown bool
}

func (e *Error) Error() string { return e.message }

// Unknown reports that the list of stops is not read yet, so the caller may try again.
func (e *Error) Unknown() bool { return e.unknown }

// List is the cluster's list of stops. A nil List stops nothing: the controller
// has none unless it is configured.
type List struct {
	reader   *stops.Reader
	onChange func(namespace string)
}

// NewList returns the list whose part in Git is the ConfigMap name in namespace.
func NewList(ctx context.Context, client kubernetes.Interface, namespace, name string) *List {
	l := &List{reader: stops.NewReader(client, namespace, name, logging.FromContext(ctx))}
	l.reader.OnChange(func(project string) {
		if l.onChange != nil {
			l.onChange(project)
		}
	})
	return l
}

// Start reads the list until ctx ends. It waits at most wait for the first read:
// after that the controller runs, and refuses work until it has read the list.
func (l *List) Start(ctx context.Context, wait time.Duration) error {
	if err := l.reader.Start(ctx); err != nil {
		return fmt.Errorf("read the list of stops: %w", err)
	}
	waitCtx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	if err := l.reader.WaitForRead(waitCtx); err != nil && ctx.Err() == nil {
		logging.FromContext(ctx).ErrorContext(ctx, "the list of stops is not read yet, so agents take no work", "error", err)
	}
	return nil
}

// Check returns nil when the Agent may take work, and otherwise an *Error. While
// nobody knows, nothing starts.
func (l *List) Check(namespace, name string) error {
	if l == nil {
		return nil
	}
	held, err := l.reader.Stopped(namespace, Kind, name)
	switch {
	case len(held) > 0:
		return &Error{message: held[0].String()}
	case err != nil:
		return &Error{message: "kagent does not know yet whether this agent is stopped, so it takes no work. Try again in a moment.", unknown: true}
	}
	return nil
}

// Stopped returns the stop that holds for the Agent, or nil when there is none or
// when nobody knows.
func (l *List) Stopped(namespace, name string) *Error {
	var stopped *Error
	if errors.As(l.Check(namespace, name), &stopped) && !stopped.unknown {
		return stopped
	}
	return nil
}

// Holds reports whether a namespace has any stop, or may have one.
func (l *List) Holds(namespace string) bool {
	held, err := l.reader.Stops(namespace)
	return len(held) > 0 || err != nil
}

// OnChange has f called with each namespace whose stops change, and with each that
// has some at the start. f must not block. Call it once, before Start.
func (l *List) OnChange(f func(namespace string)) { l.onChange = f }

// ServiceError returns Check's answer as a service error, or nil when the Agent may
// take work.
func ServiceError(l *List, namespace, name string) error {
	var stopped *Error
	if !errors.As(l.Check(namespace, name), &stopped) {
		return nil
	}
	if stopped.unknown {
		return serviceerrors.NewUnavailable(stopped.message, stopped)
	}
	return serviceerrors.NewFailedPrecondition(stopped.message, stopped)
}
