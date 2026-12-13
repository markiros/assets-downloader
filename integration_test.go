package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func buildCLI(t *testing.T, dir, id string) string {
	t.Helper()
	bin := filepath.Join(dir, "assets-downloader")
	args := []string{"build", "-o", bin}
	if id != "" {
		args = append(args, "-ldflags", "-X main.agentLabel="+id+" -X main.unitName="+id+".service")
	}
	cmd := exec.Command("go", append(args, ".")...)
	if data, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build: %v %s", err, data)
	}
	return bin
}

func runCLI(t *testing.T, bin string, args ...string) string {
	t.Helper()
	cmd := exec.Command(bin, args...)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	data, err := cmd.Output()
	if err != nil {
		t.Fatalf("%v: %v %s", args, err, stderr.String())
	}
	return string(data)
}

func TestServiceBinaryUsesIsolatedName(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip()
	}
	dir := t.TempDir()
	id := "local.assets-test-" + strings.ToLower(rand.Text())
	bin := buildCLI(t, dir, id)
	file := filepath.Join(dir, "test.yaml")
	addr := freeAddress(t)
	write(t, file, fmt.Sprintf("listen: %s\nsites: {}\n", addr))
	if !t.Run("verify-name", func(t *testing.T) {
		home := fakeManagers(t)
		runCLI(t, bin, "service", "install", "--config", file)
		data, err := os.ReadFile(filepath.Join(home, "calls"))
		if err != nil || !strings.Contains(string(data), id) {
			t.Fatalf("test service name missing: %s %v", data, err)
		}
	}) {
		return
	}
	t.Run("native", func(t *testing.T) {
		if os.Getenv("ASSETS_TEST_SERVICE") != "1" {
			t.Skip("set ASSETS_TEST_SERVICE=1 to register a temporary user service")
		}
		if runtime.GOOS == "darwin" {
			t.Setenv("HOME", dir)
		}
		installed := true
		t.Cleanup(func() {
			if installed {
				runCLI(t, bin, "service", "uninstall")
			}
		})
		runCLI(t, bin, "service", "install", "--config", file)
		waitHealth(t, addr, true)
		if strings.TrimSpace(runCLI(t, bin, "service", "status")) == "" {
			t.Fatal("empty status")
		}
		runCLI(t, bin, "service", "stop")
		waitHealth(t, addr, false)
		runCLI(t, bin, "service", "start")
		waitHealth(t, addr, true)
		// A restart must load the new listen address.
		next := freeAddress(t)
		write(t, file, fmt.Sprintf("listen: %s\nsites: {}\n", next))
		runCLI(t, bin, "service", "restart")
		waitHealth(t, next, true)
		runCLI(t, bin, "service", "uninstall")
		installed = false
		waitHealth(t, next, false)
	})
}

func freeAddress(t *testing.T) string {
	t.Helper()
	l := localListener(t, "127.0.0.1:0")
	defer l.Close()
	return l.Addr().String()
}

func waitHealth(t *testing.T, addr string, up bool) {
	t.Helper()
	client := http.Client{Timeout: 500 * time.Millisecond}
	defer client.CloseIdleConnections()
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		res, err := client.Get("http://" + addr + "/health")
		if err != nil {
			if !up {
				return
			}
			continue
		}
		res.Body.Close()
		if up && res.StatusCode == 200 {
			return
		}
	}
	t.Fatalf("service %s did not reach running=%v", addr, up)
}

func startCLI(t *testing.T, bin, file, addr string) (func(), *diagnostics) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	cmd := exec.CommandContext(ctx, bin, "serve", "--config", file)
	logs := new(diagnostics)
	cmd.Stderr = logs
	if err := cmd.Start(); err != nil {
		cancel()
		t.Fatal(err)
	}
	stop := sync.OnceFunc(func() {
		cancel()
		if err := cmd.Wait(); err != nil && cmd.ProcessState.ExitCode() != -1 {
			t.Errorf("serve: %v %s", err, logs.String())
		}
	})
	t.Cleanup(stop)
	waitHealth(t, addr, true)
	return stop, logs
}

func processStats(t *testing.T, addr string) statistics {
	t.Helper()
	client := http.Client{Timeout: 2 * time.Second}
	defer client.CloseIdleConnections()
	res, err := client.Get("http://" + addr + "/stats")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var stats statistics
	if err := json.NewDecoder(res.Body).Decode(&stats); err != nil {
		t.Fatal(err)
	}
	return stats
}

