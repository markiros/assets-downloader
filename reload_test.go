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
