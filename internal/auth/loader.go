package auth

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/enzzc/rade/internal/storage"
)

// Key is the object holding auth.json.
const Key = "auth.json"

// Loader serves auth.json from the bucket, reading it again once it is
// older than TTL. Editing users is one upload; it takes effect within TTL.
type Loader struct {
	Store  storage.Storage
	TTL    time.Duration
	Logger *slog.Logger
	// Now defaults to time.Now.
	Now func() time.Time

	mu      sync.Mutex
	cfg     *Config
	fetched time.Time
	lastErr string
}

// empty denies everything: it is used until a valid auth.json is read.
var empty = &Config{}

// Config returns the current configuration. If auth.json cannot be read
// or parsed, the last good one stays in use; with none, every request is
// denied.
func (l *Loader) Config(ctx context.Context) *Config {
	now := time.Now
	if l.Now != nil {
		now = l.Now
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.cfg != nil && now().Sub(l.fetched) < l.TTL {
		return l.cfg
	}
	cfg, err := l.load(ctx)
	l.fetched = now()
	if err != nil {
		if msg := err.Error(); msg != l.lastErr {
			l.lastErr = msg
			l.logger().Error("cannot use auth.json; keeping the previous version", "err", err)
		}
		if l.cfg == nil {
			l.cfg = empty
		}
		return l.cfg
	}
	if l.lastErr != "" {
		l.logger().Info("auth.json loaded")
		l.lastErr = ""
	}
	l.cfg = cfg
	return cfg
}

func (l *Loader) load(ctx context.Context) (*Config, error) {
	data, _, err := storage.ReadAll(ctx, l.Store, Key)
	if errors.Is(err, storage.ErrNotFound) {
		return nil, errors.New("no auth.json in the bucket: every request is denied")
	}
	if err != nil {
		return nil, err
	}
	return Parse(data)
}

func (l *Loader) logger() *slog.Logger {
	if l.Logger != nil {
		return l.Logger
	}
	return slog.Default()
}
