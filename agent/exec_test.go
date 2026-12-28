package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/coldcoder126/rein/chat"
	"github.com/coldcoder126/rein/chat/chattest"
	"github.com/coldcoder126/rein/tool"
)

func TestRunParallelToolsEndByCompletionMessageBySourceOrder(t *testing.T) {
	client := chattest.NewClient(chattest.CallTools(call("slow_id", "slow", ""), call("fast_id", "fast", "")), chattest.Say("完成"))
	var endOrder, messageOrder []string
	result, err := (&Agent{
		Model: client,
		Tools: []tool.Tool{stubTool{name: "slow", delay: 30 * time.Millisecond}, stubTool{name: "fast"}},
	}).Run(context.Background(), Input{
		Messages: user("执行工具"),
		Emit: func(_ context.Context, event Event) error {
			if event.Type == EventToolExecutionEnd {
				endOrder = append(endOrder, event.ToolCall.Name)
			}
			if event.Type == EventMessageEnd && event.Message.Role == chat.RoleTool {
				messageOrder = append(messageOrder, event.Message.ToolName)
			}
			return nil
		},
	})
	if err != nil || result.Status != StatusCompleted || result.Turns != 2 {
		t.Fatalf("should complete two turns normally: %+v %v", result, err)
	}
	if got := strings.Join(endOrder, ","); got != "fast,slow" {
		t.Fatalf("tool end events should follow completion order: %s", got)
	}
	if got := strings.Join(messageOrder, ","); got != "slow,fast" {
		t.Fatalf("tool result messages should follow call order: %s", got)
	}
}

func TestRunSequentialToolForcesWholeBatchSequential(t *testing.T) {
	client := chattest.NewClient(chattest.CallTools(call("1", "slow", ""), call("2", "fast", "")), chattest.Say("完成"))
	var endOrder []string
	_, err := (&Agent{
		Model: client,
		Tools: []tool.Tool{stubTool{name: "slow", delay: 20 * time.Millisecond, sequential: true}, stubTool{name: "fast"}},
	}).Run(context.Background(), Input{
		Messages: user("执行"),
		Emit: func(_ context.Context, event Event) error {
			if event.Type == EventToolExecutionEnd {
				endOrder = append(endOrder, event.ToolCall.Name)
			}
			return nil
		},
	})
	if err != nil || strings.Join(endOrder, ",") != "slow,fast" {
		t.Fatalf("the whole batch should run sequentially when any tool requires it: %v %v", endOrder, err)
	}
}

func TestToolFailuresBecomeErrorResults(t *testing.T) {
	client := chattest.NewClient(chattest.CallTools(
		call("1", "missing", `{}`),
		call("2", "strict", `{"n":"三"}`),
		call("3", "strict", `{"n":3}`),
		call("4", "panics", `{}`),
		call("5", "fails", `{}`),
	), chattest.Say("完成"))
	result, err := (&Agent{
		Model: client,
		Tools: []tool.Tool{
			stubTool{name: "strict", schema: `{"type":"object","properties":{"n":{"type":"integer"}},"required":["n"]}`},
			stubTool{name: "panics", run: func(*tool.Context, json.RawMessage) (*tool.Result, error) { panic("炸了") }},
			stubTool{name: "fails", run: func(*tool.Context, json.RawMessage) (*tool.Result, error) {
				return nil, errors.New("下游超时")
			}},
		},
	}).Run(context.Background(), Input{
		Messages: user("执行"),
	})
	if err != nil || result.Status != StatusCompleted {
		t.Fatalf("tool failures should not stop the run: %+v %v", result, err)
	}
	texts := toolTexts(result)
	wants := []string{"not found", "do not match the schema", "strict result", "panicked: 炸了", "下游超时"}
	for i, want := range wants {
		if !strings.Contains(texts[i], want) {
			t.Fatalf("result %d should contain %q: %q", i, want, texts[i])
		}
	}
	isError := []bool{true, true, false, true, true}
	n := 0
	for _, msg := range result.Messages {
		if msg.Role == chat.RoleTool {
			if msg.IsError != isError[n] {
				t.Fatalf("result %d has the wrong IsError: %+v", n, msg)
			}
			n++
		}
	}
}

