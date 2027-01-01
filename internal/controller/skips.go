package controller

import (
	"sync"

	"github.com/go-logr/logr"
)

// skipKey identifies one target that a source could not be copied to.
type skipKey struct {
	action, kind, sourceNamespace, sourceName, targetNamespace string
}

// skipTracker remembers the skipped targets of each source or profile, so the
// audit log records a skip once instead of on every self-heal pass.
type skipTracker struct {
	mu   sync.Mutex
	seen map[string]map[skipKey]string
}

// report logs the skips that are new or changed since the last pass for owner.
// An empty set forgets the owner.
func (s *skipTracker) report(log logr.Logger, mode, owner string, current map[skipKey]string) {
	s.mu.Lock()
	previous := s.seen[owner]
	if len(current) == 0 {
		delete(s.seen, owner)
	} else {
		if s.seen == nil {
			s.seen = map[string]map[skipKey]string{}
		}
		s.seen[owner] = current
	}
	s.mu.Unlock()
	for k, reason := range current {
		if old, ok := previous[k]; !ok || old != reason {
			auditLog(log, k.action, mode, k.kind, k.sourceNamespace, k.sourceName, k.targetNamespace, reason)
		}
	}
}
