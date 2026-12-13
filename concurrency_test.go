package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"

	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func testDownloader(t *testing.T, ttl string, source http.HandlerFunc) func(string) *httptest.ResponseRecorder {
	t.Helper()
	srv, _ := newTestServer(t, source, "concurrency: 2\nnot_found_ttl: "+ttl+"\n")
	return func(path string) *httptest.ResponseRecorder {
		return serveTestRequest(srv.Handler, http.MethodGet, "/upload/"+path)
	}
}

func TestSharedDownloadsRespectLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		release := make(chan struct{})
		srv, _ := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			<-release
			w.Header().Set("Content-Type", "image/png")
			fmt.Fprint(w, imageBytes)
		}, "concurrency: 2\n")
		paths := []string{"a.png?w=1", "a.png?w=2", "b.png", "c.png"}
		results := make(chan *httptest.ResponseRecorder, len(paths))
		for _, p := range paths {
			go func() { results <- serveTestRequest(srv.Handler, "GET", "/upload/"+p) }()
		}
		synctest.Wait()
		if n := calls.Load(); n != 2 {
			t.Errorf("concurrent requests = %d, want 2", n)
		}
		if got := readStats(t, srv.Handler); got["active_downloads"] != 2 {
			t.Error(got)
		}
		close(release)
		for range paths {
			r := <-results
			if r.Code != 200 || r.Body.String() != imageBytes {
				t.Errorf("bad response: %v", r)
			}
		}
		if got := readStats(t, srv.Handler); got["downloads"] != 3 || got["bytes_downloaded"] != 3*int64(len(imageBytes)) {
			t.Error(got)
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

func TestConcurrentGetAndHeadShareFirst404WithoutExtendingTTL(t *testing.T) {
	for _, limit := range []int{1, 2} {
		t.Run(fmt.Sprintf("limit=%d", limit), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var calls atomic.Int32
				srv, _ := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
					n := calls.Add(1)
					if n > int32(limit) {
						w.Header().Set("Content-Type", "image/png")
						fmt.Fprint(w, imageBytes)
						return
					}
					time.Sleep(time.Duration(n) * time.Second)
					w.WriteHeader(http.StatusNotFound)
				}, fmt.Sprintf("concurrency: %d\nnot_found_ttl: 5s\n", limit))
				request := func(method string) int {
					return serveTestRequest(srv.Handler, method, "/upload/a.png").Code
				}
				done := make(chan int, 2)
				for _, method := range []string{"GET", "HEAD"} {
					go func() { done <- request(method) }()
				}
				for range 2 {
					if code := <-done; code != 404 {
						t.Errorf("status = %d, want 404", code)
					}
				}
				if n := calls.Load(); int(n) != limit {
					t.Fatalf("origin calls = %d, want %d", n, limit)
				}
				// The first 404 arrives at 1s, the last at limit seconds.
				time.Sleep(time.Duration(6-limit)*time.Second - time.Nanosecond)
				if code := request("GET"); code != 404 || calls.Load() != int32(limit) {
					t.Fatalf("before expiry: status %d, calls %d, want 404 and %d", code, calls.Load(), limit)
				}
				time.Sleep(time.Nanosecond)
				if code := request("GET"); code != 200 || calls.Load() != int32(limit+1) {
					t.Errorf("at expiry: status %d, calls %d, want 200 and %d", code, calls.Load(), limit+1)
				}
			})
		})
	}
}
