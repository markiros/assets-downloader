package main

import (
	"context"
	"net/http"
	"sync"
	"time"
)

type resourceKey struct {
	host       string
	generation uint64
	path       string
}
type requestKey struct {
	resourceKey
	method, destination string
}
type pendingDownload struct {
	done   chan struct{}
	result downloadResult
}

type downloads struct {
	limit, running int
	available      *sync.Cond
	ttl            time.Duration
	mu             sync.Mutex
	active         map[requestKey]*pendingDownload
	missing        map[resourceKey]time.Time
	nextCleanup    time.Time
}

func newDownloads(cfg Config) *downloads {
	d := &downloads{
		limit:   cfg.Concurrency,
		ttl:     cfg.NotFoundTTL,
		active:  make(map[requestKey]*pendingDownload),
		missing: make(map[resourceKey]time.Time),
	}
	d.available = sync.NewCond(&d.mu)
	return d
}

func (d *downloads) configure(cfg Config) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.limit = cfg.Concurrency
	d.ttl = cfg.NotFoundTTL
	if d.ttl == 0 {
		clear(d.missing)
	}
	d.available.Broadcast()
}

// The caller must hold d.mu.
func (d *downloads) hasCached404Locked(key resourceKey, now time.Time) bool {
	return now.Before(d.missing[key])
}

func (d *downloads) run(ctx context.Context, key requestKey, timeout time.Duration, load func(context.Context) downloadResult) downloadResult {
	d.mu.Lock()
	now := time.Now()
	if len(d.missing) > 0 && !now.Before(d.nextCleanup) {
		for k, expiry := range d.missing {
			if !now.Before(expiry) {
				delete(d.missing, k)
			}
		}
		d.nextCleanup = now.Add(d.ttl)
	}
	if d.hasCached404Locked(key.resourceKey, now) {
		d.mu.Unlock()
		return downloadResult{status: http.StatusNotFound}
	}
	if pending := d.active[key]; pending != nil {
		d.mu.Unlock()
		select {
		case <-pending.done:
			return pending.result
		case <-ctx.Done():
			return downloadResult{status: http.StatusGatewayTimeout}
		}
	}
	pending := &pendingDownload{done: make(chan struct{})}
	d.active[key] = pending

	// The timeout covers queueing and survives the first client disconnecting.
	shared, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
	defer cancel()
	if d.running >= d.limit {
		stop := context.AfterFunc(shared, func() {
			d.mu.Lock()
			d.available.Broadcast()
			d.mu.Unlock()
		})
		defer stop()
		for d.running >= d.limit && shared.Err() == nil && !d.hasCached404Locked(key.resourceKey, time.Now()) {
			d.available.Wait()
		}
	}
	var result downloadResult
	cached := d.hasCached404Locked(key.resourceKey, time.Now())
	switch {
	case shared.Err() != nil:
		result.status = http.StatusGatewayTimeout
	case cached:
		result.status = http.StatusNotFound
	default:
		d.running++
		d.mu.Unlock()
		result = load(shared)
		d.mu.Lock()
		d.running--
		// Publish the result under the same lock before waiters can proceed.
		d.available.Broadcast()
	}
	if !cached && result.status == http.StatusNotFound && d.ttl > 0 {
		// Concurrent GET and HEAD share the first unexpired 404.
		if now := time.Now(); !d.hasCached404Locked(key.resourceKey, now) {
			d.missing[key.resourceKey] = now.Add(d.ttl)
		}
	} else if result.status == http.StatusOK {
		delete(d.missing, key.resourceKey)
	}
	delete(d.active, key)
	pending.result = result
	close(pending.done)
	d.mu.Unlock()
	return result
}
