package main

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
)

func TestFirstVideoRangeReturnsPartialResponseAndPublishesFullCopy(t *testing.T) {
	data := videoFixture(t, "sample.mp4")
	srv, upload := newTestSite(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Range") != "" {
			t.Error("Range reached the source")
		}
		w.Header().Set("Content-Type", "video/mp4")
		io.WriteString(w, data)
	}, "", "    extensions: [mp4]\n")
	res := requestVideoRange(srv.Handler, "sample.mp4", "bytes=4-7")
	checkVideoRange(t, res, "ftyp", 4, 7, len(data))
	checkVideoCopy(t, upload, "sample.mp4", data)

	res = serveTestRequest(srv.Handler, http.MethodGet, "/upload/sample.mp4")
	if res.Code != http.StatusOK || res.Body.String() != data || res.Header().Get("Content-Type") != "video/mp4" {
		t.Fatalf("ordinary GET: status=%d headers=%v length=%d", res.Code, res.Header(), res.Body.Len())
	}
}

func TestConcurrentVideoRangesShareFullDownload(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		data := videoFixture(t, "sample.webm")
		var calls atomic.Int32
		release := make(chan struct{})
		srv, upload := newTestSite(t, func(w http.ResponseWriter, _ *http.Request) {
			calls.Add(1)
			<-release
			w.Header().Set("Content-Type", "video/webm")
			io.WriteString(w, data)
		}, "concurrency: 2\n", "    extensions: [webm]\n")
		first := make(chan *httptest.ResponseRecorder, 1)
		last := make(chan *httptest.ResponseRecorder, 1)
		go func() { first <- requestVideoRange(srv.Handler, "sample.webm?a", "bytes=0-9") }()
		go func() { last <- requestVideoRange(srv.Handler, "sample.webm?b", "bytes=-5") }()
		synctest.Wait()
		close(release)
		size := len(data)
		checkVideoRange(t, <-first, data[:10], 0, 9, size)
		checkVideoRange(t, <-last, data[size-5:], size-5, size-1, size)
		checkVideoCopy(t, upload, "sample.webm", data)
		if calls.Load() != 1 {
			t.Fatalf("source requests = %d", calls.Load())
		}
	})
}

func TestOneByteVideoRangeRequiresValidFullFile(t *testing.T) {
	mp4 := videoFixture(t, "sample.mp4")
	mov := videoFixture(t, "sample.mov")
	webm := videoFixture(t, "sample.webm")
	for _, tc := range []struct {
		name, ext, mediaType, body, options string
		status                              int
	}{
		{"oversize", "mp4", "video/mp4", mp4, "max_bytes: 1024\n", 413},
		{"wrong MIME", "mov", "video/mp4", mov, "", 502},
		{"wrong MP4 brand", "mp4", "application/octet-stream", mov, "", 502},
		{"wrong MOV brand", "mov", "video/quicktime", mp4, "", 502},
		{"short movie", "mp4", "video/mp4", mp4[:len(mp4)-1], "", 502},
		{"short segment", "webm", "video/webm", webm[:len(webm)-1], "", 502},
		{"wrong document type", "webm", "video/webm", strings.Replace(webm, "webm", "fake", 1), "", 502},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, upload := newTestSite(t, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", tc.mediaType)
				w.(http.Flusher).Flush()
				io.WriteString(w, tc.body)
			}, tc.options, fmt.Sprintf("    extensions: [%s]\n", tc.ext))
			res := requestVideoRange(srv.Handler, "sample."+tc.ext, "bytes=0-0")
			if res.Code != tc.status {
				t.Fatalf("got %d, want %d", res.Code, tc.status)
			}
			assertEntryCount(t, filepath.Dir(upload), 1)
		})
	}
}

func TestVideoRequiresExplicitExtensionsInCLIAndServer(t *testing.T) {
	config := filepath.Join(t.TempDir(), "config.yaml")
	write(t, config, strings.Replace(sample, "    paths:", "    extensions: [mp4, webm, mov]\n    paths:", 1))
	invoke(t, true, "validate", "--config", config)
	if got := invoke(t, true, "nginx", "z.local", "--config", config); !strings.Contains(got, `\.(mp4|webm|mov)$`) {
		t.Fatalf("nginx extensions: %s", got)
	}
	srv, _ := newTestServer(t, func(http.ResponseWriter, *http.Request) {
		t.Error("unexpected source request")
	}, "")
	for _, ext := range []string{"mp4", "webm", "mov"} {
		if res := requestVideoRange(srv.Handler, "sample."+ext, "bytes=0-0"); res.Code != 404 {
			t.Errorf("%s: got %d, want 404", ext, res.Code)
		}
	}
}

func TestExplicitlyAllowedMOVIsPublished(t *testing.T) {
	checkVideoDownload(t, "mov", "video/quicktime")
}

func TestExplicitlyAllowedWebMIsPublished(t *testing.T) {
	checkVideoDownload(t, "webm", "video/webm")
}

func checkVideoDownload(t *testing.T, ext, mediaType string) {
	t.Helper()
	name := "sample." + ext
	data := videoFixture(t, name)
	for _, sourceType := range []string{mediaType, "application/octet-stream"} {
		t.Run(sourceType, func(t *testing.T) {
			srv, upload := newTestSite(t, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", sourceType)
				io.WriteString(w, data)
			}, "", fmt.Sprintf("    extensions: [%s]\n", ext))
			res := serveTestRequest(srv.Handler, http.MethodGet, "/upload/"+name)
			if res.Code != http.StatusOK || res.Body.String() != data || res.Header().Get("Content-Type") != mediaType {
				t.Fatalf("GET: status=%d headers=%v length=%d", res.Code, res.Header(), res.Body.Len())
			}
			checkVideoCopy(t, upload, name, data)
		})
	}
}

func requestVideoRange(handler http.Handler, name, byteRange string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, "http://shop.local/upload/"+name, nil)
	req.Header.Set("Range", byteRange)
	res := httptest.NewRecorder()
	handler.ServeHTTP(res, req)
	return res
}

func checkVideoRange(t *testing.T, res *httptest.ResponseRecorder, want string, first, last, total int) {
	t.Helper()
	if res.Code != http.StatusPartialContent || res.Body.String() != want ||
		res.Header().Get("Content-Range") != fmt.Sprintf("bytes %d-%d/%d", first, last, total) ||
		res.Header().Get("Content-Length") != strconv.Itoa(len(want)) {
		t.Fatalf("Range: status=%d headers=%v length=%d body=%q", res.Code, res.Header(), res.Body.Len(), res.Body.String())
	}
}

func videoFixture(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("tests", "fixtures", "video", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func checkVideoCopy(t *testing.T, upload, name, want string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(upload, name))
	if err != nil || string(data) != want {
		t.Fatalf("local copy: %d bytes, %v", len(data), err)
	}
}
