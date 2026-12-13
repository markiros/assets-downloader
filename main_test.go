package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func invoke(t *testing.T, ok bool, args ...string) string {
	t.Helper()
	var out, stderr bytes.Buffer
	code := run(args, &out, &stderr)
	if ok {
		if code != 0 || stderr.Len() != 0 {
			t.Fatalf("%v: %d %s", args, code, stderr.String())
		}
		return out.String()
	}
	if code == 0 || out.Len() != 0 || !strings.HasPrefix(stderr.String(), "Error: ") {
		t.Fatalf("%v: %d %s %s", args, code, out.String(), stderr.String())
	}
	return stderr.String()
}
func write(t *testing.T, file, body string) {
	t.Helper()
	if err := os.WriteFile(file, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
}

const sample = `sites:
  z.local:
    source: https://example.org
    aliases: [www.z.local]
    paths:
      /upload/: /tmp/example
`

func TestCLI(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	if !strings.HasPrefix(invoke(t, true, "version"), "assets-downloader ") {
		t.Fatal("missing version")
	}
	invoke(t, true, "init")
	invoke(t, true, "validate")
	dir := filepath.Join(home, ".config", "assets-downloader")
	file := filepath.Join(dir, "config.yaml")
	write(t, file, sample)
	invoke(t, false, "init")
	extra := filepath.Join(dir, "sites.d", "a.yaml")
	write(t, extra, "sites:\n  a.local:\n    source: https://example.com\n    upload: /tmp/a\n")
	if got := invoke(t, true, "sites"); got != "a.local\nz.local\n" {
		t.Fatal(got)
	}
	cfg, err := loadConfig(file)
	defer cfg.close()
	if err != nil || cfg.Timeout != 30*time.Second || cfg.Sites["a.local"].Paths["/upload/"] != "/tmp/a" {
		t.Fatalf("defaults: %v", err)
	}
	for _, bad := range []string{sample, strings.Replace(sample, "z.local:", "www.z.local:", 1), "sites: [", "listen: 0.0.0.0:80"} {
		write(t, extra, bad)
		invoke(t, false, "validate")
	}
}
func TestCustomConfig(t *testing.T) {
	file := filepath.Join(t.TempDir(), "custom.yaml")
	invoke(t, true, "init", "--config", file)
	for _, bad := range []string{"null", "unknown: true", "timeout: -1s", "listen: invalid", "concurrency: 0", "---\n---", strings.Replace(sample, "https", "ftp", 1), strings.Replace(sample, "/tmp/example", "relative", 1), sample + "    auth: {username: user, password: SECRET}", "max_bytes: SECRET"} {
		write(t, file, bad)
		if strings.Contains(invoke(t, false, "validate", "--config", file), "SECRET") {
			t.Fatal("secret leaked")
		}
	}
	t.Setenv("TEST_NAME", "user")
	t.Setenv("TEST_PASSWORD", "")
	write(t, file, sample+"    auth:\n      username: ${TEST_NAME}\n      password: ${TEST_PASSWORD}\n")
	invoke(t, false, "validate", "--config", file)
	t.Setenv("TEST_PASSWORD", "value")
	if got := invoke(t, true, "validate", "--config", file); got != "Configuration valid. Sites: 1\n" {
		t.Fatal(got)
	}
	invoke(t, false, "unknown")
	invoke(t, false, "sites", "--config")
}

func TestVersionIgnoresMissingAndMalformedConfig(t *testing.T) {
	file := filepath.Join(t.TempDir(), "config.yaml")
	want := invoke(t, true, "version")
	for _, state := range []string{"missing", "malformed"} {
		if state == "malformed" {
			write(t, file, "sites: [")
		}
		if got := invoke(t, true, "version", "--config", file); got != want {
			t.Fatalf("%s: got %q, want %q", state, got, want)
		}
	}
}

func TestValidateRejectsSourceFragment(t *testing.T) {
	file := filepath.Join(t.TempDir(), "config.yaml")
	for _, suffix := range []string{"#section", "#"} {
		write(t, file, strings.Replace(sample, "example.org", "example.org/base"+suffix, 1))
		if msg := invoke(t, false, "validate", "--config", file); !strings.Contains(msg, "fragment") {
			t.Fatal(msg)
		}
	}
}
