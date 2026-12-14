package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

type diagnostics struct {
	sync.Mutex
	strings.Builder
}

func (d *diagnostics) Write(p []byte) (int, error) {
	d.Lock()
	defer d.Unlock()
	return d.Builder.Write(p)
}
func (d *diagnostics) String() string { d.Lock(); defer d.Unlock(); return d.Builder.String() }

func TestServeReloadsSitesAndRecoversAfterInvalidConfig(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "config.yaml")
	sites := filepath.Join(dir, "sites.d")
	extra := filepath.Join(sites, "shop.yml")
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	main := "listen: " + ln.Addr().String() + "\nsites: {}\n"
	write(t, file, main)
	started, release := make(chan struct{}), make(chan struct{})
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/upload/slow.png" {
			close(started)
			<-release
		}
		serveImage(w, r)
	}))
	defer origin.Close()
	unblock := sync.OnceFunc(func() { close(release) })

	site := fmt.Sprintf("sites:\n  shop.local:\n    source: %s\n    upload: %s\n", origin.URL, dir)
	cfg, err := loadConfig(file)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	var log diagnostics
	done := make(chan error, 1)
	go func() { done <- serveConfig(ctx, file, cfg, ln, &log, 15*time.Millisecond) }()
	defer func() {
		unblock()
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	client := &http.Client{Timeout: 4 * time.Second}
	defer client.CloseIdleConnections()
	address := ln.Addr().String()
	stats := func() statistics {
		t.Helper()
		res, err := client.Get("http://" + address + "/stats")
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var snapshot statistics
		if err := json.NewDecoder(res.Body).Decode(&snapshot); err != nil {
			t.Fatal(err)
		}
		return snapshot
	}
	status := func(method, name string) int {
		req, _ := http.NewRequest(method, "http://"+address+"/upload/"+name, nil)
		req.Host = "shop.local"
		res, err := client.Do(req)
		if err != nil {
			return 0
		}
		io.Copy(io.Discard, res.Body)
		res.Body.Close()
		return res.StatusCode
	}
	method, name := "GET", "x.png"
	expect := func(code int, message string) {
		t.Helper()
		for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
			if status(method, name) == code && strings.Contains(log.String(), message) {
				return
			}
		}
		t.Fatalf("want %d and %q, got %d and %q", code, message, status(method, name), log.String())
	}
	expect(404, "")
	if err := os.Mkdir(sites, 0755); err != nil {
		t.Fatal(err)
	}
	write(t, extra, site)
	expect(200, "")
	slow := make(chan int, 1)
	go func() { slow <- status("GET", "slow.png") }()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("download did not start")
	}
	before := stats()
	if before.Active != 1 || before.Downloads != 1 || before.Sites != 1 {
		t.Fatal(before)
	}
	write(t, extra, site+"    exclude: [/upload/]\n")
	expect(404, "")
	during := stats()
	if during.Active != 1 || during.Downloads < before.Downloads {
		t.Fatal(during)
	}
	unblock()
	if code := <-slow; code != 200 {
		t.Fatalf("in-flight request: %d", code)
	}
	if finished := stats(); finished.Active != 0 || finished.Downloads != during.Downloads+1 {
		t.Fatal(finished)
	}
	write(t, extra, site)
	expect(200, "")
	write(t, extra, strings.Replace(site, origin.URL, origin.URL+"#", 1))
	expect(200, "fragment")
	write(t, extra, site)
	write(t, file, "invalid: SECRET\n")
	expect(200, "invalid YAML")
	if strings.Contains(log.String(), "SECRET") {
		t.Fatal("logged secret")
	}
	write(t, file, main+"max_bytes: 1\n")
	// HEAD can observe the new limit without populating the local copy.
	method, name = "HEAD", "limited.png"
	expect(413, "")
	method = "GET"
	expect(413, "")
	occupied, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer occupied.Close()
	nextAddress := occupied.Addr().String()
	write(t, file, strings.Replace(main, address, nextAddress, 1))
	expect(413, nextAddress)
	occupied.Close()
	address = nextAddress
	expect(200, "")
	if err := os.Remove(extra); err != nil {
		t.Fatal(err)
	}
	expect(404, "")
	if after := stats(); after.Active != 0 || after.Downloads < 2 || after.Sites != 0 {
		t.Fatal(after)
	}
}

