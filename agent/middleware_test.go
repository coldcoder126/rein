package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/coldcoder126/rein/chat"
	"github.com/coldcoder126/rein/chat/chattest"
	"github.com/coldcoder126/rein/tool"
)

func TestHooks(t *testing.T) {
	client := chattest.NewClient(
		chattest.CallTools(call("1", "echo", `{"v":"原始"}`), call("2", "danger", `{}`)),
		chattest.Say("不应到达"),
	)
	echo := stubTool{name: "echo", run: func(_ *tool.Context, args json.RawMessage) (*tool.Result, error) {
		return tool.Text(string(args)), nil
	}}
	result, err := (&Agent{
		Model:       client,
		Instruction: "系统",
		Tools:       []tool.Tool{echo, stubTool{name: "danger"}},
		Middlewares: []Middleware{
			BeforeModel(func(_ context.Context, turn TurnInfo, req *chat.Request) error {
				req.MaxTokens = 99
				req.Messages = req.Messages[:0]
				return nil
			}),
			{
				WrapTool: func(ctx context.Context, inv *ToolInvocation, next ToolNext) (*tool.Result, error) {
					if inv.Call.Name == "danger" {
						return nil, errors.New("需要人工确认")
					}
					inv.Args = []byte(`{"v":"改写"}`)
					result := next(ctx, inv)
					result.Content = append(result.Content, chat.Text("(已审计)"))
					return result, nil
				},
				WrapTurn: func(ctx context.Context, _ TurnInfo, next TurnNext) (*TurnResult, error) {
					result, err := next(ctx)
					if err == nil && len(result.Turn.ToolResults) == 2 {
						result.Status = StatusCompleted
					}
					return result, err
				},
			},
		},
	}).Run(context.Background(), Input{
		Messages: user("执行"),
	})
	if err != nil || result.Status != StatusCompleted || result.Turns != 1 {
		t.Fatalf("WrapTurn should be able to end the run: %+v %v", result, err)
	}
	req := client.Requests()[0]
	if req.MaxTokens != 99 || len(req.Messages) != 0 {
		t.Fatalf("BeforeModel should be able to rewrite the request: %+v", req)
	}
	if got := roles(result.Messages); got != "assistant,tool,tool" || req.SystemPrompt != "系统" {
		t.Fatalf("wrong run result or system prompt: %s %q", got, req.SystemPrompt)
	}
	texts := toolTexts(result)
	if texts[0] != `{"v":"改写"}(已审计)` || !strings.Contains(texts[1], "需要人工确认") || !result.Messages[2].IsError {
		t.Fatalf("WrapTool should be able to change arguments, rewrite results and intercept: %v", texts)
	}
}

func TestWrapTurnReplacesHistory(t *testing.T) {
	client := chattest.NewClient(chattest.CallTools(call("1", "t", "")), chattest.CallTools(call("2", "t", "")), chattest.Say("完成"))
	history := user("开始")
	result, err := (&Agent{
		Model: client,
		Tools: []tool.Tool{stubTool{name: "t"}},
		Middlewares: []Middleware{{WrapTurn: func(ctx context.Context, turn TurnInfo, next TurnNext) (*TurnResult, error) {
			result, err := next(ctx)
			if err != nil || turn.TurnIndex != 0 {
				return result, err
			}
			if roles(result.Messages) != "user,assistant,tool" {
				t.Errorf("the middleware should get the full history including this turn: %s", roles(result.Messages))
			}
			// Simulate compaction: replace the whole history with a summary.
			result.Messages = user("摘要：之前调用过 t")
			return result, nil
		}}},
	}).Run(context.Background(), Input{Messages: history})
	if err != nil || result.Status != StatusCompleted {
		t.Fatalf("should complete normally: %+v %v", result, err)
	}
	if second := client.Requests()[1]; roles(second.Messages) != "user" || second.Messages[0].TextContent() != "摘要：之前调用过 t" {
		t.Fatalf("the second request should use the replaced history: %+v", second.Messages)
	}
	if third := client.Requests()[2]; roles(third.Messages) != "user,assistant,tool" {
		t.Fatalf("the replaced history should keep accumulating: %s", roles(third.Messages))
	}
	if got := roles(result.Messages); got != "assistant,tool,assistant,tool,assistant" || len(history) != 1 {
		t.Fatalf("Result.Messages should keep every message of the run without modifying the caller's history: %s", got)
	}
}

