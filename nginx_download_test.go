package main

import (
	"context"
	"fmt"
	"io"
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

type nginxOrigin struct {
	data    string
	hits    atomic.Int32
	started chan struct{}
	release chan struct{}
}

func (o *nginxOrigin) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	o.hits.Add(1)
	if r.Method != "GET" || r.Header.Get("Range") != "" {
		w.WriteHeader(400)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	if o.release != nil {
		io.WriteString(w, o.data[:1])
		w.(http.Flusher).Flush()
		select {
		case o.started <- struct{}{}:
		default:
		}
		select {
		case <-o.release:
		case <-r.Context().Done():
			return
		}
		io.WriteString(w, o.data[1:])
		return
	}
	io.WriteString(w, o.data)
}

func heldOrigin(data string) *nginxOrigin {
	return &nginxOrigin{data: data, started: make(chan struct{}, 1), release: make(chan struct{})}
}

func (o *nginxOrigin) wait(t *testing.T) {
	t.Helper()
	select {
	case <-o.started:
	case <-time.After(5 * time.Second):
		t.Fatal("origin never received GET")
	}
}

func (o *nginxOrigin) checkHits(t *testing.T, want int32) {
	t.Helper()
	if got := o.hits.Load(); got != want {
		t.Fatalf("origin GETs = %d, want %d", got, want)
	}
}

type nginxResponse struct {
	status             int
	contentRange, body string
	err                error
}

type nginxSites struct {
	base, dir, file, config, addr string
	stop                          func()
	logs                          *diagnostics
}

func launchSites(t *testing.T, bin, app string, first, second *nginxOrigin, limits string) *nginxSites {
	t.Helper()
	s := &nginxSites{dir: t.TempDir(), addr: freeAddress(t)}
	s.file = filepath.Join(s.dir, "config.yaml")
	s.config = fmt.Sprintf("listen: %s\nretries: 0\nsites:\n", s.addr)
	for i, o := range []*nginxOrigin{first, second} {
		server := httptest.NewServer(o)
		t.Cleanup(server.Close)
		name := []string{"one.local", "two.local"}[i]
		s.config += fmt.Sprintf(`  %s:
    source: %s
    extensions: [pdf, mp3, zip, mp4]
    paths:
      /files/: %s
      /shared/: %s
`, name, server.URL, filepath.Join(s.dir, name), filepath.Join(s.dir, "shared"))
		if i == 1 {
			s.config += limits
		}
	}
	write(t, s.file, s.config)
	one := runCLI(t, app, "nginx", "--config", s.file, "one.local")
	two := runCLI(t, app, "nginx", "--config", s.file, "two.local")
	s.base = startNginxHosts(t, bin, s.dir, map[string]string{"one.local": one, "two.local": two})
	s.stop, s.logs = startCLI(t, app, s.file, s.addr)
	return s
}

func (s *nginxSites) get(t *testing.T, ctx context.Context, host, path, span string) <-chan nginxResponse {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, "GET", s.base+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Close = true
	req.Host = host
	if span != "" {
		req.Header.Set("Range", span)
	}
	result := make(chan nginxResponse, 1)
	go func() {
		client := http.Client{Timeout: 12 * time.Second}
		res, err := client.Do(req)
		if err != nil {
			result <- nginxResponse{err: err}
			return
		}
		defer res.Body.Close()
		data, err := io.ReadAll(res.Body)
		result <- nginxResponse{res.StatusCode, res.Header.Get("Content-Range"), string(data), err}
	}()
	return result
}

func (r nginxResponse) check(t *testing.T, status int, data, span string) {
	t.Helper()
	if r.err != nil || r.status != status || r.contentRange != span || (status < 400 && r.body != data) {
		t.Fatalf("got %d %q (%d bytes), error %v, want %d %q (%d bytes)", r.status, r.contentRange, len(r.body), r.err, status, span, len(data))
	}
}

func (s *nginxSites) checkCopy(t *testing.T, site, name, want string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(s.dir, site, name))
	if want == "" && os.IsNotExist(err) {
		return
	}
	if err != nil || want == "" || string(data) != want {
		t.Fatalf("%s/%s: got %d bytes, error %v, want %d bytes", site, name, len(data), err, len(want))
	}
}

