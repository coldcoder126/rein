package agent

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/coldcoder126/rein/chat"
	"github.com/coldcoder126/rein/chat/chattest"
	"github.com/coldcoder126/rein/tool"
)

type stubTool struct {
	name       string
	delay      time.Duration
	sequential bool
	schema     string
	run        func(ctx *tool.Context, args json.RawMessage) (*tool.Result, error)
}

func (t stubTool) Def() chat.ToolDef {
	schema := t.schema
	if schema == "" {
		schema = `{"type":"object"}`
	}
	return chat.ToolDef{Name: t.name, InputSchema: json.RawMessage(schema)}
}

func (t stubTool) Execute(ctx *tool.Context, args json.RawMessage) (*tool.Result, error) {
	if t.delay > 0 {
		time.Sleep(t.delay)
	}
	if t.run != nil {
		return t.run(ctx, args)
	}
	return tool.Text(t.name + " result"), nil
}

func (t stubTool) Sequential() bool { return t.sequential }

func user(text string) []chat.Message { return []chat.Message{chat.NewUserTextMessage(text)} }

func call(id, name, args string) chat.ToolCall {
	return chat.ToolCall{ID: id, Name: name, Arguments: json.RawMessage(args)}
}

// toolTexts returns the text of each tool result in the result, in order.
func toolTexts(result *Result) []string {
	var out []string
	for _, msg := range result.Messages {
		if msg.Role == chat.RoleTool {
			out = append(out, msg.TextContent())
		}
	}
	return out
}

func roles(msgs []chat.Message) string {
	var out []string
	for _, msg := range msgs {
		out = append(out, string(msg.Role))
	}
	return strings.Join(out, ",")
}

func TestRunModelFailureEndsRunWithFailedMessage(t *testing.T) {
	client := chattest.NewClient(func(_ context.Context, b *chat.Builder) {
		b.TextDelta("半截")
		b.Fail(&chat.Error{Kind: chat.KindServer, Message: "上游过载"})
	})
	var sawEnd, sawAgentEnd bool
	result, err := (&Agent{
		Model: client,
	}).Run(context.Background(), Input{
		Messages: user("hi"),
		Emit: func(_ context.Context, event Event) error {
			sawEnd = sawEnd || (event.Type == EventMessageEnd && event.Message.StopReason == chat.StopReasonError)
			sawAgentEnd = sawAgentEnd || event.Type == EventAgentEnd
			return nil
		},
	})
	var ce *chat.Error
	if !errors.As(err, &ce) || ce.Kind != chat.KindServer {
		t.Fatalf("a model failure should return a classified *chat.Error with a valid result: %v", err)
	}
	if !sawEnd || !sawAgentEnd || result.Status != StatusFailed {
		t.Fatalf("a failure should also emit message_end and agent_end: end=%v agentEnd=%v status=%s", sawEnd, sawAgentEnd, result.Status)
	}
	final := result.Final
	if final == nil || final.ErrorKind != chat.KindServer || final.TextContent() != "半截" || len(result.Messages) != 1 {
		t.Fatalf("the final message should keep the failure and the content generated so far: %+v", final)
	}
}

func TestRunEmitErrorStopsRun(t *testing.T) {
	boom := errors.New("emit 失败")
	_, err := (&Agent{
		Model: chattest.NewClient(chattest.Say("你好")),
	}).Run(context.Background(), Input{
		Messages: user("hi"),
		Emit: func(_ context.Context, event Event) error {
			if event.Type == EventMessageUpdate {
				return boom
			}
			return nil
		},
	})
	if !errors.Is(err, boom) {
		t.Fatalf("an Emit error should stop the run: %v", err)
	}
}

func TestRunMaxTurnsEmitsAgentEnd(t *testing.T) {
	client := chattest.NewClient(chattest.CallTools(call("1", "t", "")), chattest.CallTools(call("2", "t", "")), chattest.Say("不应到达"))
	var ended bool
	result, err := (&Agent{
		Model:    client,
		Tools:    []tool.Tool{stubTool{name: "t"}},
		MaxTurns: 2,
	}).Run(context.Background(), Input{
		Messages: user("循环"),
		Emit: func(_ context.Context, event Event) error {
			ended = ended || event.Type == EventAgentEnd
			return nil
		},
	})
	if !errors.Is(err, ErrMaxTurnsExceeded) || result.Status != StatusMaxTurns || result.Turns != 2 || !ended {
		t.Fatalf("should end with max_turns and emit agent_end: %+v %v ended=%v", result, err, ended)
	}
	if len(toolTexts(result)) != 2 {
		t.Fatalf("results of executed tools should be kept: %+v", result.Messages)
	}
}

func TestSteeringAndFollowUp(t *testing.T) {
	client := chattest.NewClient(
		chattest.CallTools(call("1", "t", "")), // turn 0: call the tool
		chattest.Say("已按新要求处理"),                // turn 1: sees the steering message
		chattest.Say("后续任务完成"),                 // turn 2: follow-up
	)
	steering := [][]chat.Message{user("改一下方向")}
	followUp := [][]chat.Message{user("再做一件事")}
	take := func(queue *[][]chat.Message) func(context.Context) ([]chat.Message, error) {
		return func(context.Context) ([]chat.Message, error) {
			if len(*queue) == 0 {
				return nil, nil
			}
			next := (*queue)[0]
			*queue = (*queue)[1:]
			return next, nil
		}
	}
	result, err := (&Agent{
		Model: client,
		Tools: []tool.Tool{stubTool{name: "t"}},
	}).Run(context.Background(), Input{
		Messages: user("开始"),
		Steering: take(&steering),
		FollowUp: take(&followUp),
	})
	if err != nil || result.Status != StatusCompleted || result.Turns != 3 {
		t.Fatalf("should run three turns: %+v %v", result, err)
	}
	if got := roles(result.Messages); got != "assistant,tool,user,assistant,user,assistant" {
		t.Fatalf("steering should be injected after tool results and follow-up when the run would end: %s", got)
	}
	requests := client.Requests()
	if last := requests[1].Messages; last[len(last)-1].TextContent() != "改一下方向" {
		t.Fatalf("the second request should end with the steering message: %+v", last)
	}
	if last := requests[2].Messages; last[len(last)-1].TextContent() != "再做一件事" {
		t.Fatalf("the third request should end with the follow-up message: %+v", last)
	}
}