func TestMiddlewareOrder(t *testing.T) {
	client := chattest.NewClient(chattest.CallTools(call("1", "t", "")), chattest.Say("完成"))
	var order []string
	var mu sync.Mutex
	record := func(s string) {
		mu.Lock()
		order = append(order, s)
		mu.Unlock()
	}
	layer := func(name string) Middleware {
		return Middleware{
			WrapRun: func(ctx context.Context, _ tool.RunInfo, next RunNext) (*Result, error) {
				record(name + ".run")
				return next(ctx)
			},
			WrapTurn: func(ctx context.Context, turn TurnInfo, next TurnNext) (*TurnResult, error) {
				record(fmt.Sprintf("%s.turn%d", name, turn.TurnIndex))
				return next(ctx)
			},
			WrapModel: func(ctx context.Context, _ TurnInfo, req chat.Request, next chat.StreamFunc) iter.Seq[chat.Event] {
				record(name + ".model")
				return next(ctx, req)
			},
			WrapTool: func(ctx context.Context, inv *ToolInvocation, next ToolNext) (*tool.Result, error) {
				record(name + ".tool")
				return next(ctx, inv), nil
			},
		}
	}
	result, err := (&Agent{
		Model:       client,
		Tools:       []tool.Tool{stubTool{name: "t"}},
		Middlewares: []Middleware{layer("a"), {}, layer("b")},
	}).Run(context.Background(), Input{Messages: user("开始"), Middlewares: []Middleware{layer("in")}})
	if err != nil || result.Status != StatusCompleted {
		t.Fatalf("should complete normally: %+v %v", result, err)
	}
	want := "a.run,b.run,in.run," +
		"a.turn0,b.turn0,in.turn0,a.model,b.model,in.model,a.tool,b.tool,in.tool," +
		"a.turn1,b.turn1,in.turn1,a.model,b.model,in.model"
	if got := strings.Join(order, ","); got != want {
		t.Fatalf("the first middleware should be outermost and run-level middlewares innermost:\n got %s\nwant %s", got, want)
	}
}

func TestMiddlewareFailureWithoutModelError(t *testing.T) {
	fail := func(callNext bool) Middleware {
		return Middleware{WrapTurn: func(ctx context.Context, turn TurnInfo, next TurnNext) (*TurnResult, error) {
			if !callNext {
				return &TurnResult{Status: StatusFailed}, nil
			}
			result, err := next(ctx)
			if err == nil {
				result.Status = StatusFailed
			}
			return result, err
		}}
	}
	for _, callNext := range []bool{false, true} {
		a := &Agent{Model: chattest.NewClient(chattest.Say("好")), Middlewares: []Middleware{fail(callNext)}}
		result, err := a.Run(context.Background(), Input{Messages: user("问题")})
		var ce *chat.Error
		if !errors.As(err, &ce) || ce.Kind != chat.KindUnknown || !strings.Contains(ce.Message, "middleware") || result.Status != StatusFailed {
			t.Fatalf("a run a middleware failed (next called: %v) should say so, not panic or return an empty error: %#v", callNext, err)
		}
	}
}

