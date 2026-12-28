package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/coldcoder126/rein/chat"
	"github.com/coldcoder126/rein/chat/chattest"
	"github.com/coldcoder126/rein/tool"
)

// fakeExecutor records the start requests the sub-agent tool hands to the executor. Start runs the sub-agent synchronously so the requests it sees can be checked.
type fakeExecutor struct {
	mu     sync.Mutex
	starts []SubAgentInput
	depths []int
}

func (e *fakeExecutor) Start(ctx context.Context, in SubAgentInput) (tool.Task, error) {
	depth, _ := ctx.Value(depthKey{}).(int)
	e.mu.Lock()
	e.starts = append(e.starts, in)
	e.depths = append(e.depths, depth)
	id := fmt.Sprintf("child-%d", len(e.starts))
	e.mu.Unlock()
	if _, err := in.Agent.Run(ctx, Input{RunInfo: tool.RunInfo{SessionID: id}, Messages: user(in.Task)}); err != nil {
		return tool.Task{}, err
	}
	return tool.Task{ID: id, Type: SubAgentTaskType, SessionID: in.Parent.SessionID, Description: in.Description,
		Status: tool.TaskRunning, Details: SubAgentDetails{Agent: in.Agent.Name, Task: in.Task}}, nil
}

// nopTaskManager only signals that the runtime supports background tasks.
type nopTaskManager struct{}

func (nopTaskManager) Start(context.Context, tool.TaskSpec) (tool.Task, error) {
	return tool.Task{}, nil
}
func (nopTaskManager) List(context.Context) []tool.Task { return nil }
func (nopTaskManager) Get(context.Context, string) (tool.Task, error) {
	return tool.Task{}, tool.ErrTaskNotFound
}
func (nopTaskManager) Stop(context.Context, string) (tool.Task, error) {
	return tool.Task{}, tool.ErrTaskNotFound
}

func TestToolsNeedingTasksAreHiddenWithoutTasks(t *testing.T) {
	for _, withManager := range []bool{false, true} {
		client := chattest.NewClient(chattest.Say("好的"))
		main := &Agent{Model: client, Tools: []tool.Tool{SubAgentTool(SubAgentConfig{})}}
		ctx := WithSubAgentExecutor(context.Background(), &fakeExecutor{})
		if withManager {
			ctx = tool.WithTaskManager(ctx, nopTaskManager{})
		}
		if _, err := main.Run(ctx, Text("开始")); err != nil {
			t.Fatal(err)
		}
		if tools := client.Requests()[0].Tools; (len(tools) == 1) != withManager {
			t.Fatalf("tools that need background tasks should only be offered with a TaskManager (withManager=%v): %+v", withManager, tools)
		}
	}
}

