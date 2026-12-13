package main

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestNginxPrintsOnlySelectedSiteAndRejectsUnsafePaths(t *testing.T) {
	file := filepath.Join(t.TempDir(), "config.yaml")
	write(t, file, sample+"      /images/: /tmp/local images\n")
	got := invoke(t, true, "nginx", "z.local", "--config", file)
	for _, want := range []string{"/upload/", "/images/", "/tmp/local images/", "try_files", "proxy_pass http://127.0.0.1:8090;", "proxy_set_header Host z.local;"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in %s", want, got)
		}
	}
	if strings.Contains(got, "example.org") {
		t.Error("source leaked into nginx config")
	}
	invoke(t, false, "nginx", "--config", file, "unknown.local")
	invoke(t, false, "nginx", "--config", file)
	write(t, file, strings.Replace(sample, "/tmp/example", "/tmp/$host", 1))
	invoke(t, false, "nginx", "--config", file, "z.local")
}

func localListener(t *testing.T, addr string) net.Listener {
	t.Helper()
	l, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func startNginx(t *testing.T, bin, dir, include string) string {
	t.Helper()
	port := localListener(t, "127.0.0.1:0")
	addr := port.Addr().String()
	port.Close()
	write(t, filepath.Join(dir, "assets.conf"), include)
	write(t, filepath.Join(dir, "nginx.conf"), fmt.Sprintf(`daemon off;
master_process off;
pid nginx.pid;
error_log stderr;
events {}
http {
 access_log off;
 client_body_temp_path body;
 proxy_temp_path proxy;
 fastcgi_temp_path fastcgi;
 scgi_temp_path scgi;
 uwsgi_temp_path uwsgi;
 server {
  listen %s;
  include assets.conf;
 }
}
`, addr))
	args := []string{"-p", dir + "/", "-c", "nginx.conf", "-e", "stderr"}
	if out, err := exec.Command(bin, append(args, "-t")...).CombinedOutput(); err != nil {
		t.Fatalf("nginx -t: %v %s", err, out)
	}
	cmd := exec.Command(bin, args...)
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Signal(os.Interrupt); cmd.Wait() })
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		conn, err := net.DialTimeout("tcp", addr, 100*time.Millisecond)
		if err == nil {
			conn.Close()
			return "http://" + addr
		}
	}
	t.Fatal("nginx did not start")
	return ""
}

func TestNginxServesLocalCopyWhileDownloaderIsStoppedAndRefetchesAfterRemoval(t *testing.T) {
	bin, err := exec.LookPath("nginx")
	if err != nil {
		t.Skip("nginx not installed")
	}
	dir := t.TempDir()
	var hits atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.URL.Path != "/media/sub/a b.png" || r.URL.RawQuery != "" {
			t.Errorf("source URI %s", r.RequestURI)
		}
		serveImage(w, r)
	}))
	defer origin.Close()
	ln := localListener(t, "127.0.0.1:0")
	addr := ln.Addr().String()
	file := filepath.Join(dir, "config.yaml")
	images := filepath.Join(dir, "site images")
	write(t, file, fmt.Sprintf("listen: %s\nsites:\n  shop.local:\n    source: %s\n    exclude: [/media/private/]\n    paths:\n      /media/: %s\n", addr, origin.URL, images))
	include := invoke(t, true, "nginx", "--config", file, "shop.local")
	base := startNginx(t, bin, dir, include)
	url := base + "/media/sub/a%20b.png?v=2"
	start := func(listener net.Listener) *http.Server {
		cfg, err := loadConfig(file)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(cfg.close)
		srv := newServer(cfg, nil)
		go srv.Serve(listener)
		t.Cleanup(func() { srv.Close() })
		return srv
	}
	client := http.Client{Timeout: 4 * time.Second}
	defer client.CloseIdleConnections()
	copyPath := filepath.Join(images, "sub", "a b.png")
	check := func(want int32) {
		t.Helper()
		res, err := client.Get(url)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		data, err := io.ReadAll(res.Body)
		if err != nil || res.StatusCode != 200 || string(data) != imageBytes || hits.Load() != want {
			t.Fatalf("response %d, error %v, hits %d", res.StatusCode, err, hits.Load())
		}
		disk, err := os.ReadFile(copyPath)
		if err != nil || string(disk) != imageBytes {
			t.Fatalf("copy mismatch: %v", err)
		}
	}
	srv := start(ln)
	check(1)
	if err := srv.Close(); err != nil {
		t.Fatal(err)
	}
	check(1)
	if err := os.Mkdir(filepath.Join(images, "private"), 0755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(images, "private", "x.png"), imageBytes)
	res, err := client.Get(base + "/media/private/x.png")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 404 {
		t.Fatalf("excluded local file: %d", res.StatusCode)
	}
	if err := os.Remove(copyPath); err != nil {
		t.Fatal(err)
	}
	start(localListener(t, addr))
	check(2)
}
