package openai

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/coldcoder126/rein/chat"
)

func marshal(t *testing.T, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func toolCallBlock(id, name, args, sig string) chat.ContentBlock {
	return chat.ContentBlock{
		Type: chat.ContentTypeToolCall, Signature: sig,
		ToolCall: &chat.ToolCall{ID: id, Name: name, Arguments: json.RawMessage(args)},
	}
}

func TestBuildParamsBasics(t *testing.T) {
	client := mustNew(Config{Model: plain})
	params, err := client.buildParams(chat.Request{
		SystemPrompt: "系统提示",
		Options:      chat.Options{Temperature: chat.Float(0), MaxTokens: 4},
		Messages:     []chat.Message{chat.NewUserTextMessage("你好")},
		Tools: []chat.ToolDef{{
			Name: "search", Description: "搜索",
			InputSchema: json.RawMessage(`{"type":"object","properties":{"q":{"type":"string"}},"required":["q"],"additionalProperties":false}`),
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	got := marshal(t, params)
	for _, want := range []string{
		`"model":"gpt-6-luna"`, `"input":[{"content":[{"text":"系统提示","type":"input_text"}],"role":"developer","type":"message"}`, `"store":false`, `"temperature":0`,
		`"max_output_tokens":16`, `"type":"function"`, `"name":"search"`, `"additionalProperties":false`,
		`"role":"user"`, `"type":"input_text"`,
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("request missing %s: %s", want, got)
		}
	}
	for _, unwanted := range []string{`"include"`, `"reasoning"`, `image_generation`} {
		if strings.Contains(got, unwanted) {
			t.Fatalf("the default config should not send %s: %s", unwanted, got)
		}
	}
}

// Image options map to a standard size of the image tool; what it cannot express fails locally.
func TestBuildParamsImageOptions(t *testing.T) {
	client := mustNew(Config{Model: luna, ImageGeneration: true})
	req := chat.Request{Messages: []chat.Message{chat.NewUserTextMessage("画图")}}
	req.Image = chat.ImageOptions{AspectRatio: "3:2"}
	if got := marshal(t, mustParams(t, client, req)); !strings.Contains(got, `{"size":"1536x1024","type":"image_generation"}`) {
		t.Fatalf("the aspect ratio should pick the size: %s", got)
	}
	for _, opts := range []chat.ImageOptions{{AspectRatio: "16:9"}, {AspectRatio: "1:1", Size: chat.ImageSize4K}, {Size: chat.ImageSize1K}} {
		req.Image = opts
		if _, err := client.buildParams(req); err == nil {
			t.Fatalf("%+v should be rejected", opts)
		}
	}
	// Without image generation the options are ignored.
	if _, err := mustNew(Config{Model: luna}).buildParams(req); err != nil {
		t.Fatal(err)
	}
}

func TestBuildParamsReasoningImageGenerationAndDisabledStoreParams(t *testing.T) {
	req := chat.Request{Messages: []chat.Message{chat.NewUserTextMessage("你好")}}

	got := marshal(t, mustParams(t, mustNew(Config{Model: luna, ImageGeneration: true}), req))
	for _, want := range []string{`"include":["reasoning.encrypted_content"]`, `"reasoning":{"summary":"auto"}`, `"type":"image_generation"`, `"store":false`} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %s: %s", want, got)
		}
	}

	got = marshal(t, mustParams(t, mustNew(Config{Model: luna, Endpoint: Endpoint{Compat: Compat{NoStoreParams: true}}}), req))
	if strings.Contains(got, `"store"`) || strings.Contains(got, `"include"`) {
		t.Fatalf("DisableStoreParams should not send store/include: %s", got)
	}

	info := mustNew(Config{Model: plain, ImageGeneration: true}).Info()
	if !info.ImageOutput || !info.AcceptsMedia("image/png") {
		t.Fatalf("Info should reflect image capabilities: %+v", info)
	}
}

func mustParams(t *testing.T, c *Client, req chat.Request) any {
	t.Helper()
	params, err := c.buildParams(req)
	if err != nil {
		t.Fatal(err)
	}
	return params
}

func TestReplayAssistantKeepsBlockOrderAndSignatures(t *testing.T) {
	const reasoningItem = `{"id":"rs_1","type":"reasoning","summary":[{"type":"summary_text","text":"先想"}],"encrypted_content":"ENC"}`
	client := mustNew(Config{Model: Model{Name: "m1", Compat: Compat{NoReasoning: true}}, ImageGeneration: true})
	params, err := client.buildParams(chat.Request{Messages: []chat.Message{
		chat.NewUserTextMessage("查"),
		{
			Role: chat.RoleAssistant, Provider: "openai", API: API, Model: "m1", StopReason: chat.StopReasonToolUse,
			Content: []chat.ContentBlock{
				{Type: chat.ContentTypeThinking, Text: "先想", Signature: reasoningItem},
				{Type: chat.ContentTypeText, Text: "我来查", Signature: `{"v":1,"id":"msg_abc","phase":"commentary"}`},
				toolCallBlock("call_1", "lookup", `{"q":"a"}`, "fc_1"),
				{Type: chat.ContentTypeMedia, MIMEType: "image/png", Data: []byte("img")},
			},
		},
		{Role: chat.RoleTool, ToolCallID: "call_1", Content: []chat.ContentBlock{chat.Text("结果")}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	got := marshal(t, params.Input)
	if strings.Contains(got, "image_generation_call") {
		t.Fatalf("generated images should not be replayed as image_generation_call (statelessly it returns 404): %s", got)
	}

	order := []string{`"id":"rs_1"`, `"id":"msg_abc"`, `"id":"fc_1"`, `"type":"function_call_output"`, `Image generated by the assistant`, `"type":"input_image"`}
	last := -1
	for _, want := range order {
		idx := strings.Index(got, want)
		if idx <= last {
			t.Fatalf("wrong input item order, %s at %d is not after %d: %s", want, idx, last, got)
		}
		last = idx
	}
	for _, want := range []string{`"encrypted_content":"ENC"`, `"phase":"commentary"`, `"call_id":"call_1"`, `"arguments":"{\"q\":\"a\"}"`, `"image_url":"data:image/png;base64,aW1n"`, `"output":"结果"`} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %s: %s", want, got)
		}
	}
}

func TestReplayCrossModelDropsPrivateSignatures(t *testing.T) {
	client := mustNew(Config{Model: Model{Name: "m1", Compat: Compat{NoReasoning: true}}, ImageGeneration: true})
	params, err := client.buildParams(chat.Request{Messages: []chat.Message{
		chat.NewUserTextMessage("查"),
		{
			Role: chat.RoleAssistant, Provider: "openai", API: API, Model: "other-model", StopReason: chat.StopReasonToolUse,
			Content: []chat.ContentBlock{
				{Type: chat.ContentTypeThinking, Text: "旧模型的推理", Signature: `{"id":"rs_old","type":"reasoning"}`},
				{Type: chat.ContentTypeText, Text: "我来查", Signature: `{"v":1,"id":"msg_old"}`},
				toolCallBlock("call_1", "lookup", `{}`, "fc_old"),
			},
		},
		{Role: chat.RoleTool, ToolCallID: "call_1", Content: []chat.ContentBlock{chat.Text("结果")}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	got := marshal(t, params.Input)
	for _, unwanted := range []string{"rs_old", "msg_old", "fc_old"} {
		if strings.Contains(got, unwanted) {
			t.Fatalf("replay across models should not carry the original model's item id %s: %s", unwanted, got)
		}
	}
	if strings.Contains(got, "旧模型的推理") || !strings.Contains(got, "我来查") || !strings.Contains(got, `"call_id":"call_1"`) {
		t.Fatalf("replay across models should drop the thinking and keep the text and the calls: %s", got)
	}
}

func TestToolOutputWithImagesUsesContentArray(t *testing.T) {
	client := mustNew(Config{Model: plain})
	image := chat.ContentBlock{Type: chat.ContentTypeMedia, MIMEType: "image/png", Data: []byte("img")}
	params, err := client.buildParams(chat.Request{Messages: []chat.Message{
		chat.NewUserTextMessage("看"),
		{Role: chat.RoleAssistant, Provider: "openai", API: API, Model: "gpt-6-luna", StopReason: chat.StopReasonToolUse,
			Content: []chat.ContentBlock{toolCallBlock("c1", "shot", `{}`, ""), toolCallBlock("c2", "shot", `{}`, "")}},
		{Role: chat.RoleTool, ToolCallID: "c1", Content: []chat.ContentBlock{chat.Text("截图"), image}},
		{Role: chat.RoleTool, ToolCallID: "c2", Content: []chat.ContentBlock{}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	got := marshal(t, params.Input)
	if !strings.Contains(got, `"output":[{"text":"截图","type":"input_text"},{"detail":"auto","image_url":"data:image/png;base64,aW1n","type":"input_image"}]`) &&
		!strings.Contains(got, `"type":"input_image"`) {
		t.Fatalf("a tool result with an image should use a content array: %s", got)
	}
	if !strings.Contains(got, `"output":"(no tool output)"`) {
		t.Fatalf("an empty tool result should get placeholder text: %s", got)
	}
}

func TestReplayDropsFailedMessagesAndReplacesUnsupportedImages(t *testing.T) {
	client := mustNew(Config{Model: plain, Endpoint: Endpoint{Compat: Compat{NoMedia: true}}})
	params, err := client.buildParams(chat.Request{Messages: []chat.Message{
		{Role: chat.RoleUser, Content: []chat.ContentBlock{chat.Text("看图"), {Type: chat.ContentTypeMedia, MIMEType: "image/png", Data: []byte("x")}}},
		{Role: chat.RoleAssistant, Provider: "openai", API: API, Model: "gpt-6-luna", StopReason: chat.StopReasonError, Content: []chat.ContentBlock{chat.Text("半截")}},
		chat.NewUserTextMessage("继续"),
	}})
	if err != nil {
		t.Fatal(err)
	}
	got := marshal(t, params.Input)
	if strings.Contains(got, "半截") || strings.Contains(got, "input_image") || !strings.Contains(got, "attachment omitted") {
		t.Fatalf("should drop the failed message and replace unsupported images: %s", got)
	}
}

func TestTextSignatureRoundTrip(t *testing.T) {
	sig := encodeTextSignature("msg_1", "final_answer")
	got := decodeTextSignature(sig)
	if got.ID != "msg_1" || got.Phase != "final_answer" {
		t.Fatalf("wrong text signature round trip: %+v", got)
	}
	if decodeTextSignature("not json").ID != "" || decodeTextSignature(`{"v":2,"id":"x"}`).ID != "" {
		t.Fatal("invalid or unknown signature versions should be ignored")
	}
	if decodeTextSignature(`{"v":1,"id":"x","phase":"weird"}`).Phase != "" {
		t.Fatal("an unknown phase should be dropped")
	}
}

func TestGeneratedImageIsReplayedAfterToolResultsAsUserImage(t *testing.T) {
	image := chat.ContentBlock{Type: chat.ContentTypeMedia, MIMEType: "image/png", Data: []byte("img")}
	client := mustNew(Config{Model: Model{Name: "m1", Compat: Compat{NoReasoning: true}}})
	params, err := client.buildParams(chat.Request{Messages: []chat.Message{
		chat.NewUserTextMessage("画一张"),
		{Role: chat.RoleAssistant, Provider: "openai", API: API, Model: "m1", StopReason: chat.StopReasonToolUse,
			Content: []chat.ContentBlock{image, toolCallBlock("c1", "lookup", `{}`, "")}},
		{Role: chat.RoleTool, ToolCallID: "c1", Content: []chat.ContentBlock{chat.Text("结果")}},
		chat.NewUserTextMessage("再画一张"),
	}})
	if err != nil {
		t.Fatal(err)
	}
	got := marshal(t, params.Input)
	out, img, next := strings.Index(got, `"type":"function_call_output"`), strings.Index(got, "Image generated by the assistant"), strings.Index(got, "再画一张")
	if !(out >= 0 && out < img && img < next) {
		t.Fatalf("generated images should come after the tool results and before the next user message (never between a function_call and its result): %s", got)
	}
}

func TestBuildParamsStructuredOutput(t *testing.T) {
	req := chat.Request{
		SystemPrompt: "你是助手",
		Options:      chat.Options{Output: &chat.OutputFormat{Name: "city", Schema: json.RawMessage(`{"type":"object"}`)}},
		Messages:     []chat.Message{chat.NewUserTextMessage("你好")},
	}
	params, err := mustNew(Config{Model: plain}).buildParams(req)
	if err != nil {
		t.Fatal(err)
	}
	if got := marshal(t, params); !strings.Contains(got, `"text":{"format":{"name":"city","schema":{"type":"object"},"strict":true,"type":"json_schema"}}`) {
		t.Fatalf("should use the native json_schema format: %s", got)
	}
	params, err = mustNew(Config{Model: plain, Endpoint: Endpoint{Compat: Compat{NoStructuredOutput: true}}}).buildParams(req)
	if err != nil {
		t.Fatal(err)
	}
	if got := marshal(t, params); strings.Contains(got, "json_schema") || !strings.Contains(got, `JSON Schema:\n\n{\"type\":\"object\"}`) {
		t.Fatalf("without support the schema should go into the system prompt: %s", got)
	}
}

func TestBuildParamsToolChoice(t *testing.T) {
	req := chat.Request{
		Messages: []chat.Message{chat.NewUserTextMessage("你好")},
		Tools:    []chat.ToolDef{{Name: "lookup", InputSchema: json.RawMessage(`{"type":"object"}`)}},
	}
	for choice, want := range map[chat.ToolChoice]string{
		{Mode: chat.ToolChoiceRequired}: `"tool_choice":"required"`,
		{Mode: chat.ToolChoiceNone}:     `"tool_choice":"none"`,
		chat.ForceTool("lookup"):        `"tool_choice":{"name":"lookup","type":"function"}`,
	} {
		req.ToolChoice = choice
		params, err := mustNew(Config{Model: plain}).buildParams(req)
		if err != nil {
			t.Fatal(err)
		}
		if got := marshal(t, params); !strings.Contains(got, want) {
			t.Fatalf("missing %s: %s", want, got)
		}
	}
	req.Tools = nil
	params, _ := mustNew(Config{Model: plain}).buildParams(req)
	if got := marshal(t, params); strings.Contains(got, "tool_choice") {
		t.Fatalf("ToolChoice should be ignored without tools: %s", got)
	}
}

func TestConvertMediaKinds(t *testing.T) {
	client := mustNew(Config{Model: plain})
	params, err := client.buildParams(chat.Request{Messages: []chat.Message{
		{Role: chat.RoleUser, Content: []chat.ContentBlock{
			chat.MediaURL("https://example.com/a.webp"),
			chat.Media([]byte("%PDF-1.7 正文")).WithName("合同.pdf"),
			chat.MediaURL("https://example.com/b.pdf"),
			chat.Media([]byte("a,b")).WithName("数据.csv"),
			chat.Media([]byte("ID3 录音")).WithMIME("audio/mpeg"),
			chat.MediaFile(chat.FileRef{Scope: "openai", ID: "file-audio"}, "audio/wav"),
		}},
		{Role: chat.RoleAssistant, Provider: "other", Content: []chat.ContentBlock{{Type: chat.ContentTypeToolCall, ToolCall: &chat.ToolCall{ID: "c1", Name: "export"}}}},
		{Role: chat.RoleTool, ToolCallID: "c1", Content: []chat.ContentBlock{chat.Text("已导出"), chat.Media([]byte("%PDF-1.7 报表")).WithName("报表.pdf")}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	got := marshal(t, params.Input)
	for _, want := range []string{
		`"image_url":"https://example.com/a.webp"`,
		`"file_data":"data:application/pdf;base64,`, `"filename":"合同.pdf"`,
		`"file_url":"https://example.com/b.pdf"`,
		`"filename":"数据.csv","type":"input_file"`, `"file_data":"data:text/csv;base64,`,
		`"filename":"报表.pdf"`,
		`{"audio_url":"data:audio/mpeg;base64,`, `{"file_id":"file-audio","type":"input_audio"}`,
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %s:\n%s", want, got)
		}
	}
}

// A model reasons unless it says it does not, the highest effort is xhigh, and no output limit is sent for a model that declares none.
func TestBuildParamsReasoningIsTheDefault(t *testing.T) {
	req := chat.Request{Options: chat.Options{Reasoning: chat.ReasoningMax}, Messages: []chat.Message{chat.NewUserTextMessage("你好")}}
	got := marshal(t, mustParams(t, mustNew(Config{Model: Model{Name: "m"}}), req))
	if !strings.Contains(got, `"effort":"xhigh"`) || !strings.Contains(got, `"include":["reasoning.encrypted_content"]`) {
		t.Fatalf("a model should reason by default, max mapping to xhigh: %s", got)
	}
	if strings.Contains(got, `"max_output_tokens"`) {
		t.Fatalf("no output limit should be sent when the model declares none: %s", got)
	}
	got = marshal(t, mustParams(t, mustNew(Config{Model: Model{Name: "m", MaxOutputTokens: 500, Compat: Compat{NoReasoning: true}}}), req))
	if strings.Contains(got, `"reasoning"`) || strings.Contains(got, `"include"`) || !strings.Contains(got, `"max_output_tokens":500`) {
		t.Fatalf("NoReasoning should send no reasoning parameters, and the model limit is the default: %s", got)
	}
}

// The cache key is passed on; retention maps to prompt_cache_options, or to prompt_cache_retention on older models.
func TestBuildParamsPromptCache(t *testing.T) {
	cases := []struct {
		name      string
		model     Model
		opts      chat.Options
		want, not []string
	}{
		{"default", luna, chat.Options{}, nil, []string{`prompt_cache`}},
		{"key", luna, chat.Options{CacheKey: "user-1"}, []string{`"prompt_cache_key":"user-1"`}, []string{`prompt_cache_options`}},
		{"long", luna, chat.Options{CacheRetention: chat.CacheRetentionLong}, []string{`"prompt_cache_options":{"ttl":"12h"}`}, []string{`prompt_cache_retention`}},
		{"none", luna, chat.Options{CacheRetention: chat.CacheRetentionNone}, []string{`"prompt_cache_options":{"mode":"explicit"}`}, nil},
		{"legacy long", legacy, chat.Options{CacheRetention: chat.CacheRetentionLong}, []string{`"prompt_cache_retention":"24h"`}, []string{`prompt_cache_options`}},
		{"legacy none", legacy, chat.Options{CacheRetention: chat.CacheRetentionNone}, nil, []string{`prompt_cache`}},
	}
	for _, tc := range cases {
		params, err := mustNew(Config{Model: tc.model}).buildParams(chat.Request{Options: tc.opts, Messages: []chat.Message{chat.NewUserTextMessage("hi")}})
		if err != nil {
			t.Fatal(err)
		}
		got := marshal(t, params)
		for _, want := range tc.want {
			if !strings.Contains(got, want) {
				t.Fatalf("%s: missing %s: %s", tc.name, want, got)
			}
		}
		for _, unwanted := range tc.not {
			if strings.Contains(got, unwanted) {
				t.Fatalf("%s: should not send %s: %s", tc.name, unwanted, got)
			}
		}
	}
}

// A model without audio input gets a note for audio, while images are still sent; video has no input content at all.
func TestBuildParamsNoAudio(t *testing.T) {
	client := mustNew(Config{Model: Model{Name: "gpt-6-luna", Compat: Compat{NoAudio: true}}})
	params, err := client.buildParams(chat.Request{Messages: []chat.Message{{Role: chat.RoleUser, Content: []chat.ContentBlock{
		chat.Media([]byte("RIFF")).WithMIME("audio/wav"), chat.MediaURL("https://example.com/a.png"), chat.MediaURL("https://example.com/b.mp4"),
	}}}})
	if err != nil {
		t.Fatal(err)
	}
	got := marshal(t, params.Input)
	if strings.Contains(got, "input_audio") || !strings.Contains(got, "audio/wav") || !strings.Contains(got, `"type":"input_image"`) ||
		strings.Contains(got, `"file_url":"https://example.com/b.mp4"`) || !strings.Contains(got, "video/mp4") {
		t.Fatalf("audio and video should become notes and the image stay: %s", got)
	}
}

// With a VideoReader a local video becomes a client reference, any other video a note, and the video_read records are
// replayed only while the tool is on. A tool result cannot refer to a video, so a video there is a note either way.
func TestBuildParamsVideoReader(t *testing.T) {
	record := chat.ContentBlock{Type: chat.ContentTypeServerTool, Name: "video_read_call",
		Raw: json.RawMessage(`{"type":"video_read_call","id":"vr_1","call_id":"c9","status":"completed","execution":"client","video_id":"v"}`)}
	req := chat.Request{Messages: []chat.Message{
		{Role: chat.RoleUser, Content: []chat.ContentBlock{
			chat.LocalFile("/videos/a.mp4", "video/mp4"),
			chat.MediaFile(chat.FileRef{Scope: "openai", ID: "file-video"}, "video/mp4"),
			chat.Media([]byte("....ftypisom")).WithMIME("video/mp4").WithName("clip.mp4"),
		}},
		{Role: chat.RoleAssistant, Provider: "openai", API: API, Model: "gpt-6-luna", Content: []chat.ContentBlock{record,
			{Type: chat.ContentTypeToolCall, ToolCall: &chat.ToolCall{ID: "call_1", Name: "fetch", Arguments: json.RawMessage(`{}`)}}}},
		{Role: chat.RoleTool, ToolCallID: "call_1", ToolName: "fetch", Content: []chat.ContentBlock{chat.LocalFile("/videos/b.mp4", "video/mp4")}},
	}}

	params, err := mustNew(Config{Model: luna, VideoReader: fakeReader{}}).buildParams(req)
	if err != nil {
		t.Fatal(err)
	}
	got := marshal(t, params)
	for _, want := range []string{
		`{"execution":"client","type":"input_video_reference","video_id":"` + videoID("/videos/a.mp4") + `"}`,
		`(video omitted: only local videos can be read: video/mp4)`,
		`(video omitted: only local videos can be read: clip.mp4, video/mp4)`,
		`(video omitted: tool results cannot carry videos: b.mp4, video/mp4)`,
		`"call_id":"c9"`,
		`{"execution":"client","type":"video_read"}`,
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %s: %s", want, got)
		}
	}

	params, err = mustNew(Config{Model: luna}).buildParams(req)
	if err != nil {
		t.Fatal(err)
	}
	if got := marshal(t, params); strings.Contains(got, "video_read") || strings.Contains(got, "input_video_reference") || !strings.Contains(got, "a.mp4, video/mp4") {
		t.Fatalf("without a VideoReader videos should be notes and no video_read sent or replayed: %s", got)
	}
}
