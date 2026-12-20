//go:build e2e

package main

// The automation plugin is compiled in only for local end-to-end checks built
// with -tags e2e. Release builds and ordinary tests do not include it.
import _ "github.com/egoist/mygo/plugins/automation"
