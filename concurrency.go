package main

import (
	"context"
	"net/http"
	"sync"
	"time"
)

type resourceKey struct{ host, path string }
type requestKey struct {
	resourceKey
	method string
}
type pendingDownload struct {
	done   chan struct{}
	result downloadResult
}

type downloads struct {
	slots       chan struct{}
	ttl         time.Duration
	timeout     time.Duration
	mu          sync.Mutex
	active      map[requestKey]*pendingDownload
	missing     map[resourceKey]time.Time
	nextCleanup time.Time
}

func newDownloads(cfg Config) *downloads {
	return &downloads{
		slots:   make(chan struct{}, cfg.Concurrency),
		ttl:     cfg.NotFoundTTL,
		timeout: cfg.Timeout,
		active:  make(map[requestKey]*pendingDownload),
		missing: make(map[resourceKey]time.Time),
	}
}

func (d *downloads) run(ctx context.Context, key requestKey, load func(context.Context) downloadResult) downloadResult {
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
	if now.Before(d.missing[key.resourceKey]) {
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
	d.mu.Unlock()

	// The shared timeout includes the queue and survives the first client disconnecting.
	shared, cancel := context.WithTimeout(context.WithoutCancel(ctx), d.timeout)
	defer cancel()
	var result downloadResult
	select {
	case d.slots <- struct{}{}:
		result = load(shared)
		<-d.slots
	case <-shared.Done():
		result.status = http.StatusGatewayTimeout
	}

	d.mu.Lock()
	if result.status == http.StatusNotFound && d.ttl > 0 {
		d.missing[key.resourceKey] = time.Now().Add(d.ttl)
	} else if result.status == http.StatusOK {
		delete(d.missing, key.resourceKey)
	}
	delete(d.active, key)
	pending.result = result
	close(pending.done)
	d.mu.Unlock()
	return result
}
