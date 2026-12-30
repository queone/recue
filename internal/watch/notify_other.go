//go:build !darwin

package watch

import "errors"

// Notifier is not available on this system; the follower rescans instead.
type Notifier struct{ C chan struct{} }

// NewNotifier reports that file events are not available here.
func NewNotifier() (*Notifier, error) {
	return nil, errors.New("file events are not available on this system")
}

// Watch does nothing.
func (n *Notifier) Watch([]string) {}
