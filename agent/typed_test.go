package agent

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/coldcoder126/rein/chat"
	"github.com/coldcoder126/rein/chat/chattest"
	"github.com/coldcoder126/rein/tool"
)

type verdict struct {
	Label string `json:"label" jsonschema:"enum=good,enum=bad"`
	Score int    `json:"score"`
}

func TestRunJSON(t *testing.T) {
	client := chattest.NewClient(chattest.CallTools(call("1", "echo", "")), chattest.Say("```json\n{\"label\":\"good\",\"score\":4}\n```"))
	a := &Agent{Model: client, Tools: []tool.Tool{stubTool{name: "echo"}}}
	out, result, err := RunJSON[verdict](context.Background(), a, Text("评价一下"))
	if err != nil || out.Label != "good" || out.Score != 4 || result.Turns != 2 {
		t.Fatalf("should parse the structured result: %+v %+v %v", out, result, err)
	}
	reqs := client.Requests()
	if reqs[0].Output == nil || !strings.Contains(string(reqs[0].Output.Schema), `"enum":["good","bad"]`) || reqs[0].Messages[0].TextContent() != "评价一下" {
		t.Fatalf("should generate the schema from the type and send it with every request: %+v", reqs[0])
	}
	if a.Options.Output != nil {
		t.Fatal("should not modify the caller's Agent definition")
	}

	custom := &chat.OutputFormat{Name: "v", Schema: json.RawMessage(`{"type":"object"}`)}
	client = chattest.NewClient(chattest.Say(`{"label":"任意","score":1}`))
	out, _, err = RunJSON[verdict](context.Background(), &Agent{Model: client, Options: chat.Options{Output: custom}}, Text("x"))
	if err != nil || out.Label != "任意" || client.Requests()[0].Output != custom {
		t.Fatalf("an output format already set should be kept: %+v %v", out, err)
	}
}

func TestRunJSONRepairsInvalidOutputOnce(t *testing.T) {
	usage := func(text string) chattest.Script {
		return func(_ context.Context, b *chat.Builder) {
			b.SetUsage(chat.Usage{TotalTokens: 10})
			b.TextDelta(text)
			b.Done("")
		}
	}
	client := chattest.NewClient(usage(`{"label":"great","score":4}`), usage(`{"label":"good","score":4}`))
	starts := 0
	in := Text("评价一下")
	in.Emit = func(_ context.Context, event Event) error {
		if event.Type == EventAgentStart {
			starts++
		}
		return nil
	}
	out, result, err := RunJSON[verdict](context.Background(), &Agent{Model: client}, in)
	if err != nil || out.Label != "good" {
		t.Fatalf("should get a valid result after the repair: %+v %v", out, err)
	}
	second := client.Requests()[1].Messages
	if roles(second) != "user,assistant,user" || !strings.Contains(second[2].TextContent(), "does not match the schema") {
		t.Fatalf("the repair request should carry the original reply and the validation error: %+v", second)
	}
	if roles(result.Messages) != "assistant,user,assistant" || result.Turns != 2 || result.Usage.TotalTokens != 20 || starts != 2 {
		t.Fatalf("the result should merge both runs: roles=%s turns=%d usage=%+v starts=%d", roles(result.Messages), result.Turns, result.Usage, starts)
	}

	// Still invalid after the repair: invalid_output is returned and the result is still usable.
	client = chattest.NewClient(chattest.Say("不是 JSON"), chattest.Say("还不是"))
	_, result, err = RunJSON[verdict](context.Background(), &Agent{Model: client}, Text("x"))
	var ce *chat.Error
	if !errors.As(err, &ce) || ce.Kind != chat.KindInvalidOutput || len(client.Requests()) != 2 || result.Final.TextContent() != "还不是" {
		t.Fatalf("repair only once and return invalid_output if it still fails: %v %+v", err, result)
	}
}

func TestRunJSONReportsRunsWithoutResult(t *testing.T) {
	var ce *chat.Error
	client := chattest.NewClient(chattest.Fail(&chat.Error{Kind: chat.KindRateLimit, Message: "限流"}))
	_, result, err := RunJSON[verdict](context.Background(), &Agent{Model: client}, Text("x"))
	if !errors.As(err, &ce) || ce.Kind != chat.KindRateLimit || result.Status != StatusFailed || len(client.Requests()) != 1 {
		t.Fatalf("a model failure should return a classified error without a repair: %v %+v", err, result)
	}

	client = chattest.NewClient(func(_ context.Context, b *chat.Builder) {
		b.TextDelta(`{"label":"go`)
		b.Done(chat.StopReasonLength)
	})
	_, _, err = RunJSON[verdict](context.Background(), &Agent{Model: client}, Text("x"))
	if !errors.As(err, &ce) || ce.Kind != chat.KindInvalidOutput || len(client.Requests()) != 1 {
		t.Fatalf("truncated output should not be retried: %v", err)
	}

	client = chattest.NewClient(chattest.CallTools(call("1", "echo", "")))
	_, result, err = RunJSON[verdict](context.Background(), &Agent{Model: client, MaxTurns: 1, Tools: []tool.Tool{stubTool{name: "echo"}}}, Text("x"))
	if !errors.Is(err, ErrMaxTurnsExceeded) || result == nil {
		t.Fatalf("reaching max turns should return ErrMaxTurnsExceeded: %v", err)
	}

	in := Parts(chat.Text("看图"), chat.Media([]byte("%PDF-1.7")))
	if len(in.Messages) != 1 || in.Messages[0].Role != chat.RoleUser || len(in.Messages[0].Content) != 2 {
		t.Fatalf("Parts should build one user message with all content blocks: %+v", in.Messages)
	}
}
