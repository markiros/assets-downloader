package main

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func documentFixture(t *testing.T, ext string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("tests", "fixtures", "documents", "sample."+ext))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestExplicitlyAllowedPDFIsPublishedFromOctetStream(t *testing.T) {
	checkDocumentDownload(t, "pdf", "application/pdf", documentFixture(t, "pdf"))
}

func checkDocumentDownload(t *testing.T, ext, mediaType, data string) {
	t.Helper()
	srv, upload := newTestSite(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		fmt.Fprint(w, data)
	}, "", fmt.Sprintf("    extensions: [%s]\n", ext))
	res := serveTestRequest(srv.Handler, http.MethodGet, "/upload/sample."+ext)
	if res.Code != http.StatusOK || res.Header().Get("Content-Type") != mediaType || res.Body.String() != data {
		t.Fatalf("GET %s: status=%d type=%q bytes=%d", ext, res.Code, res.Header().Get("Content-Type"), res.Body.Len())
	}
	copy, err := os.ReadFile(filepath.Join(upload, "sample."+ext))
	if err != nil || string(copy) != data {
		t.Fatalf("local copy: %d bytes, %v", len(copy), err)
	}
}

func TestValidateAndNginxRejectUnsupportedExtension(t *testing.T) {
	config := filepath.Join(t.TempDir(), "config.yaml")
	write(t, config, strings.Replace(sample, "    paths:", "    extensions: [exe]\n    paths:", 1))
	for _, command := range [][]string{{"validate"}, {"nginx", "z.local"}, {"serve"}} {
		got := invoke(t, false, append(command, "--config", config)...)
		if !strings.Contains(got, `"exe"`) || !strings.Contains(got, "jpg") || !strings.Contains(got, "pdf") {
			t.Errorf("%s: %s", command[0], got)
		}
	}
}

func TestExplicitlyAllowedOfficeFormatsArePublishedFromOctetStream(t *testing.T) {
	for ext, mediaType := range map[string]string{
		"doc":  "application/msword",
		"xls":  "application/vnd.ms-excel",
		"ppt":  "application/vnd.ms-powerpoint",
		"docx": "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
		"xlsx": "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
		"pptx": "application/vnd.openxmlformats-officedocument.presentationml.presentation",
	} {
		t.Run(ext, func(t *testing.T) {
			checkDocumentDownload(t, ext, mediaType, documentFixture(t, ext))
		})
	}
}

func TestDocumentsRejectContentSubstitutionWithoutPublishing(t *testing.T) {
	for _, tc := range []struct {
		ext, bodyExt, mediaType string
	}{
		{"pdf", "pdf", "text/html"},
		{"pdf", "doc", "application/pdf"},
		{"doc", "xls", "application/msword"},
		{"xls", "ppt", "application/octet-stream"},
		{"ppt", "doc", "application/octet-stream"},
		{"docx", "xlsx", "application/octet-stream"},
		{"xlsx", "pptx", "application/octet-stream"},
		{"pptx", "docx", "application/octet-stream"},
	} {
		t.Run(tc.ext+"/"+tc.bodyExt, func(t *testing.T) {
			data := documentFixture(t, tc.bodyExt)
			srv, upload := newTestSite(t, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", tc.mediaType)
				fmt.Fprint(w, data)
			}, "", fmt.Sprintf("    extensions: [%s]\n", tc.ext))
			res := serveTestRequest(srv.Handler, http.MethodGet, "/upload/sample."+tc.ext)
			if res.Code != http.StatusBadGateway {
				t.Fatalf("GET: got %d, want 502", res.Code)
			}
			assertEntryCount(t, filepath.Dir(upload), 1)
		})
	}
}

func TestDocumentsRequireExplicitPermissionAndExecutablesAreDenied(t *testing.T) {
	srv, upload := newTestServer(t, func(http.ResponseWriter, *http.Request) {
		t.Error("unexpected request to source")
	}, "")
	for _, ext := range []string{"pdf", "doc", "docx", "xls", "xlsx", "ppt", "pptx", "exe"} {
		res := serveTestRequest(srv.Handler, http.MethodGet, "/upload/sample."+ext)
		if res.Code != http.StatusNotFound {
			t.Errorf("%s: got %d, want 404", ext, res.Code)
		}
	}
	assertEntryCount(t, filepath.Dir(upload), 1)
}

