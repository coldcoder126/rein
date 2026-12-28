module github.com/coldcoder126/rein/chat/api/openai

go 1.26.0

require (
	github.com/coldcoder126/rein v0.3.5
	github.com/coldcoder126/rein/chat/imageproc v0.3.5
	github.com/openai/openai-go/v4 v4.16.1
)

require (
	github.com/bahlo/generic-list-go v0.2.0 // indirect
	github.com/buger/jsonparser v1.1.2 // indirect
	github.com/coder/websocket v1.8.16 // indirect
	github.com/invopop/jsonschema v0.14.0 // indirect
	github.com/pb33f/ordered-map/v2 v2.3.1 // indirect
	github.com/rwcarlsen/goexif v0.0.0-20190401172101-9e8deecbddbd // indirect
	github.com/santhosh-tekuri/jsonschema/v6 v6.0.3 // indirect
	github.com/tidwall/gjson v1.21.2 // indirect
	github.com/tidwall/match v1.2.0 // indirect
	github.com/tidwall/pretty v1.3.1 // indirect
	github.com/tidwall/sjson v1.2.12 // indirect
	go.yaml.in/yaml/v4 v4.0.0-rc.2 // indirect
	golang.org/x/image v0.49.0 // indirect
	golang.org/x/text v0.45.0 // indirect
)

replace github.com/coldcoder126/rein => ../../..

replace github.com/coldcoder126/rein/chat/imageproc => ../../../chat/imageproc
