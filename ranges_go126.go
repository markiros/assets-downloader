//go:build go1.26

package main

import (
	"os"
	"strings"
)

// With a go 1.25 module, newer toolchains default to a single range.
// Early Go 1.26 releases reject //go:debug for this setting but ignore it
// in the environment. Keep explicit operator settings and ServeContent's limit.
func init() {
	settings := os.Getenv("GODEBUG")
	if !strings.Contains(","+settings, ",httpservecontentmaxranges=") {
		os.Setenv("GODEBUG", strings.TrimPrefix(settings+",httpservecontentmaxranges=200", ","))
	}
}