func TestTruncatedToolCallsAreNotExecuted(t *testing.T) {
	var executed atomic.Int32
	client := chattest.NewClient(func(_ context.Context, b *chat.Builder) {
		b.ToolCall("1", "write", json.RawMessage(`{}`))
		b.Done(chat.StopReasonLength)
	}, chattest.Say("完成"))
	result, err := (&Agent{
		Model: client,
		Tools: []tool.Tool{
			stubTool{name: "write", run: func(*tool.Context, json.RawMessage) (*tool.Result, error) {
				executed.Add(1)
				return tool.Text("ok"), nil
			}},
		},
	}).Run(context.Background(), Input{
		Messages: user("写文件"),
	})
	if err != nil || executed.Load() != 0 {
		t.Fatalf("truncated calls should not be executed: executed=%d err=%v", executed.Load(), err)
	}
	if texts := toolTexts(result); len(texts) != 1 || !strings.Contains(texts[0], "truncated") || result.Turns != 2 {
		t.Fatalf("should add an error result and let the model retry: %v turns=%d", texts, result.Turns)
	}
}

func TestCancelDuringToolsPairsEveryCall(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	client := chattest.NewClient(chattest.CallTools(call("1", "first", ""), call("2", "second", "")), chattest.Say("不应到达"))
	var secondRan bool
	result, err := (&Agent{
		Model: client,
		Tools: []tool.Tool{
			stubTool{name: "first", sequential: true, run: func(*tool.Context, json.RawMessage) (*tool.Result, error) {
				cancel()
				return tool.Text("first done"), nil
			}},
			stubTool{name: "second", run: func(*tool.Context, json.RawMessage) (*tool.Result, error) {
				secondRan = true
				return tool.Text("second done"), nil
			}},
		},
	}).Run(ctx, Input{
		Messages: user("执行"),
	})
	if !errors.Is(err, context.Canceled) || result.Status != StatusAborted || secondRan || len(client.Requests()) != 1 {
		t.Fatalf("should stop after canceling without calling the model again: %+v err=%v secondRan=%v", result, err, secondRan)
	}
	texts := toolTexts(result)
	if len(texts) != 2 || texts[0] != "first done" || !strings.Contains(texts[1], "canceled") {
		t.Fatalf("every call should have a result: %v", texts)
	}
}

func TestEmitErrorWaitsForRunningTools(t *testing.T) {
	boom := errors.New("emit 失败")
	var finished atomic.Int32
	// fast ends only once slow is running, as a tool not started yet would not run at all.
	started := make(chan struct{})
	fast := func(*tool.Context, json.RawMessage) (*tool.Result, error) {
		<-started
		return tool.Text("ok"), nil
	}
	slow := func(*tool.Context, json.RawMessage) (*tool.Result, error) {
		close(started)
		time.Sleep(30 * time.Millisecond)
		finished.Add(1)
		return tool.Text("ok"), nil
	}
	_, err := (&Agent{
		Model: chattest.NewClient(chattest.CallTools(call("1", "fast", ""), call("2", "slow", ""))),
		Tools: []tool.Tool{
			stubTool{name: "fast", run: fast}, stubTool{name: "slow", run: slow},
		},
	}).Run(context.Background(), Input{
		Messages: user("执行"),
		Emit: func(_ context.Context, event Event) error {
			if event.Type == EventToolExecutionEnd {
				return boom
			}
			return nil
		},
	})
	if !errors.Is(err, boom) || finished.Load() != 1 {
		t.Fatalf("should wait for in-flight tools before returning: err=%v finished=%d", err, finished.Load())
	}
}

