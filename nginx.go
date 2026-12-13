package main

import (
	"fmt"
	"io"
	"maps"
	"net/netip"
	"path/filepath"
	"slices"
	"strings"
)

func writeNginx(out io.Writer, cfg Config, domain string) error {
	domain = strings.ToLower(domain)
	site, ok := cfg.Sites[domain]
	if !ok {
		return fmt.Errorf("unknown site %q", domain)
	}
	addr, err := netip.ParseAddrPort(cfg.Listen)
	if err != nil {
		return err
	}
	if addr.Addr().Zone() != "" {
		return fmt.Errorf("nginx does not support scoped IPv6 addresses")
	}
	if addr.Addr().IsUnspecified() {
		loopback := netip.IPv6Loopback()
		if addr.Addr().Is4() {
			loopback = netip.AddrFrom4([4]byte{127, 0, 0, 1})
		}
		addr = netip.AddrPortFrom(loopback, addr.Port())
	}
	// A more specific paths entry must not reopen an excluded subtree.
	locations := maps.Clone(site.Paths)
	for _, excluded := range site.Exclude {
		for prefix := range site.Paths {
			if strings.HasPrefix(prefix, excluded) {
				locations[prefix] = ""
			} else if strings.HasPrefix(excluded, prefix) {
				locations[excluded] = ""
			}
		}
	}
	var extensions []string
	for _, ext := range site.Extensions {
		if imageTypes[ext] != "" {
			extensions = append(extensions, ext)
		}
	}
	var b strings.Builder
	for _, prefix := range slices.Sorted(maps.Keys(locations)) {
		dir := locations[prefix]
		if strings.ContainsAny(prefix+dir, "$\"\\\r\n\x00") {
			return fmt.Errorf("unsupported character in nginx path for %s", domain)
		}
		fmt.Fprintf(&b, `location ^~ "%s" {
`, prefix)
		if dir == "" || len(extensions) == 0 {
			b.WriteString("    return 404;\n")
		} else {
			dir = filepath.Clean(dir)
			fmt.Fprintf(&b, `    alias "%s/";
    disable_symlinks on "from=%s";
    if ($uri !~* \.(%s)$) { return 404; }
    try_files $uri @assets_downloader;
`, dir, dir, strings.Join(extensions, "|"))
		}
		b.WriteString("}\n\n")
	}
	fmt.Fprintf(&b, `location @assets_downloader {
    proxy_set_header Host %s;
    proxy_set_header Cookie "";
    proxy_set_header Authorization "";
    proxy_pass http://%s;
}
`, domain, addr)
	_, err = io.WriteString(out, b.String())
	return err
}
