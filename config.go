package main

import (
	"errors"
	"fmt"
	"io"
	"net/netip"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

type Config struct {
	Listen         string
	Sites          map[string]Site
	ConnectTimeout time.Duration `yaml:"connect_timeout"`
	Timeout        time.Duration
	MaxBytes       int64 `yaml:"max_bytes"`
	Concurrency    int
	Retries        int
	NotFoundTTL    time.Duration `yaml:"not_found_ttl"`
	LogLevel       string        `yaml:"log_level"`
	LogFormat      string        `yaml:"log_format"`
}
type Site struct {
	username, password   string
	roots                map[string]storageRoot
	Source               string
	Aliases              []string
	Upload               string
	Paths                map[string]string
	Exclude              []string
	Extensions           []string
	AllowedRedirectHosts []string `yaml:"allowed_redirect_hosts"`
	Auth                 *struct{ Username, Password string }
}

func decodeFile[T any](file string, target *T) error {
	f, err := os.Open(file)
	if err != nil {
		return err
	}
	defer f.Close()
	dec := yaml.NewDecoder(f)
	dec.KnownFields(true)
	// YAML type errors may quote secret values.
	if err := dec.Decode(&target); err != nil || target == nil {
		return fmt.Errorf("%s: invalid YAML or unknown configuration field", file)
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		return fmt.Errorf("%s: expected one YAML document", file)
	}
	return nil
}

func loadConfig(file string) (Config, error) {
	cfg := Config{Listen: "127.0.0.1:8090", Sites: map[string]Site{}, ConnectTimeout: 5 * time.Second, Timeout: 30 * time.Second, MaxBytes: 50 << 20, Concurrency: 10, Retries: 1, NotFoundTTL: 5 * time.Minute, LogLevel: "info", LogFormat: "text"}
	if err := decodeFile(file, &cfg); err != nil {
		return Config{}, err
	}
	addr, err := netip.ParseAddrPort(cfg.Listen)
	if err != nil || addr.Port() == 0 || cfg.Sites == nil {
		return Config{}, errors.New("expected listen IP:port and a sites mapping")
	}
	if cfg.ConnectTimeout <= 0 || cfg.Timeout <= 0 || cfg.MaxBytes <= 0 || cfg.Concurrency <= 0 || cfg.Retries < 0 || cfg.NotFoundTTL < 0 {
		return Config{}, errors.New("invalid download limits")
	}
	switch cfg.LogLevel {
	case "debug", "info", "warn", "error":
	default:
		return Config{}, errors.New("invalid log_level")
	}
	if cfg.LogFormat != "text" && cfg.LogFormat != "json" {
		return Config{}, errors.New("invalid log_format")
	}
	dir := filepath.Join(filepath.Dir(file), "sites.d")
	entries, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return Config{}, err
	}
	for _, entry := range entries {
		ext := filepath.Ext(entry.Name())
		if entry.IsDir() || (ext != ".yaml" && ext != ".yml") {
			continue
		}
		var part struct{ Sites map[string]Site }
		name := filepath.Join(dir, entry.Name())
		if err := decodeFile(name, &part); err != nil {
			return Config{}, err
		}
		if part.Sites == nil {
			return Config{}, fmt.Errorf("%s: missing sites mapping", name)
		}
		for host, site := range part.Sites {
			if _, ok := cfg.Sites[host]; ok {
				return Config{}, fmt.Errorf("%s: duplicate site %s", name, host)
			}
			cfg.Sites[host] = site
		}
	}
	seen := map[string]bool{}
	for name, site := range cfg.Sites {
		for _, host := range append([]string{name}, site.Aliases...) {
			if !validHost(host) || seen[host] {
				return Config{}, fmt.Errorf("invalid or duplicate host %q", host)
			}
			seen[host] = true
		}
		if err := site.validate(); err != nil {
			return Config{}, fmt.Errorf("site %s: %w", name, err)
		}
		cfg.Sites[name] = site
	}
	for host, site := range cfg.Sites {
		site.roots = make(map[string]storageRoot)
		cfg.Sites[host] = site
		for prefix, dir := range site.Paths {
			root, err := openStorage(dir)
			if err != nil {
				cfg.close()
				return Config{}, fmt.Errorf("site %s: %w", host, err)
			}
			site.roots[prefix] = root
		}
	}
	return cfg, nil
}

var label = regexp.MustCompile("^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$")
var extension = regexp.MustCompile("^[a-z0-9]+$")
var envRef = regexp.MustCompile(`^\$\{([A-Za-z_][A-Za-z0-9_]*)\}$`)

func validHost(host string) bool {
	if len(host) > 253 {
		return false
	}
	for _, part := range strings.Split(host, ".") {
		if !label.MatchString(part) {
			return false
		}
	}
	return true
}
func validPrefix(p string) bool {
	return strings.HasPrefix(p, "/") && path.Clean(p)+"/" == p && !strings.ContainsAny(p, "?#\\\x00")
}

func (s *Site) validate() error {
	u, err := url.Parse(s.Source)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.ForceQuery {
		return errors.New("expected HTTP(S) source without credentials, query or fragment")
	}
	if s.Upload != "" {
		if len(s.Paths) > 0 {
			return errors.New("choose either upload or paths")
		}
		s.Paths = map[string]string{"/upload/": s.Upload}
	}
	if len(s.Paths) == 0 {
		return errors.New("missing upload or paths")
	}
	for prefix, dir := range s.Paths {
		if !validPrefix(prefix) || !filepath.IsAbs(dir) || filepath.Clean(dir) == "/" {
			return errors.New("expected /section/ and absolute destination directory")
		}
	}
	for _, p := range s.Exclude {
		if !validPrefix(p) {
			return errors.New("invalid exclude prefix")
		}
	}
	for _, h := range s.AllowedRedirectHosts {
		if !validHost(h) {
			return errors.New("invalid redirect host")
		}
	}
	if s.Extensions == nil {
		s.Extensions = []string{"jpg", "jpeg", "png", "gif", "webp", "avif", "svg", "ico"}
	}
	for _, ext := range s.Extensions {
		if !extension.MatchString(ext) {
			return errors.New("invalid extension")
		}
	}
	if s.Auth != nil {
		s.username = authValue(s.Auth.Username)
		s.password = authValue(s.Auth.Password)
		if s.username == "" || s.password == "" {
			return errors.New("auth requires populated environment variable references")
		}
	}
	return nil
}

func authValue(ref string) string {
	match := envRef.FindStringSubmatch(ref)
	if match == nil {
		return ""
	}
	return os.Getenv(match[1])
}
