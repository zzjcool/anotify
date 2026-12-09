package server

import (
	"net/http"
	"sort"
	"sync"
	"time"

	"github.com/zzjcool/anotify/internal/logging"
)

type inflightTracker struct {
	mu      sync.Mutex
	ids     map[string]int
	changed chan struct{}
}

func newInflightTracker() *inflightTracker {
	return &inflightTracker{ids: make(map[string]int), changed: make(chan struct{})}
}

func (t *inflightTracker) broadcastLocked() {
	close(t.changed)
	t.changed = make(chan struct{})
}

func (t *inflightTracker) begin(id string) func() {
	t.mu.Lock()
	t.ids[id]++
	t.broadcastLocked()
	t.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			t.mu.Lock()
			if t.ids[id]--; t.ids[id] <= 0 {
				delete(t.ids, id)
			}
			t.broadcastLocked()
			t.mu.Unlock()
		})
	}
}

func (t *inflightTracker) activeIDs() []string {
	t.mu.Lock()
	ids := make([]string, 0, len(t.ids))
	for id := range t.ids {
		ids = append(ids, id)
	}
	t.mu.Unlock()
	sort.Strings(ids)
	return ids
}

func (t *inflightTracker) wait(d time.Duration) []string {
	timer := time.NewTimer(d)
	defer timer.Stop()
	for {
		t.mu.Lock()
		if len(t.ids) == 0 {
			t.mu.Unlock()
			return nil
		}
		changed := t.changed
		t.mu.Unlock()
		select {
		case <-changed:
		case <-timer.C:
			return t.activeIDs()
		}
	}
}

func trackInflight(next http.Handler, t *inflightTracker) http.Handler {
	if t == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		done := t.begin(logging.RequestID(r.Context()))
		defer done()
		next.ServeHTTP(w, r)
	})
}