func reloadSite(t *testing.T, source http.HandlerFunc) (*liveHandler, string, func(int, string, string)) {
	t.Helper()
	dir := t.TempDir()
	file := filepath.Join(dir, "config.yaml")
	h := new(liveHandler)
	m := newMonitor(io.Discard)
	return h, dir, func(limit int, folder, extra string) {
		write(t, file, fmt.Sprintf("concurrency: %d\nnot_found_ttl: 1m\nsites:\n  shop.local:\n    source: http://origin.local\n    upload: %s\n%s", limit, filepath.Join(dir, folder), extra))
		cfg, err := loadConfig(file)
		if err != nil {
			t.Fatal(err)
		}
		h.installTransport(cfg, m, localTransport(source))
	}
}

func TestReloadSharesDownloadsAndResizesLimitWhileQueued(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		unblock := sync.OnceFunc(func() { close(release) })
		defer unblock()
		started := make(chan string, 10)
		h, dir, install := reloadSite(t, func(w http.ResponseWriter, r *http.Request) {
			started <- r.URL.Path
			<-release
			serveImage(w, r)
		})
		defer h.replace(nil)
		get := func(name string) {
			go func() {
				res := serveTestRequest(h, "GET", "/upload/"+name+".png")
				if res.Code != 200 || res.Body.String() != imageBytes {
					t.Errorf("%s: %v", name, res)
				}
			}()
			synctest.Wait()
		}
		check := func(want int) {
			synctest.Wait()
			if len(started) != want {
				t.Errorf("source calls = %d, want %d", len(started), want)
			}
		}
		install(2, "old", "")
		get("a")
		get("b")
		install(1, "old", "  second.local:\n    source: http://origin.local\n    upload: "+t.TempDir()+"\n")
		get("a")
		get("c")
		check(2)
		release <- struct{}{}
		check(2)
		install(2, "old", "")
		check(3)
		get("c")
		check(3)
		install(3, "new", "")
		get("c")
		check(4)
		unblock()
		check(4)
		close(started)
		var paths []string
		for path := range started {
			paths = append(paths, path)
		}
		if strings.Join(paths, ",") != "/upload/a.png,/upload/b.png,/upload/c.png,/upload/c.png" {
			t.Errorf("source paths: %v", paths)
		}
		for _, folder := range []string{"old", "new"} {
			data, err := os.ReadFile(filepath.Join(dir, folder, "c.png"))
			if err != nil || string(data) != imageBytes {
				t.Errorf("%s copy: %v", folder, err)
			}
		}
	})
}

func TestReloadPreserves404UntilExpiryAndInvalidatesChangedCredentials(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		t.Setenv("TEST_NAME", "user")
		t.Setenv("TEST_PASSWORD", "secret")
		calls := 0
		second := "  second.local:\n    source: http://origin.local\n    upload: " + t.TempDir() + "\n"
		h, _, install := reloadSite(t, func(w http.ResponseWriter, r *http.Request) {
			calls++
			w.WriteHeader(404)
		})
		defer h.replace(nil)
		check := func(want int) {
			if res := serveTestRequest(h, "GET", "/upload/x.png"); res.Code != 404 || calls != want {
				t.Errorf("status %d calls %d, want 404 and %d", res.Code, calls, want)
			}
		}
		install(2, "old", "")
		check(1)
		time.Sleep(59 * time.Second)
		install(3, "old", second)
		check(1)
		time.Sleep(time.Second)
		check(2)
		other := func() {
			req := httptest.NewRequest("HEAD", "http://second.local/upload/x.png", nil)
			res := httptest.NewRecorder()
			h.ServeHTTP(res, req)
			if res.Code != 404 {
				t.Error(res.Code)
			}
		}
		other()
		auth := "    auth: {username: '${TEST_NAME}', password: '${TEST_PASSWORD}'}\n"
		install(3, "old", auth+second)
		other()
		check(4)
		t.Setenv("TEST_PASSWORD", "rotated")
		install(3, "old", auth+second)
		other()
		check(5)
		install(3, "old", auth+strings.Replace(second, "origin.local", "origin.local/new", 1))
		other()
		check(6)
	})
}
