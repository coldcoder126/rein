module github.com/coldcoder126/rein/examples

go 1.26.0

require (
	github.com/coldcoder126/rein v0.3.4
	github.com/coldcoder126/rein/chat/api/anthropic v0.3.4
	github.com/coldcoder126/rein/chat/api/openai v0.3.4
	github.com/coldcoder126/rein/tool/mcp v0.3.4
	github.com/modelcontextprotocol/go-sdk v1.9.1
)

require (
	github.com/anthropics/anthropic-sdk-go/v2 v2.27.0 // indirect
	github.com/bahlo/generic-list-go v0.2.0 // indirect
	github.com/buger/jsonparser v1.1.2 // indirect
	github.com/cespare/xxhash/v2 v2.3.0 // indirect
	github.com/coder/websocket v1.8.16 // indirect
	github.com/go-logr/logr v1.4.4 // indirect
	github.com/go-logr/stdr v1.2.2 // indirect
	github.com/google/jsonschema-go v0.4.3 // indirect
	github.com/invopop/jsonschema v0.14.0 // indirect
	github.com/openai/openai-go/v4 v4.16.1 // indirect
	github.com/pb33f/ordered-map/v2 v2.3.1 // indirect
	github.com/santhosh-tekuri/jsonschema/v6 v6.0.3 // indirect
	github.com/segmentio/asm v1.1.3 // indirect
	github.com/segmentio/encoding v0.5.4 // indirect
	github.com/standard-webhooks/standard-webhooks/libraries v0.0.1 // indirect
	github.com/tidwall/gjson v1.21.2 // indirect
	github.com/tidwall/match v1.2.0 // indirect
	github.com/tidwall/pretty v1.3.1 // indirect
	github.com/tidwall/sjson v1.2.12 // indirect
	github.com/yosida95/uritemplate/v3 v3.0.2 // indirect
	go.opentelemetry.io/auto/sdk v1.2.1 // indirect
	go.opentelemetry.io/otel v1.47.0 // indirect
	go.opentelemetry.io/otel/log v1.47.0 // indirect
	go.opentelemetry.io/otel/metric v1.47.0 // indirect
	go.opentelemetry.io/otel/trace v1.47.0 // indirect
	go.yaml.in/yaml/v4 v4.0.0-rc.2 // indirect
	golang.org/x/oauth2 v0.36.0 // indirect
	golang.org/x/sync v0.25.0 // indirect
	golang.org/x/sys v0.49.0 // indirect
	golang.org/x/text v0.45.0 // indirect
	golang.org/x/time v0.15.0 // indirect
)

replace github.com/coldcoder126/rein => ..

replace github.com/coldcoder126/rein/chat/api/anthropic => ../chat/api/anthropic

replace github.com/coldcoder126/rein/chat/api/openai => ../chat/api/openai

// Only the tests of chat/api/openai use it, but go mod tidy needs it too.
replace github.com/coldcoder126/rein/chat/imageproc => ../chat/imageproc

replace github.com/coldcoder126/rein/tool/mcp => ../tool/mcp