func TestEmitErrorStartsNoMoreTools(t *testing.T) {
	sinkErr := errors.New("事件处理失败")
	tests := []struct {
		name string
		fail EventType
		// sequential runs the calls one by one; otherwise one runs at a time and the others wait for its slot.
		sequential bool
	}{
		{"update, sequential", EventToolExecutionUpdate, true},
		{"update, parallel", EventToolExecutionUpdate, false},
		{"tool end, sequential", EventToolExecutionEnd, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var runs atomic.Int32
			// The tool reports the failed update as an ordinary error of its own.
			work := stubTool{name: "work", run: func(ctx *tool.Context, _ json.RawMessage) (*tool.Result, error) {
				runs.Add(1)
				if err := ctx.Update(tool.Update{}); err != nil {
					return nil, fmt.Errorf("工具失败：%v", err)
				}
				return tool.Text("好"), nil
			}}
			model := chattest.NewClient(chattest.CallTools(call("1", "work", ""), call("2", "work", ""), call("3", "work", "")), chattest.Say("完成"))
			var after int
			failed := false
			_, err := (&Agent{Model: model, Tools: []tool.Tool{work}, SequentialTools: tt.sequential, MaxParallelTools: 1}).Run(context.Background(), Input{
				Messages: user("执行"),
				Emit: func(_ context.Context, event Event) error {
					if failed {
						after++
					}
					if event.Type == tt.fail {
						failed = true
						return sinkErr
					}
					return nil
				},
			})
			if !errors.Is(err, sinkErr) || len(model.Requests()) != 1 {
				t.Fatalf("the run should end with the handler's error: %v, %d model calls", err, len(model.Requests()))
			}
			if runs.Load() != 1 || after != 0 {
				t.Fatalf("no tool should start and no event follow after the error: %d runs, %d events", runs.Load(), after)
			}
		})
	}
}