func TestExecutableHeaderRenamedToDocumentIsRejected(t *testing.T) {
	srv, upload := newTestSite(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		fmt.Fprint(w, "MZ"+strings.Repeat("\x00", 128))
	}, "", "    extensions: [pdf]\n")
	res := serveTestRequest(srv.Handler, http.MethodGet, "/upload/sample.pdf")
	if res.Code != http.StatusBadGateway {
		t.Fatalf("GET: got %d, want 502", res.Code)
	}
	assertEntryCount(t, filepath.Dir(upload), 1)
}

func TestDocumentHeadChecksMetadataWithoutCreatingCopy(t *testing.T) {
	for _, tc := range []struct {
		mediaType string
		length    string
		status    int
	}{
		{"application/msword", "1024", http.StatusOK},
		{"application/octet-stream", "1024", http.StatusOK},
		{"application/pdf", "1024", http.StatusBadGateway},
		{"application/msword", "2048", http.StatusRequestEntityTooLarge},
	} {
		t.Run(tc.mediaType+"/"+tc.length, func(t *testing.T) {
			srv, upload := newTestSite(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodHead {
					t.Errorf("source method %s", r.Method)
				}
				w.Header().Set("Content-Type", tc.mediaType)
				w.Header().Set("Content-Length", tc.length)
				w.Header().Set("ETag", `"v1"`)
			}, "max_bytes: 1024\n", "    extensions: [doc]\n")
			res := serveTestRequest(srv.Handler, http.MethodHead, "/upload/sample.doc")
			if res.Code != tc.status || res.Body.Len() != 0 {
				t.Fatalf("HEAD: got status %d and %d bytes, want %d and zero bytes", res.Code, res.Body.Len(), tc.status)
			}
			if tc.status == http.StatusOK && (res.Header().Get("Content-Type") != tc.mediaType ||
				res.Header().Get("Content-Length") != tc.length || res.Header().Get("ETag") != `"v1"`) {
				t.Fatalf("HEAD: unexpected headers %v", res.Header())
			}
			assertEntryCount(t, filepath.Dir(upload), 1)
		})
	}
}

func TestNginxIncludesExplicitDocumentExtensions(t *testing.T) {
	config := filepath.Join(t.TempDir(), "config.yaml")
	write(t, config, strings.Replace(sample, "    paths:", "    extensions: [pdf, docx, xls]\n    paths:", 1))
	invoke(t, true, "validate", "--config", config)
	got := invoke(t, true, "nginx", "z.local", "--config", config)
	if !strings.Contains(got, `\.(pdf|docx|xls)$`) {
		t.Fatalf("nginx extensions: %s", got)
	}
}

func TestMissingOrInterruptedDocumentLeavesNoFiles(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		origin http.HandlerFunc
	}{
		{"missing", http.StatusNotFound, http.NotFound},
		{"interrupted", http.StatusBadGateway, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/pdf")
			w.Header().Set("Content-Length", "1024")
			fmt.Fprint(w, "%PDF-1.4\n")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, upload := newTestSite(t, tc.origin, "", "    extensions: [pdf]\n")
			res := serveTestRequest(srv.Handler, http.MethodGet, "/upload/sample.pdf")
			if res.Code != tc.status {
				t.Fatalf("GET: got %d, want %d", res.Code, tc.status)
			}
			assertEntryCount(t, filepath.Dir(upload), 1)
		})
	}
}

func TestOpenXMLAcceptsEncodedPartWithCaseInsensitiveReferencesAndUTF16(t *testing.T) {
	fixture := filepath.Join("tests", "fixtures", "documents", "encoded-part.docx")
	data, err := os.ReadFile(fixture)
	if err != nil {
		t.Fatal(err)
	}
	checkDocumentDownload(t, "docx", "application/vnd.openxmlformats-officedocument.wordprocessingml.document", string(data))
}
