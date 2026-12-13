package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func testDownloader(t *testing.T, ttl string, source http.HandlerFunc) func(string) *httptest.ResponseRecorder {
	t.Helper()
	dir := t.TempDir()
	file := filepath.Join(dir, "config.yaml")
	write(t, file, fmt.Sprintf("concurrency: 2\nnot_found_ttl: %s\nsites:\n  shop.local:\n    source: http://origin.local\n    upload: %s/upload\n", ttl, dir))
	cfg, err := loadConfig(file)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cfg.close)
	h := newServer(cfg, localTransport(source)).Handler
	return func(path string) *httptest.ResponseRecorder {
		r := httptest.NewRecorder()
		h.ServeHTTP(r, httptest.NewRequest("GET", "http://shop.local/upload/"+path, nil))
		return r
	}
}

func TestSharedDownloadsRespectLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		release := make(chan struct{})
		get := testDownloader(t, "1m", func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			<-release
			w.Header().Set("Content-Type", "image/png")
			fmt.Fprint(w, imageBytes)
		})
		paths := []string{"a.png?w=1", "a.png?w=2", "b.png", "c.png"}
		results := make(chan *httptest.ResponseRecorder, len(paths))
		for _, p := range paths {
			go func() { results <- get(p) }()
		}
		synctest.Wait()
		if n := calls.Load(); n != 2 {
			t.Errorf("concurrent requests = %d, want 2", n)
		}
		close(release)
		for range paths {
			r := <-results
			if r.Code != 200 || r.Body.String() != imageBytes {
				t.Errorf("bad response: %v", r)
			}
		}
		if n := calls.Load(); n != 3 {
			t.Errorf("downloads = %d, want 3", n)
		}
	})
}

func TestMissingResourceExpires(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		get := testDownloader(t, "1m", func(w http.ResponseWriter, r *http.Request) {
			if calls.Add(1) == 1 {
				w.WriteHeader(404)
				return
			}
			w.Header().Set("Content-Type", "image/png")
			fmt.Fprint(w, imageBytes)
		})
		if get("a.png?w=1").Code != 404 {
			t.Fatal("expected 404")
		}
		time.Sleep(59 * time.Second)
		if get("a.png?w=2").Code != 404 || calls.Load() != 1 {
			t.Error("expected cached 404")
		}
		time.Sleep(time.Second)
		if get("a.png").Code != 200 || calls.Load() != 2 {
			t.Error("expected retry after expiry")
		}
	})
}

func TestZeroTTLDisablesMissingCache(t *testing.T) {
	var calls atomic.Int32
	get := testDownloader(t, "0s", func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusNotFound)
	})
	for range 2 {
		if get("absent.png").Code != http.StatusNotFound {
			t.Fatal("expected 404")
		}
	}
	if calls.Load() != 2 {
		t.Fatal("404 cached with zero TTL")
	}
}