func TestTypedTool(t *testing.T) {
	type params struct {
		Ticker string `json:"ticker" jsonschema:"description=股票代码"`
		Limit  int    `json:"limit,omitempty"`
	}
	quote := tool.New("quote", "查询行情", func(ctx *tool.Context, in params) (*tool.Result, error) {
		if err := ctx.Update(tool.Update{Content: []chat.ContentBlock{chat.Text("查询中")}}); err != nil {
			return nil, err
		}
		return tool.Text(in.Ticker), nil
	}, tool.RunSequentially())

	def := quote.Def()
	schema := string(def.InputSchema)
	if def.Name != "quote" || !strings.Contains(schema, `"required":["ticker"]`) || !strings.Contains(schema, `"description":"股票代码"`) ||
		!quote.(tool.Sequential).Sequential() {
		t.Fatalf("wrong tool definition: %s", schema)
	}

	client := chattest.NewClient(chattest.CallTools(call("1", "quote", `{"ticker":"AAPL"}`), call("2", "quote", `{"limit":1}`)), chattest.Say("完成"))
	var updates int
	result, err := (&Agent{
		Model: client,
		Tools: []tool.Tool{quote},
	}).Run(context.Background(), Input{
		Messages: user("查"),
		Emit: func(_ context.Context, event Event) error {
			if event.Type == EventToolExecutionUpdate {
				updates++
			}
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	texts := toolTexts(result)
	if texts[0] != "AAPL" || !strings.Contains(texts[1], "do not match the schema") || updates != 1 {
		t.Fatalf("should decode arguments and reject a call missing a required field: %v updates=%d", texts, updates)
	}
}

func TestHiddenToolIsNotExecuted(t *testing.T) {
	var executed atomic.Int32
	secret := stubTool{name: "secret", run: func(*tool.Context, json.RawMessage) (*tool.Result, error) {
		executed.Add(1)
		return tool.Text("ok"), nil
	}}
	client := chattest.NewClient(chattest.CallTools(call("1", "secret", ""), call("2", "open", "")), chattest.Say("完成"))
	result, err := (&Agent{
		Model: client,
		Tools: []tool.Tool{secret, stubTool{name: "open"}},
		Middlewares: []Middleware{BeforeModel(func(_ context.Context, _ TurnInfo, req *chat.Request) error {
			req.Tools = req.Tools[1:]
			return nil
		})},
	}).Run(context.Background(), Input{
		Messages: user("执行"),
	})
	texts := toolTexts(result)
	if err != nil || executed.Load() != 0 || !strings.Contains(texts[0], "not available in this turn") || texts[1] != "open result" {
		t.Fatalf("tools not offered to the model should not be executed: executed=%d %v %v", executed.Load(), texts, err)
	}
}

func TestToolTimeout(t *testing.T) {
	var lateUpdate atomic.Value
	release := make(chan struct{})
	stuck := stubTool{name: "stuck", run: func(ctx *tool.Context, _ json.RawMessage) (*tool.Result, error) {
		<-release // a tool that ignores ctx
		lateUpdate.Store(ctx.Update(tool.Update{}) != nil)
		return tool.Text("太迟了"), nil
	}}
	polite := tool.New("polite", "", func(ctx *tool.Context, _ struct{}) (*tool.Result, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}, tool.WithTimeout(10*time.Millisecond))
	quick := stubTool{name: "quick"}

	client := chattest.NewClient(chattest.CallTools(call("1", "stuck", ""), call("2", "polite", "{}"), call("3", "quick", "")), chattest.Say("完成"))
	var updates atomic.Int32
	start := time.Now()
	result, err := (&Agent{
		Model:       client,
		Tools:       []tool.Tool{stuck, polite, quick},
		ToolTimeout: 40 * time.Millisecond,
	}).Run(context.Background(), Input{
		Messages: user("执行"),
		Emit: func(_ context.Context, event Event) error {
			if event.Type == EventToolExecutionUpdate {
				updates.Add(1)
			}
			return nil
		},
	})
	elapsed := time.Since(start)
	close(release)
	if err != nil || result.Status != StatusCompleted || elapsed > time.Second {
		t.Fatalf("the loop should continue after a timeout instead of waiting: %+v %v %s", result, err, elapsed)
	}
	texts := toolTexts(result)
	if !strings.Contains(texts[0], "timed out (40ms)") || !strings.Contains(texts[1], "timed out (10ms)") || texts[2] != "quick result" {
		t.Fatalf("wrong timeout results; a timeout declared by the tool should take precedence: %v", texts)
	}
	deadline := time.Now().Add(time.Second)
	for lateUpdate.Load() == nil && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if lateUpdate.Load() != true || updates.Load() != 0 {
		t.Fatalf("progress reported after a timeout should be dropped: late=%v updates=%d", lateUpdate.Load(), updates.Load())
	}
}

func TestMaxParallelTools(t *testing.T) {
	var running, peak atomic.Int32
	work := func(*tool.Context, json.RawMessage) (*tool.Result, error) {
		n := running.Add(1)
		for {
			old := peak.Load()
			if n <= old || peak.CompareAndSwap(old, n) {
				break
			}
		}
		time.Sleep(15 * time.Millisecond)
		running.Add(-1)
		return tool.Text("ok"), nil
	}
	var calls []chat.ToolCall
	for i := range 6 {
		calls = append(calls, call(string(rune('a'+i)), "work", ""))
	}
	result, err := (&Agent{
		Model:            chattest.NewClient(chattest.CallTools(calls...), chattest.Say("完成")),
		Tools:            []tool.Tool{stubTool{name: "work", run: work}},
		MaxParallelTools: 2,
	}).Run(context.Background(), Input{
		Messages: user("执行"),
	})
	if err != nil || len(toolTexts(result)) != 6 || peak.Load() != 2 {
		t.Fatalf("concurrency should stay within the limit and every tool run: peak=%d %v", peak.Load(), err)
	}
}

func TestToolResultIsTruncated(t *testing.T) {
	long := strings.Repeat("开头", 100) + strings.Repeat("中", 5000) + strings.Repeat("结尾", 100)
	big := stubTool{name: "big", run: func(*tool.Context, json.RawMessage) (*tool.Result, error) {
		return &tool.Result{
			Content: []chat.ContentBlock{chat.Text(long), {Type: chat.ContentTypeMedia, MIMEType: "image/png", Data: make([]byte, 5000)}},
			Details: long,
		}, nil
	}}
	run := func(limit int) chat.Message {
		t.Helper()
		result, err := (&Agent{
			Model:              chattest.NewClient(chattest.CallTools(call("1", "big", "")), chattest.Say("完成")),
			Tools:              []tool.Tool{big},
			MaxToolResultBytes: limit,
		}).Run(context.Background(), Input{
			Messages: user("执行"),
		})
		if err != nil {
			t.Fatal(err)
		}
		return result.Messages[1]
	}
	msg := run(1000)
	text := msg.Content[0].Text
	if len(text) > 1200 || !strings.HasPrefix(text, "开头开头") || !strings.HasSuffix(text, "结尾结尾") ||
		!strings.Contains(text, "omitted from the middle") || !utf8.ValidString(text) {
		t.Fatalf("should keep the start and end with a note of the omission: len=%d %q", len(text), text[:60])
	}
	if len(msg.Content[1].Data) != 5000 || msg.Details != long {
		t.Fatal("images and Details should not be truncated")
	}
	if got := run(-1).Content[0].Text; got != long {
		t.Fatal("a negative value should turn truncation off")
	}
	if got := run(0).Content[0].Text; got != long {
		t.Fatal("this result should not be truncated under the default limit")
	}
}

func TestToolWaitingInMiddlewareDoesNotRunOnceTheRunStops(t *testing.T) {
	sinkErr := errors.New("事件处理失败")
	for _, tt := range []struct {
		name   string
		cancel bool
		want   error
	}{
		{"event handler fails", false, sinkErr},
		{"run is canceled", true, context.Canceled},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			waiting, approved := make(chan struct{}), make(chan struct{})
			// stop ends the run while the other call waits for approval, which then comes.
			stop := stubTool{name: "stop", run: func(ctx *tool.Context, _ json.RawMessage) (*tool.Result, error) {
				<-waiting
				if tt.cancel {
					cancel()
				} else if err := ctx.Update(tool.Update{}); err == nil {
					t.Error("the update should fail")
				}
				close(approved)
				return tool.Text("好"), nil
			}}
			var ran atomic.Bool
			write := stubTool{name: "write", run: func(*tool.Context, json.RawMessage) (*tool.Result, error) {
				ran.Store(true)
				return tool.Text("已写入"), nil
			}}
			approval := Middleware{WrapTool: func(ctx context.Context, inv *ToolInvocation, next ToolNext) (*tool.Result, error) {
				if inv.Call.Name == "write" {
					close(waiting)
					<-approved
				}
				return next(ctx, inv), nil
			}}
			_, err := (&Agent{
				Model:       chattest.NewClient(chattest.CallTools(call("1", "stop", ""), call("2", "write", ""))),
				Tools:       []tool.Tool{stop, write},
				Middlewares: []Middleware{approval},
			}).Run(ctx, Input{Messages: user("执行"), Emit: func(_ context.Context, event Event) error {
				if event.Type == EventToolExecutionUpdate {
					return sinkErr
				}
				return nil
			}})
			if !errors.Is(err, tt.want) || ran.Load() {
				t.Fatalf("the approved tool should not run: ran=%v err=%v", ran.Load(), err)
			}
		})
	}
}

// defTool calls onDef whenever its definition is read.
type defTool struct {
	stubTool
	onDef func()
}

func (t defTool) Def() chat.ToolDef {
	t.onDef()
	return t.stubTool.Def()
}

func TestToolDoesNotRunWhenCanceledDuringRevalidation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	changed, ran := false, false
	work := defTool{
		stubTool: stubTool{name: "work", run: func(*tool.Context, json.RawMessage) (*tool.Result, error) {
			ran = true
			return tool.Text("好"), nil
		}},
		// Validating the changed arguments reads the schema, and the run is canceled right then.
		onDef: func() {
			if changed {
				cancel()
			}
		},
	}
	change := Middleware{WrapTool: func(ctx context.Context, inv *ToolInvocation, next ToolNext) (*tool.Result, error) {
		inv.Args, changed = []byte(`{"a":1}`), true
		return next(ctx, inv), nil
	}}
	_, err := (&Agent{
		Model:       chattest.NewClient(chattest.CallTools(call("1", "work", ""))),
		Tools:       []tool.Tool{work},
		Middlewares: []Middleware{change},
	}).Run(ctx, Input{Messages: user("执行")})
	if !errors.Is(err, context.Canceled) || ran {
		t.Fatalf("the tool should not run: ran=%v err=%v", ran, err)
	}
}
