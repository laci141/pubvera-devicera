module github.com/laci141/medical-device-intelligence

go 1.26.0

toolchain go1.26.11

// A CGo-free SQLite driver. Pure Go, so the "no cgo / no exec.Command"
// constraint holds. SQLite cannot be done in the standard library alone, so
// this dependency is deliberate.
require modernc.org/sqlite v1.37.0

// The /mcp endpoint (internal/cli/mcp.go): the official MCP Go SDK, and the
// token-bucket limiter the SDK already pulls in. No cgo in either.
require (
	github.com/modelcontextprotocol/go-sdk v1.7.0
	golang.org/x/time v0.16.0
)

require (
	github.com/dustin/go-humanize v1.0.1 // indirect
	github.com/google/jsonschema-go v0.4.3 // indirect
	github.com/google/uuid v1.6.0 // indirect
	github.com/mattn/go-isatty v0.0.20 // indirect
	github.com/ncruces/go-strftime v0.1.9 // indirect
	github.com/remyoudompheng/bigfft v0.0.0-20230129092748-24d4a6f8daec // indirect
	github.com/segmentio/asm v1.1.3 // indirect
	github.com/segmentio/encoding v0.5.4 // indirect
	github.com/yosida95/uritemplate/v3 v3.0.2 // indirect
	golang.org/x/exp v0.0.0-20250305212735-054e65f0b394 // indirect
	golang.org/x/oauth2 v0.35.0 // indirect
	golang.org/x/sync v0.20.0 // indirect
	golang.org/x/sys v0.44.0 // indirect
	modernc.org/libc v1.62.1 // indirect
	modernc.org/mathutil v1.7.1 // indirect
	modernc.org/memory v1.9.1 // indirect
)
