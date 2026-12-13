package main

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestExplicitlyAllowedAudioAndArchivesArePublished(t *testing.T) {
	for _, tc := range []struct {
		name, ext, mediaType string
		aliases              []string
	}{
		{"sample.wav", "wav", "audio/wav", []string{"audio/x-wav"}},
		{"sample.mp3", "mp3", "audio/mpeg", nil},
		{"sample.ogg", "ogg", "audio/ogg", []string{"application/ogg"}},
		{"sample.zip", "zip", "application/zip", []string{"application/x-zip-compressed"}},
		{"zip64.zip", "zip", "application/zip", nil},
		{"empty.zip", "zip", "application/zip", nil},
		{"sample.rar", "rar", "application/vnd.rar", []string{"application/x-rar-compressed"}},
		{"rar4.rar", "rar", "application/vnd.rar", nil},
		{"sample.7z", "7z", "application/x-7z-compressed", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := audioArchiveFixture(t, tc.name)
			for _, sourceType := range append([]string{tc.mediaType, "application/octet-stream"}, tc.aliases...) {
				t.Run(sourceType, func(t *testing.T) {
					srv, upload := newTestSite(t, func(w http.ResponseWriter, _ *http.Request) {
						w.Header().Set("Content-Type", sourceType)
						fmt.Fprint(w, data)
					}, "", fmt.Sprintf("    extensions: [%s]\n", tc.ext))
					res := serveTestRequest(srv.Handler, http.MethodGet, "/upload/"+tc.name)
					if res.Code != http.StatusOK || res.Header().Get("Content-Type") != tc.mediaType || res.Body.String() != data {
						t.Fatalf("GET: status=%d type=%q bytes=%d", res.Code, res.Header().Get("Content-Type"), res.Body.Len())
					}
					copy, err := os.ReadFile(filepath.Join(upload, tc.name))
					if err != nil || string(copy) != data {
						t.Fatalf("local copy: %d bytes, %v", len(copy), err)
					}
				})
			}
		})
	}
}

func audioArchiveFixture(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("tests", "fixtures", "audio-archives", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestAudioAndArchiveExtensionsInCLIAndNginx(t *testing.T) {
	config := filepath.Join(t.TempDir(), "config.yaml")
	write(t, config, strings.Replace(sample, "    paths:", "    extensions: [mp3, wav, ogg, zip, rar, 7z]\n    paths:", 1))
	invoke(t, true, "validate", "--config", config)
	if got := invoke(t, true, "nginx", "z.local", "--config", config); !strings.Contains(got, `\.(mp3|wav|ogg|zip|rar|7z)$`) {
		t.Fatalf("nginx extensions: %s", got)
	}
	write(t, config, sample)
	if got := invoke(t, true, "nginx", "z.local", "--config", config); !strings.Contains(got, `\.(jpg|jpeg|png|gif|webp|avif|svg|ico)$`) {
		t.Fatalf("default nginx extensions: %s", got)
	}
}

func TestAudioAndArchivesRejectWrongMIMEAndInvalidStructureWithoutPublishing(t *testing.T) {
	for _, tc := range []struct {
		ext, signature string
	}{
		{"wav", "RIFF\x04\x00\x00\x00WAVE"},
		{"mp3", "ID3\x04\x00\x00\x00\x00\x00\x00"},
		{"ogg", "OggS"},
		{"zip", "PK\x03\x04"},
		{"rar", "Rar!\x1a\x07\x01\x00"},
		{"7z", "7z\xbc\xaf\x27\x1c"},
	} {
		t.Run(tc.ext, func(t *testing.T) {
			valid := audioArchiveFixture(t, "sample."+tc.ext)
			for _, source := range []struct {
				name, mediaType, body string
			}{
				{"wrong MIME", "text/html", valid},
				{"incomplete structure", "application/octet-stream", tc.signature},
			} {
				t.Run(source.name, func(t *testing.T) {
					srv, upload := newTestSite(t, func(w http.ResponseWriter, _ *http.Request) {
						w.Header().Set("Content-Type", source.mediaType)
						fmt.Fprint(w, source.body)
					}, "", fmt.Sprintf("    extensions: [%s]\n", tc.ext))
					res := serveTestRequest(srv.Handler, http.MethodGet, "/upload/sample."+tc.ext)
					if res.Code != http.StatusBadGateway {
						t.Fatalf("GET: got %d, want 502", res.Code)
					}
					assertEntryCount(t, filepath.Dir(upload), 1)
				})
			}
		})
	}
}

func TestAudioAndArchivesRequireExplicitPermissionBeforeContactingSource(t *testing.T) {
	srv, upload := newTestServer(t, func(http.ResponseWriter, *http.Request) {
		t.Error("unexpected request to source")
	}, "")
	for _, ext := range []string{"mp3", "wav", "ogg", "zip", "rar", "7z"} {
		res := serveTestRequest(srv.Handler, http.MethodGet, "/upload/sample."+ext)
		if res.Code != http.StatusNotFound {
			t.Errorf("%s: got %d, want 404", ext, res.Code)
		}
	}
	assertEntryCount(t, filepath.Dir(upload), 1)
}