func TestTerminateEndsLoopWithoutAnotherModelCall(t *testing.T) {
	client := chattest.NewClient(chattest.CallTools(call("1", "finish", "")), chattest.Say("不应到达"))
	result, err := (&Agent{
		Model: client,
		Tools: []tool.Tool{
			stubTool{name: "finish", run: func(*tool.Context, json.RawMessage) (*tool.Result, error) {
				return &tool.Result{Content: []chat.ContentBlock{chat.Text("done")}, Terminate: true}, nil
			}},
		},
	}).Run(context.Background(), Input{
		Messages: user("结束"),
	})
	if err != nil || result.Status != StatusCompleted || len(client.Requests()) != 1 {
		t.Fatalf("Terminate should end the run directly: %+v %v", result, err)
	}
}

func TestFailedRunReturnsTheModelError(t *testing.T) {
	original := &chat.Error{Kind: chat.KindRateLimit, Status: 429, RetryAfter: 2 * time.Second, RequestID: "req_1", Message: "限流"}
	client := chattest.NewClient(func(_ context.Context, b *chat.Builder) { b.Fail(original) })
	result, err := (&Agent{Model: client}).Run(context.Background(), Input{Messages: user("问题")})
	var ce *chat.Error
	if !errors.As(err, &ce) || ce.Status != 429 || ce.RetryAfter != 2*time.Second || ce.RequestID != "req_1" || result.Status != StatusFailed {
		t.Fatalf("a failed run should return the model's error with its status, retry delay and request ID: %#v", err)
	}
}

type fakeToolset struct {
	tools        []tool.Tool
	instructions string
	seen         []tool.RunInfo
}

func (f *fakeToolset) Tools(_ context.Context, info tool.RunInfo) ([]tool.Tool, error) {
	f.seen = append(f.seen, info)
	return f.tools, nil
}

func (f *fakeToolset) Instructions(context.Context, tool.RunInfo) (string, error) {
	return f.instructions, nil
}

func TestToolsetsInstructionAndToolContext(t *testing.T) {
	var got *tool.Context
	set := &fakeToolset{instructions: "工具集说明", tools: []tool.Tool{stubTool{name: "from_set", run: func(ctx *tool.Context, _ json.RawMessage) (*tool.Result, error) {
		got = ctx
		return tool.Text("ok"), nil
	}}}}
	client := chattest.NewClient(chattest.CallTools(call("c9", "from_set", "")), chattest.Say("完成"))
	a := &Agent{
		Model:    client,
		Tools:    []tool.Tool{stubTool{name: "fixed"}},
		Toolsets: []tool.Toolset{set},
		InstructionFunc: func(_ context.Context, info tool.RunInfo) (string, error) {
			return "会话 " + info.SessionID + " 的提示词", nil
		},
	}
	info := tool.RunInfo{SessionID: "s1", RunID: "r1"}
	if _, err := a.Run(context.Background(), Input{RunInfo: info, Messages: user("执行")}); err != nil {
		t.Fatal(err)
	}
	requests := client.Requests()
	if requests[0].SystemPrompt != "会话 s1 的提示词\n\n工具集说明" {
		t.Fatalf("the system prompt should come from the function with the toolset instructions appended: %q", requests[0].SystemPrompt)
	}
	if len(requests[0].Tools) != 2 || requests[0].Tools[1].Name != "from_set" {
		t.Fatalf("toolset tools should be added to the request: %+v", requests[0].Tools)
	}
	if len(set.seen) != 1 || set.seen[0].SessionID != info.SessionID || set.seen[0].RunID != info.RunID || set.seen[0].RootSessionID != "s1" {
		t.Fatalf("toolsets should be resolved once at the start of each run: %+v", set.seen)
	}
	if got == nil || got.SessionID != "s1" || got.RunID != "r1" || got.Call.ID != "c9" {
		t.Fatalf("tools should receive the session, run and call info: %+v", got)
	}

	dup := &Agent{Model: client, Tools: []tool.Tool{stubTool{name: "from_set"}}, Toolsets: []tool.Toolset{set}}
	if _, err := dup.Run(context.Background(), Input{Messages: user("执行")}); err == nil || !strings.Contains(err.Error(), "duplicate") {
		t.Fatalf("duplicate tool names should fail: %v", err)
	}
	if _, err := (&Agent{}).Run(context.Background(), Input{Messages: user("x")}); err == nil {
		t.Fatal("a missing Model should fail")
	}
	bad := []chat.Message{{Role: chat.RoleAssistant, Content: []chat.ContentBlock{chat.Text("x")}}}
	if _, err := a.Run(context.Background(), Input{Messages: bad}); err == nil {
		t.Fatal("history ending with an assistant message should fail")
	}
}