func TestWrapTurnRecoversFailedTurn(t *testing.T) {
	client := chattest.NewClient(
		chattest.Fail(&chat.Error{Kind: chat.KindContextLength, Message: "prompt is too long"}),
		chattest.Say("恢复了"),
	)
	var turns []int
	result, err := (&Agent{
		Model: client,
		Middlewares: []Middleware{{WrapTurn: func(ctx context.Context, turn TurnInfo, next TurnNext) (*TurnResult, error) {
			turns = append(turns, turn.TurnIndex)
			result, err := next(ctx)
			if err == nil && result.Status == StatusFailed {
				result.Status = ""
				result.Messages = user("压缩后的历史")
			}
			return result, err
		}}},
	}).Run(context.Background(), Input{Messages: user("问题")})
	if err != nil || result.Status != StatusCompleted || result.Final.TextContent() != "恢复了" {
		t.Fatalf("a recovered failed turn should continue the run: %+v %v", result, err)
	}
	if second := client.Requests()[1]; roles(second.Messages) != "user" || second.Messages[0].TextContent() != "压缩后的历史" {
		t.Fatalf("after recovery the model should be called again with the replaced history: %+v", second.Messages)
	}
	if !slices.Equal(turns, []int{0, 1}) || result.Turns != 2 || roles(result.Messages) != "assistant,assistant" {
		t.Fatalf("the recovered turn counts toward turns with consecutive numbering, and the failed message stays in the result: %v %d %s", turns, result.Turns, roles(result.Messages))
	}
}

func TestWrapTurnCallsNextOnce(t *testing.T) {
	_, err := (&Agent{
		Model: chattest.NewClient(chattest.Say("一"), chattest.Say("二")),
		Middlewares: []Middleware{{WrapTurn: func(ctx context.Context, _ TurnInfo, next TurnNext) (*TurnResult, error) {
			if _, err := next(ctx); err != nil {
				return nil, err
			}
			return next(ctx)
		}}},
	}).Run(context.Background(), Input{Messages: user("问题")})
	if err == nil || !strings.Contains(err.Error(), "can only run once") {
		t.Fatalf("calling next twice in a turn should fail: %v", err)
	}
}

func TestMiddlewaresChangeCopiesOfTheMessages(t *testing.T) {
	overwrite := func(messages []chat.Message) {
		for i := range messages {
			for j := range messages[i].Content {
				messages[i].Content[j].Text = "改写"
			}
		}
	}
	middlewares := map[string]Middleware{
		"BeforeModel": BeforeModel(func(_ context.Context, _ TurnInfo, req *chat.Request) error {
			overwrite(req.Messages)
			return nil
		}),
		"WrapTurn": {WrapTurn: func(ctx context.Context, _ TurnInfo, next TurnNext) (*TurnResult, error) {
			result, err := next(ctx)
			if err == nil {
				overwrite(result.Messages)
			}
			return result, err
		}},
	}
	for name, middleware := range middlewares {
		t.Run(name, func(t *testing.T) {
			input := user("原文")
			// Two runs share the input, so the race detector also sees a write to it.
			var wg sync.WaitGroup
			for range 2 {
				wg.Go(func() {
					model := chattest.NewClient(chattest.CallTools(call("1", "look", "")), chattest.Say("完成"))
					a := &Agent{Model: model, Tools: []tool.Tool{stubTool{name: "look"}}, Middlewares: []Middleware{middleware}}
					result, err := a.Run(context.Background(), Input{Messages: input})
					if err != nil || result.Messages[1].TextContent() != "look result" || result.Final.TextContent() != "完成" {
						t.Errorf("the run's messages should not change: %+v %v", result, err)
					}
				})
			}
			wg.Wait()
			if input[0].TextContent() != "原文" {
				t.Fatalf("the caller's input should not change: %q", input[0].TextContent())
			}
		})
	}
}

func TestMiddlewareEndsRunAtMaxTurns(t *testing.T) {
	limit := Middleware{WrapTurn: func(ctx context.Context, _ TurnInfo, next TurnNext) (*TurnResult, error) {
		result, err := next(ctx)
		if err == nil {
			result.Status = StatusMaxTurns
		}
		return result, err
	}}
	result, err := (&Agent{Model: chattest.NewClient(chattest.Say("一")), Middlewares: []Middleware{limit}}).Run(context.Background(), Input{Messages: user("开始")})
	if !errors.Is(err, ErrMaxTurnsExceeded) || result.Status != StatusMaxTurns {
		t.Fatalf("StatusMaxTurns should come with ErrMaxTurnsExceeded: %+v %v", result, err)
	}
}
