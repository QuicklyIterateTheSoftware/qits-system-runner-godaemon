package runner

import (
	"log/slog"
	"sync"
)

// WarnOnce logs each distinct message once per process: a stub's "not ported"
// is worth one line, not one per estate.
type WarnOnce struct {
	mu   sync.Mutex
	seen map[string]bool
}

// Warn logs msg at WARN the first time it is seen.
func (w *WarnOnce) Warn(log *slog.Logger, msg string) {
	w.mu.Lock()
	if w.seen == nil {
		w.seen = map[string]bool{}
	}
	first := !w.seen[msg]
	w.seen[msg] = true
	w.mu.Unlock()
	if first && log != nil {
		log.Warn(msg)
	}
}