func TestNginxDownloadsThroughGeneratedSites(t *testing.T) {
	bin, err := exec.LookPath("nginx")
	if err != nil {
		t.Skip("nginx not installed")
	}
	app := buildCLI(t, t.TempDir(), "")
	pdf := documentFixture(t, "pdf")
	video := videoFixture(t, "sample.mp4")
	t.Run("site size limit applies to full video even for Range", func(t *testing.T) {
		a, b := &nginxOrigin{data: video}, &nginxOrigin{data: video}
		s := launchSites(t, bin, app, a, b, "    max_bytes: 1KiB\n")
		(<-s.get(t, t.Context(), "two.local", "/files/a.mp4", "bytes=0-4")).check(t, 413, "", "")
		s.checkCopy(t, "two.local", "a.mp4", "")
		b.checkHits(t, 1)
		(<-s.get(t, t.Context(), "one.local", "/files/a.mp4", "")).check(t, 200, video, "")
		s.checkCopy(t, "one.local", "a.mp4", video)
		a.checkHits(t, 1)
	})
	for name, data := range map[string]string{"a.pdf": pdf, "a.mp3": audioArchiveFixture(t, "sample.mp3"), "a.zip": audioArchiveFixture(t, "sample.zip")} {
		t.Run("allowed "+name, func(t *testing.T) {
			a := &nginxOrigin{data: data}
			s := launchSites(t, bin, app, a, &nginxOrigin{}, "")
			(<-s.get(t, t.Context(), "one.local", "/files/"+name, "")).check(t, 200, data, "")
			s.checkCopy(t, "one.local", name, data)
			a.checkHits(t, 1)
		})
	}
	t.Run("unlisted extension never reaches origin", func(t *testing.T) {
		a := &nginxOrigin{data: imageBytes}
		s := launchSites(t, bin, app, a, &nginxOrigin{}, "")
		(<-s.get(t, t.Context(), "one.local", "/files/a.png", "")).check(t, 404, "", "")
		s.checkCopy(t, "one.local", "a.png", "")
		a.checkHits(t, 0)
	})
	t.Run("site timeout discards incomplete copy", func(t *testing.T) {
		a, b := heldOrigin(pdf), heldOrigin(pdf)
		s := launchSites(t, bin, app, a, b, "    timeout: 500ms\n")
		slow := s.get(t, t.Context(), "one.local", "/files/a.pdf", "")
		a.wait(t)
		(<-s.get(t, t.Context(), "two.local", "/files/a.pdf", "")).check(t, 504, "", "")
		b.checkHits(t, 1)
		s.checkCopy(t, "two.local", "a.pdf", "")
		close(a.release)
		(<-slow).check(t, 200, pdf, "")
		s.checkCopy(t, "one.local", "a.pdf", pdf)
		a.checkHits(t, 1)
	})
	t.Run("Range survives shutdown and refetches after deletion", func(t *testing.T) {
		a := &nginxOrigin{data: video}
		s := launchSites(t, bin, app, a, &nginxOrigin{}, "")
		check := func(start int, hits int32) {
			t.Helper()
			span := fmt.Sprintf("bytes=%d-%d", start, start+9)
			res := <-s.get(t, t.Context(), "one.local", "/files/a.mp4", span)
			res.check(t, 206, video[start:start+10], fmt.Sprintf("bytes %d-%d/%d", start, start+9, len(video)))
			s.checkCopy(t, "one.local", "a.mp4", video)
			a.checkHits(t, hits)
		}
		check(2, 1)
		s.stop()
		check(30, 1)
		if err := os.Remove(filepath.Join(s.dir, "one.local", "a.mp4")); err != nil {
			t.Fatal(err)
		}
		startCLI(t, app, s.file, s.addr)
		check(2, 2)
	})
	t.Run("disconnected client leaves complete copy", func(t *testing.T) {
		a := heldOrigin(pdf)
		s := launchSites(t, bin, app, a, &nginxOrigin{}, "")
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		first := s.get(t, ctx, "one.local", "/files/a.pdf", "")
		a.wait(t)
		cancel()
		if r := <-first; r.err == nil {
			t.Fatal("expected cancelled request")
		}
		// Wait for nginx to close its upstream connection before finishing the body.
		s.await(t, func() bool {
			log, err := os.ReadFile(filepath.Join(s.dir, "access.log"))
			return err == nil && strings.Contains(string(log), "499 /files/a.pdf")
		})
		close(a.release)
		s.await(t, func() bool { return processStats(t, s.addr).Downloads == 1 })
		s.stop()
		s.checkCopy(t, "one.local", "a.pdf", pdf)
		(<-s.get(t, t.Context(), "one.local", "/files/a.pdf", "")).check(t, 200, pdf, "")
		a.checkHits(t, 1)
	})
	for _, winner := range []string{"one.local", "two.local"} {
		t.Run("shared copy published by "+winner, func(t *testing.T) {
			a, b := heldOrigin(pdf), heldOrigin(strings.Replace(pdf, "100 100", "200 200", 1))
			s := launchSites(t, bin, app, a, b, "")
			first := s.get(t, t.Context(), "one.local", "/shared/a.pdf", "")
			second := s.get(t, t.Context(), "two.local", "/shared/a.pdf", "")
			a.wait(t)
			b.wait(t)
			if winner == "two.local" {
				a, b = b, a
				first, second = second, first
			}
			close(a.release)
			(<-first).check(t, 200, a.data, "")
			close(b.release)
			(<-second).check(t, 200, a.data, "")
			s.checkCopy(t, "shared", "a.pdf", a.data)
			a.checkHits(t, 1)
			b.checkHits(t, 1)
		})
	}
	t.Run("log level reload keeps active download", func(t *testing.T) {
		a := heldOrigin(pdf)
		s := launchSites(t, bin, app, a, &nginxOrigin{}, "")
		first := s.get(t, t.Context(), "one.local", "/files/a.pdf", "")
		a.wait(t)
		write(t, s.file, "log_level: debug\n"+s.config)
		s.await(t, func() bool { return strings.Contains(s.logs.String(), "configuration reloaded") })
		second := s.get(t, t.Context(), "one.local", "/files/a.pdf", "")
		s.await(t, func() bool { return strings.Contains(s.logs.String(), "request started") })
		close(a.release)
		(<-first).check(t, 200, pdf, "")
		(<-second).check(t, 200, pdf, "")
		s.checkCopy(t, "one.local", "a.pdf", pdf)
		a.checkHits(t, 1)
	})
}

func (s *nginxSites) await(t *testing.T, ready func() bool) {
	t.Helper()
	deadline := time.Now().Add(6 * time.Second)
	for !ready() {
		if time.Now().After(deadline) {
			t.Fatalf("timeout waiting for service: %s", s.logs.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
}
