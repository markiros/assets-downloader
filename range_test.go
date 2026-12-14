package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
)

func TestFirstImageRangeUsesPublishedDateAndStoresFullCopy(t *testing.T) {
	const date = "Mon, 02 Jan 2006 15:04:05 GMT"
	srv, upload := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Range") != "" || r.Header.Get("If-Range") != "" {
			t.Errorf("source headers: %v", r.Header)
		}
		w.Header().Set("Last-Modified", date)
		w.Header().Set("ETag", "\"origin\"")
		serveImage(w, r)
	}, "")
	req := httptest.NewRequest("GET", "http://shop.local/upload/photo.png", nil)
	req.Header.Set("Range", "ByTeS=1-3")
	req.Header.Set("If-Range", date)
	res := httptest.NewRecorder()
	srv.Handler.ServeHTTP(res, req)
	checkRange(t, res, "PNG", 1, 3, len(imageBytes))
	if res.Header().Get("Last-Modified") != date || res.Header().Get("ETag") != "" {
		t.Fatal(res.Header())
	}
	checkCopy(t, upload, "photo.png", imageBytes)
}

func requestRange(handler http.Handler, name, byteRange string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, "http://shop.local/upload/"+name, nil)
	req.Header.Set("Range", byteRange)
	res := httptest.NewRecorder()
	handler.ServeHTTP(res, req)
	return res
}

func checkRange(t *testing.T, res *httptest.ResponseRecorder, want string, first, last, total int) {
	t.Helper()
	if res.Code != http.StatusPartialContent || res.Body.String() != want ||
		res.Header().Get("Content-Range") != fmt.Sprintf("bytes %d-%d/%d", first, last, total) ||
		res.Header().Get("Content-Length") != strconv.Itoa(len(want)) {
		t.Fatalf("Range: status=%d headers=%v length=%d body=%q", res.Code, res.Header(), res.Body.Len(), res.Body.String())
	}
}

func checkCopy(t *testing.T, upload, name, want string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(upload, name))
	if err != nil || string(data) != want {
		t.Fatalf("local copy: %d bytes, %v", len(data), err)
	}
}

func TestHeadIgnoresRangeAndUsesDiskAfterDownload(t *testing.T) {
	heads := 0
	srv, upload := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "HEAD" {
			heads++
			if r.Header.Get("Range") != "" {
				t.Error("source received Range")
			}
			w.Header().Set("Content-Type", "image/png")
			w.Header().Set("Content-Length", "128")
			return
		}
		serveImage(w, r)
	}, "")
	head := func(want string) {
		req := httptest.NewRequest("HEAD", "http://shop.local/upload/photo.png", nil)
		req.Header.Set("Range", "bytes=0-1")
		res := httptest.NewRecorder()
		srv.Handler.ServeHTTP(res, req)
		if res.Code != 200 || res.Body.Len() != 0 || res.Header().Get("Content-Length") != want || heads != 1 {
			t.Fatalf("HEAD: %v, source calls %d", res, heads)
		}
	}
	head("128")
	if _, err := os.Stat(filepath.Join(upload, "photo.png")); !os.IsNotExist(err) {
		t.Fatal(err)
	}
	serveTestRequest(srv.Handler, "GET", "/upload/photo.png")
	head(strconv.Itoa(len(imageBytes)))
}

type interruptedResponse struct{ *httptest.ResponseRecorder }

func (w interruptedResponse) Write(p []byte) (int, error) {
	n, _ := w.ResponseRecorder.Write(p[:min(2, len(p))])
	return n, io.ErrClosedPipe
}

func TestLogCountsWrittenBytesAndStatsCountOneFullDownload(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "config.yaml")
	write(t, file, fmt.Sprintf("log_format: json\nsites:\n  shop.local:\n    source: http://origin.local\n    upload: %s\n    extensions: [mp4]\n", dir))
	cfg, err := loadConfig(file)
	if err != nil {
		t.Fatal(err)
	}
	defer cfg.close()
	var logs bytes.Buffer
	movie := videoFixture(t, "sample.mp4")
	h := downloadHandler(cfg, localTransport(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/mp4")
		io.WriteString(w, movie)
	}), newMonitor(&logs))
	for _, tc := range []struct {
		method, ranges string
		status         int
	}{
		{"GET", "bytes=4-7,12-15", 206},
		{"GET", "bytes=1-3", 206},
		{"HEAD", "bytes=1-3", 200},
		{"GET", "", 304},
		{"GET", "", 200},
	} {
		req := httptest.NewRequest(tc.method, "http://shop.local/upload/sample.mp4", nil)
		req.Header.Set("Range", tc.ranges)
		if tc.status == 304 {
			req.Header.Set("If-Modified-Since", "Wed, 01 Jan 2100 00:00:00 GMT")
		}
		res := httptest.NewRecorder()
		var out http.ResponseWriter = res
		if tc.method == "GET" && tc.status == 200 {
			out = interruptedResponse{res}
		}
		h.ServeHTTP(out, req)
		if res.Code != tc.status {
			t.Fatal(tc, res.Code, res.Header())
		}
		if strings.Contains(tc.ranges, ",") {
			checkMultipartRanges(t, res, "ftyp", movie[12:16])
		}
		var entry struct {
			Result int
			Size   *int
		}
		if err := json.Unmarshal(logs.Bytes(), &entry); err != nil {
			t.Fatal(err)
		}
		logs.Reset()
		if entry.Result != tc.status || entry.Size == nil || *entry.Size != res.Body.Len() {
			t.Errorf("%v logged %v for %d bytes", tc, entry, res.Body.Len())
		}
	}
	if got := readStats(t, h); got["bytes_downloaded"] != int64(len(movie)) || got["downloads"] != 1 {
		t.Fatal(got)
	}
}

