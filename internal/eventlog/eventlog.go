// Package eventlog writes the control events NR10 asks for (every limit received, applied,
// verified; failsafe; sessions) as JSON lines, one file per month, kept for years.
package eventlog

import (
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Log appends events to <dir>/events-YYYY-MM.jsonl. A nil *Log or empty dir only logs to slog.
type Log struct {
	mu  sync.Mutex
	dir string
	now func() time.Time
}

func New(dir string) (*Log, error) {
	if dir != "" {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			return nil, err
		}
	}
	return &Log{dir: dir, now: time.Now}, nil
}

// Event writes one event: kind plus key/value details.
func (l *Log) Event(kind string, kv ...interface{}) {
	attrs := map[string]interface{}{}
	for i := 0; i+1 < len(kv); i += 2 {
		if k, ok := kv[i].(string); ok {
			attrs[k] = kv[i+1]
		}
	}
	slog.Info(kind, kv...)
	if l == nil || l.dir == "" {
		return
	}
	now := l.now()
	attrs["time"] = now.Format(time.RFC3339Nano)
	attrs["event"] = kind
	b, err := json.Marshal(attrs)
	if err != nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	f, err := os.OpenFile(filepath.Join(l.dir, "events-"+now.Format("2006-01")+".jsonl"),
		os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o640)
	if err != nil {
		slog.Error("event log", "err", err)
		return
	}
	defer f.Close()
	_, _ = f.Write(append(b, '\n'))
}
