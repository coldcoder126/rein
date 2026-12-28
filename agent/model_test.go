package agent

import (
	"context"
	"strings"
	"testing"

	"github.com/coldcoder126/rein/chat"
	"github.com/coldcoder126/rein/chat/chattest"
	"github.com/coldcoder126/rein/tool"
)

func TestRunPassesOptionsAndTurnIndex(t *testing.T) {
	client := chattest.NewClient(chattest.CallTools(call("call_1", "lookup", "")), chattest.Say("完成"))
	_, err := (&Agent{
		Model: client,
		Tools: []tool.Tool{stubTool{name: "lookup"}},
		Options: chat.Options{
			MaxTokens: 77, Temperature: new(0.0), Reasoning: chat.ReasoningHigh,
			Metadata: map[string]string{"run_id": "run-1", "turn_index": "caller"},
		},
	}).Run(context.Background(), Input{
		Messages: user("查询"),
	})
	if err != nil {
		t.Fatal(err)
	}
	requests := client.Requests()
	if len(requests) != 2 {
		t.Fatalf("expected two model requests: %d", len(requests))
	}
	for i, req := range requests {
		if req.MaxTokens != 77 || req.Temperature == nil || *req.Temperature != 0 || req.Reasoning != chat.ReasoningHigh {
			t.Fatalf("model options should be passed through unchanged: %+v", req.Options)
		}
		if req.Metadata["run_id"] != "run-1" || req.Metadata["turn_index"] != string(rune('0'+i)) {
			t.Fatalf("wrong metadata: %+v", req.Metadata)
		}
	}
}

func TestInputModelOverridesAgentModel(t *testing.T) {
	client := chattest.NewClient(chattest.Say("完成"))
	if _, err := (&Agent{}).Run(context.Background(), Input{Messages: user("查询"), Model: client}); err != nil || len(client.Requests()) != 1 {
		t.Fatalf("the run should use Input.Model: %v requests=%d", err, len(client.Requests()))
	}
	if _, err := (&Agent{}).Run(context.Background(), Input{Messages: user("查询")}); err == nil {
		t.Fatal("a run without any model should fail")
	}
}

func TestRunEmitsAssistantStreamEvents(t *testing.T) {
	client := chattest.NewClient(func(_ context.Context, b *chat.Builder) {
		b.ThinkingDelta("想")
		b.TextDelta("你")
		b.TextDelta("好")
		b.Done("")
	})
	var types []chat.EventType
	var lifecycle []string
	var lastSnapshot string
	result, err := (&Agent{
		Model: client,
	}).Run(context.Background(), Input{
		Messages: user("hi"),
		Emit: func(_ context.Context, event Event) error {
			if event.Type == EventMessageUpdate {
				types = append(types, event.AssistantEvent.Type)
				lastSnapshot = event.Message.TextContent()
			} else {
				lifecycle = append(lifecycle, string(event.Type))
			}
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []chat.EventType{
		chat.EventThinkingStart, chat.EventThinkingDelta, chat.EventThinkingEnd,
		chat.EventTextStart, chat.EventTextDelta, chat.EventTextDelta, chat.EventTextEnd,
	}
	if len(types) != len(want) {
		t.Fatalf("wrong message_update event sequence: %v", types)
	}
	for i := range want {
		if types[i] != want[i] {
			t.Fatalf("wrong message_update event sequence: %v", types)
		}
	}
	if got := strings.Join(lifecycle, ","); got != "agent_start,turn_start,message_start,message_end,turn_end,agent_end" {
		t.Fatalf("wrong lifecycle event order: %s", got)
	}
	if lastSnapshot != "你好" || result.Final.TextContent() != "你好" {
		t.Fatalf("wrong snapshot content: snapshot=%q final=%q", lastSnapshot, result.Final.TextContent())
	}
}

func TestRunKeepsBlockOrderAcrossTurns(t *testing.T) {
	client := chattest.NewClient(
		func(_ context.Context, b *chat.Builder) {
			b.ThinkingDelta("先想")
			b.ThinkingSignature("sig")
			b.TextDelta("我来查")
			b.ToolCall("call_1", "lookup", nil)
			b.Done("")
		},
		chattest.Say("完成"),
	)
	_, err := (&Agent{
		Model: client,
		Tools: []tool.Tool{stubTool{name: "lookup"}},
	}).Run(context.Background(), Input{
		Messages: user("查"),
	})
	if err != nil {
		t.Fatal(err)
	}
	second := client.Requests()[1].Messages
	if roles(second) != "user,assistant,tool" {
		t.Fatalf("wrong context structure in the second turn: %s", roles(second))
	}
	for i, want := range []chat.ContentType{chat.ContentTypeThinking, chat.ContentTypeText, chat.ContentTypeToolCall} {
		if second[1].Content[i].Type != want {
			t.Fatalf("assistant content block order changed: %+v", second[1].Content)
		}
	}
}

func TestStreamSnapshotsShareBytesButStayStable(t *testing.T) {
	image := []byte("生成的图片")
	client := chattest.NewClient(func(_ context.Context, b *chat.Builder) {
		b.Image("image/png", image)
		b.TextDelta("第一段")
		b.TextDelta("第二段")
		b.Done("")
	})
	var kept []*chat.Message
	result, err := (&Agent{Model: client}).Run(context.Background(), Input{
		Messages: user("画一张图"),
		Emit: func(_ context.Context, event Event) error {
			if event.Type == EventMessageUpdate {
				kept = append(kept, event.Message)
			}
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	var texts []string
	for _, msg := range kept {
		texts = append(texts, msg.TextContent())
		if len(msg.Content) > 0 && &msg.Content[0].Data[0] != &image[0] {
			t.Fatal("snapshots should share media data instead of copying it on every event")
		}
	}
	if got := strings.Join(texts, "|"); !strings.Contains(got, "|第一段|第一段第二段") || texts[0] != "" {
		t.Fatalf("snapshots kept earlier should not change with later output: %s", got)
	}
	if result.Final.TextContent() != "第一段第二段" {
		t.Fatalf("wrong final message: %q", result.Final.TextContent())
	}
}

func TestToolCallEventsAreSnapshots(t *testing.T) {
	client := chattest.NewClient(chattest.CallTools(call("1", "lookup", `{"q":"a"}`)), chattest.Say("完成"))
	calls := map[chat.EventType]*chat.ToolCall{}
	_, err := (&Agent{Model: client, Tools: []tool.Tool{stubTool{name: "lookup"}}}).Run(context.Background(), Input{
		Messages: user("查"),
		Emit: func(_ context.Context, event Event) error {
			if ae := event.AssistantEvent; ae != nil && ae.ToolCall != nil {
				calls[ae.Type] = ae.ToolCall
			}
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if start := calls[chat.EventToolCallStart]; start == nil || len(start.Arguments) != 0 {
		t.Fatalf("a kept start event should not change when the arguments arrive: %+v", start)
	}
	if end := calls[chat.EventToolCallEnd]; end == nil || string(end.Arguments) != `{"q":"a"}` {
		t.Fatalf("the end event should carry the arguments: %+v", end)
	}
}