func TestImageConditionsAndInvalidRangesKeepPublishedCopy(t *testing.T) {
	const date = "Mon, 02 Jan 2006 15:04:05 GMT"
	const earlier = "Mon, 02 Jan 2006 15:04:04 GMT"
	for _, tc := range []struct {
		ranges, condition, value string
		status                   int
	}{
		{"items=0-1", "", "", 200},
		{"bytes=abc-def", "", "", 416},
		{"bytes=9999-", "", "", 416},
		{"bytes=0-1", "If-Modified-Since", date, 304},
		{"bytes=0-1", "If-Unmodified-Since", earlier, 412},
		{"bytes=0-1", "If-Range", earlier, 200},
		{"bytes=0-,0-", "", "", 200},
	} {
		t.Run(tc.ranges+tc.condition, func(t *testing.T) {
			srv, upload := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
				for key := range r.Header {
					if key == "Range" || strings.HasPrefix(key, "If-") {
						t.Errorf("forwarded %s", key)
					}
				}
				w.Header().Set("Last-Modified", date)
				serveImage(w, r)
			}, "")
			req := httptest.NewRequest("GET", "http://shop.local/upload/photo.png", nil)
			req.Header.Set("Range", tc.ranges)
			if tc.condition != "" {
				req.Header.Set(tc.condition, tc.value)
			}
			res := httptest.NewRecorder()
			srv.Handler.ServeHTTP(res, req)
			if res.Code != tc.status || tc.status == 200 && res.Body.String() != imageBytes || tc.status == 304 && res.Body.Len() != 0 {
				t.Fatalf("status %d, body %q", res.Code, res.Body.String())
			}
			if tc.ranges == "bytes=9999-" && res.Header().Get("Content-Range") != fmt.Sprintf("bytes */%d", len(imageBytes)) {
				t.Fatal(res.Header())
			}
			checkCopy(t, upload, "photo.png", imageBytes)
		})
	}
}

func TestQueuedHeadUsesCopyPublishedByGet(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		srv, _ := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
			if r.Method != "GET" {
				t.Error("unexpected source HEAD")
				w.WriteHeader(404)
				return
			}
			<-release
			serveImage(w, r)
		}, "concurrency: 1\n")
		get, head := make(chan *httptest.ResponseRecorder, 1), make(chan *httptest.ResponseRecorder, 1)
		go func() { get <- serveTestRequest(srv.Handler, "GET", imagePath) }()
		synctest.Wait()
		go func() { head <- serveTestRequest(srv.Handler, "HEAD", imagePath) }()
		synctest.Wait()
		close(release)
		if res := <-get; res.Body.String() != imageBytes {
			t.Fatal(res.Code)
		}
		if res := <-head; res.Code != 200 || res.Body.Len() != 0 || res.Header().Get("Content-Length") != strconv.Itoa(len(imageBytes)) {
			t.Fatal(res)
		}
	})
}

func checkMultipartRanges(t *testing.T, res *httptest.ResponseRecorder, expected ...string) {
	t.Helper()
	typ, params, err := mime.ParseMediaType(res.Header().Get("Content-Type"))
	if err != nil || typ != "multipart/byteranges" {
		t.Fatal(res.Header())
	}
	parts := multipart.NewReader(bytes.NewReader(res.Body.Bytes()), params["boundary"])
	for _, want := range expected {
		part, err := parts.NextPart()
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(part)
		if err != nil || string(data) != want {
			t.Fatalf("part %q: %v", data, err)
		}
	}
	if _, err := parts.NextPart(); err != io.EOF {
		t.Fatalf("unexpected extra part or invalid end: %v", err)
	}
}