func TestServeSharesCopiesAndResetsNegativeCacheOnReload(t *testing.T) {
	dir, root, outside := t.TempDir(), t.TempDir(), t.TempDir()
	linkDirectory(t, outside, filepath.Join(root, "escape"))
	var missing, downloads atomic.Int32
	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			t.Error("credentials forwarded to CDN")
		}
		if r.URL.Path == "/upload/shared.png" {
			w.Header().Set("Content-Type", "image/png")
			io.WriteString(w, testPNG(2))
			return
		}
		serveImage(w, r)
	}))
	defer cdn.Close()
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if u, p, ok := r.BasicAuth(); !ok || u != "reader" || p != "test-secret" {
			t.Error("missing source credentials")
		}
		switch r.URL.Path {
		case "/upload/missing.png":
			missing.Add(1)
			http.NotFound(w, r)
		case "/upload/fake.png":
			w.Header().Set("Content-Type", "image/png")
			fmt.Fprint(w, "<html>error</html>")
		case "/upload/shared.png":
			downloads.Add(1)
			http.Redirect(w, r, cdn.URL+"/image.png", 302)
		default:
			serveImage(w, r)
		}
	}))
	defer origin.Close()
	t.Setenv("TEST_SOURCE_USER", "reader")
	t.Setenv("TEST_SOURCE_PASSWORD", "test-secret")
	addr := freeAddress(t)
	file := filepath.Join(dir, "config.yaml")
	config := fmt.Sprintf(`listen: %s
log_format: json
sites:
  shop.local:
    source: %s
    upload: %s
    auth:
      username: ${TEST_SOURCE_USER}
      password: ${TEST_SOURCE_PASSWORD}
    allowed_redirect_hosts: [127.0.0.1]
`, addr, origin.URL, root)
	write(t, file, config)
	stop, logs := startCLI(t, buildCLI(t, dir, ""), file, addr)
	client := http.Client{Timeout: 4 * time.Second}
	defer client.CloseIdleConnections()
	request := func(method, host, path string, status int) {
		t.Helper()
		req, err := http.NewRequest(method, "http://"+addr+"/upload/"+path, nil)
		if err != nil {
			t.Error(err)
			return
		}
		req.Host = host
		res, err := client.Do(req)
		if err != nil {
			t.Error(err)
			return
		}
		defer res.Body.Close()
		body, err := io.ReadAll(res.Body)
		want := imageBytes
		if host == "other.local" {
			want = testPNG(2)
		}
		if method == "HEAD" {
			want = ""
		}
		if err != nil || res.StatusCode != status || status == 200 && string(body) != want || method == "HEAD" && len(body) != 0 {
			t.Errorf("%s %s: %d %q %v", method, path, res.StatusCode, body, err)
		}
	}
	request("HEAD", "shop.local", "head.png", 200)
	request("GET", "shop.local", "fake.png", 502)
	request("GET", "shop.local", "escape/file.png", 500)
	assertEntryCount(t, outside, 0)
	assertEntryCount(t, root, 1)
	request("GET", "shop.local", "missing.png", 404)
	request("HEAD", "shop.local", "missing.png?v=2", 404)
	if missing.Load() != 1 {
		t.Error("404 was not cached")
	}
	var group sync.WaitGroup
	for i := range 8 {
		group.Go(func() { request("GET", "shop.local", fmt.Sprintf("shared.png?v=%d", i), 200) })
	}
	group.Wait()
	if downloads.Load() != 1 {
		t.Errorf("downloads: %d", downloads.Load())
	}
	if stats := processStats(t, addr); stats.Downloads != 1 || stats.Bytes != int64(len(imageBytes)) || stats.NotFound != 2 || stats.Errors != 2 {
		t.Errorf("stats: %+v", stats)
	}
	write(t, file, config+fmt.Sprintf("  other.local:\n    source: %s\n    upload: %s\n", cdn.URL, root))
	deadline := time.Now().Add(6 * time.Second)
	for processStats(t, addr).Sites != 2 {
		if time.Now().After(deadline) {
			t.Fatalf("reload: %s", logs.String())
		}
		time.Sleep(50 * time.Millisecond)
	}
	request("GET", "other.local", "shared.png", 200)
	request("GET", "shop.local", "missing.png", 404)
	if missing.Load() != 2 {
		t.Error("reload retained cached 404")
	}
	if data, err := os.ReadFile(filepath.Join(root, "shared.png")); err != nil || string(data) != imageBytes {
		t.Errorf("shared copy: %v", err)
	}
	stop()
	if output := logs.String(); !strings.Contains(output, "shared.png") || strings.Contains(output, "test-secret") {
		t.Error("missing resource log or exposed password")
	}
}
