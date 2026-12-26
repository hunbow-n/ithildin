module github.com/hunbow-n/ithildin

go 1.26.0

// CI installs this exact toolchain (setup-go reads it); keep it on the latest patch.
toolchain go1.27.5

require (
	github.com/google/jsonschema-go v0.4.4
	github.com/klauspost/compress v1.21.0
	github.com/kljensen/snowball v0.10.0
	github.com/modelcontextprotocol/go-sdk v1.9.1
	github.com/ncruces/go-sqlite3 v0.39.0
	github.com/petar-dambovaliev/aho-corasick v0.0.0-20250424160509-463d218d4745
	github.com/tailscale/hujson v0.0.0-20261208193648-91791f591629
	go.yaml.in/yaml/v3 v3.0.6
	golang.org/x/crypto v0.62.0
	golang.org/x/sys v0.51.0
	golang.org/x/term v0.49.0
)

require (
	github.com/ncruces/go-sqlite3-wasm/v6 v6.8.35500 // indirect
	github.com/ncruces/julianday v1.0.0 // indirect
	github.com/segmentio/asm v1.1.3 // indirect
	github.com/segmentio/encoding v0.5.4 // indirect
	github.com/yosida95/uritemplate/v3 v3.0.2 // indirect
	golang.org/x/oauth2 v0.35.0 // indirect
	golang.org/x/sync v0.25.0 // indirect
	golang.org/x/time v0.15.0 // indirect
	lukechampine.com/adiantum v1.1.1 // indirect
)