func TestSubAgentTool(t *testing.T) {
	subClient := chattest.NewClient(chattest.Say("营收结论"))
	// A sub-agent tool attached to a specialized sub-agent should have no effect: sub-agents cannot spawn sub-agents.
	researcher := &Agent{Name: "researcher", Description: "负责查资料", Instruction: "你是研究员", Model: subClient,
		Tools: []tool.Tool{SubAgentTool(SubAgentConfig{})}}

	// The main Agent and the general sub-agent share one model and take scripts in call order; the fake executor runs the sub-agent to completion inside Start.
	client := chattest.NewClient(
		chattest.CallTools(call("1", SubAgentToolName, `{"task":"查营收","description":"查营收数据","agent":"researcher"}`)),
		chattest.CallTools(call("2", SubAgentToolName, `{"task":"任务一\n细节"}`)),
		chattest.CallTools(call("g1", "echo", ""), call("g2", "send_email", "")),
		chattest.Say("结论一"),
		chattest.CallTools(call("3", SubAgentToolName, `{"task":"  "}`)),
		chattest.Say("完成"),
	)
	var agentTurns, runTurns atomic.Int32
	var wrapped []string
	var mu sync.Mutex
	main := &Agent{
		Instruction: "你是协调者",
		Model:       client,
		Options:     chat.Options{Output: &chat.OutputFormat{Schema: json.RawMessage(`{"type":"object"}`)}},
		Tools: []tool.Tool{stubTool{name: "echo"}, stubTool{name: "send_email"},
			SubAgentTool(SubAgentConfig{Agents: []*Agent{researcher}, ExcludeTools: []string{"send_email"}})},
		Middlewares: []Middleware{{
			WrapTurn: func(ctx context.Context, _ TurnInfo, next TurnNext) (*TurnResult, error) {
				agentTurns.Add(1)
				return next(ctx)
			},
			WrapTool: func(ctx context.Context, inv *ToolInvocation, next ToolNext) (*tool.Result, error) {
				mu.Lock()
				wrapped = append(wrapped, fmt.Sprintf("%s@%d", inv.Call.Name, inv.Depth))
				mu.Unlock()
				return next(ctx, inv), nil
			},
		}},
	}
	exec := &fakeExecutor{}
	ctx := tool.WithTaskManager(WithSubAgentExecutor(context.Background(), exec), nopTaskManager{})
	result, err := main.Run(ctx, Input{RunInfo: tool.RunInfo{SessionID: "s1"}, Messages: user("开始"),
		Middlewares: []Middleware{{WrapTurn: func(ctx context.Context, _ TurnInfo, next TurnNext) (*TurnResult, error) {
			runTurns.Add(1)
			return next(ctx)
		}}},
	})
	if err != nil || result.Status != StatusCompleted {
		t.Fatalf("should complete normally: %+v %v", result, err)
	}

	reqs := client.Requests()
	def := reqs[0].Tools[2]
	if len(reqs[0].Tools) != 3 || def.Name != SubAgentToolName || !strings.Contains(def.Description, "researcher: 负责查资料") {
		t.Fatalf("the main Agent should have the sub-agent tool, with specialized sub-agents listed in its description: %+v", reqs[0].Tools)
	}
	subReq := subClient.Requests()[0]
	if subReq.SystemPrompt != "你是研究员\n\n"+subAgentNotes || roles(subReq.Messages) != "user" || subReq.Messages[0].TextContent() != "查营收" || len(subReq.Tools) != 0 {
		t.Fatalf("a specialized sub-agent should start cold, seeing only the task, without the sub-agent tool: %+v", subReq)
	}
	general := reqs[2]
	if general.SystemPrompt != defaultSubAgentInstruction+"\n\n"+subAgentNotes || general.Messages[0].TextContent() != "任务一\n细节" {
		t.Fatalf("the general sub-agent should use its own instruction plus the notes, seeing only the task: %+v", general)
	}
	if reqs[0].Options.Output == nil || general.Options.Output != nil {
		t.Fatalf("the general sub-agent should not inherit the main Agent's output format: %+v %+v", reqs[0].Options.Output, general.Options.Output)
	}
	if len(general.Tools) != 1 || general.Tools[0].Name != "echo" {
		t.Fatalf("the general sub-agent should inherit tools, except excluded ones and the sub-agent tool: %+v", general.Tools)
	}
	if msgs := reqs[3].Messages; !strings.Contains(msgs[len(msgs)-1].TextContent(), "not available in this turn") {
		t.Fatalf("excluded tools should not be executed even if called: %+v", msgs[len(msgs)-1])
	}
	if len(exec.starts) != 2 || exec.starts[0].Parent.SessionID != "s1" || exec.depths[0] != 1 || exec.depths[1] != 1 {
		t.Fatalf("Start should receive the caller's run info, with depth 1 in ctx: %+v %v", exec.starts, exec.depths)
	}
	if exec.starts[0].Description != "查营收数据" || exec.starts[1].Description != "任务一" {
		t.Fatalf("without a description the first line of the task is used: %q %q", exec.starts[0].Description, exec.starts[1].Description)
	}

	texts := toolTexts(result)
	if !strings.Contains(texts[0], "task id: child-1") || !strings.Contains(texts[1], "task id: child-2") || !strings.Contains(texts[2], "task must not be empty") {
		t.Fatalf("should return the sub-task ID immediately and fail on an empty task: %v", texts)
	}
	if task, ok := result.Messages[1].Details.(tool.Task); !ok || task.ID != "child-1" || task.Details.(SubAgentDetails).Agent != "researcher" {
		t.Fatalf("the tool result should carry the sub-task snapshot: %+v", result.Messages[1].Details)
	}
	// The main run has 4 turns. The main Agent's middlewares and the run-level middlewares only apply to the main run; the general sub-agent does not inherit them.
	if agentTurns.Load() != 4 || runTurns.Load() != 4 || slices.ContainsFunc(wrapped, func(w string) bool { return strings.HasSuffix(w, "@1") }) {
		t.Fatalf("the general sub-agent should not inherit the main Agent's middlewares: agentTurns=%d runTurns=%d wrapped=%v", agentTurns.Load(), runTurns.Load(), wrapped)
	}
}

func TestSubAgentExcludeToolsMustExist(t *testing.T) {
	client := chattest.NewClient(chattest.CallTools(call("1", SubAgentToolName, `{"task":"做事"}`)), chattest.Say("完成"))
	exec := &fakeExecutor{}
	ctx := tool.WithTaskManager(WithSubAgentExecutor(context.Background(), exec), nopTaskManager{})
	result, err := (&Agent{
		Model: client,
		Tools: []tool.Tool{stubTool{name: "send_email"}, SubAgentTool(SubAgentConfig{ExcludeTools: []string{"send_mail"}})},
	}).Run(ctx, Input{Messages: user("开始")})
	if err != nil || len(exec.starts) != 0 || !strings.Contains(toolTexts(result)[0], `"send_mail" in SubAgentConfig.ExcludeTools is not a tool`) {
		t.Fatalf("a misspelled excluded name should keep the sub-task from starting: %v %v %d", toolTexts(result), err, len(exec.starts))
	}
}
