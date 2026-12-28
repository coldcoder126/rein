package runner

import (
	"context"

	"github.com/coldcoder126/rein/agent"
	"github.com/coldcoder126/rein/chat"
	"github.com/coldcoder126/rein/tool"
)

// subAgentExecutor is the Runner's implementation of agent.SubAgentExecutor: sub-tasks are registered in the task table, and the task ID is the child session ID.
type subAgentExecutor struct{ r *Runner }

func (e subAgentExecutor) Start(ctx context.Context, in agent.SubAgentInput) (tool.Task, error) {
	r := e.r
	child, err := New(Config{
		Agent:             in.Agent,
		Store:             r.store,
		Converter:         r.converter,
		Compactor:         r.compactor,
		DisableCompaction: r.compactor == nil,
		Middlewares:       r.middlewares,
	})
	if err != nil {
		return tool.Task{}, err
	}
	details := agent.SubAgentDetails{Agent: in.Agent.Name, Task: in.Task}
	snapshot := tool.Task{ID: newID("session"), Type: agent.SubAgentTaskType, SessionID: in.Parent.SessionID,
		Description: in.Description, Details: details}
	return r.startTask(ctx, snapshot, func(ctx context.Context, report func(tool.TaskUpdate)) (tool.TaskResult, error) {
		return runSubAgent(ctx, child, snapshot.ID, in, details, report)
	})
}

// runSubAgent runs a sub-task on its child session. A sub-task is just an ordinary run on a Runner sharing the store,
// so storing, replay and compaction work as in the main session; the child session records its parent. Every event is reported as progress.
func runSubAgent(ctx context.Context, child *Runner, sessionID string, in agent.SubAgentInput, details agent.SubAgentDetails, report func(tool.TaskUpdate)) (tool.TaskResult, error) {
	asChild := func(o *runOptions) { o.parent = &in.Parent }
	run, err := child.Start(ctx, sessionID, Text(in.Task), asChild)
	if err != nil {
		return tool.TaskResult{Details: details}, err
	}
	// The run does not follow ctx on its own: stopping the task aborts it, and the events are still read to the end.
	defer context.AfterFunc(ctx, func() { run.Abort() })()
	ctx = context.WithoutCancel(ctx)
	for event := range run.Events(ctx) {
		if ae := event.AgentEvent; ae != nil {
			switch ae.Type {
			case agent.EventTurnStart:
				details.Turns++
			case agent.EventToolExecutionStart:
				details.LastTool = ae.ToolCall.Name
			case agent.EventMessageEnd:
				if ae.Message != nil && ae.Message.Role == chat.RoleAssistant {
					details.Usage = details.Usage.Add(ae.Message.Usage)
				}
			}
		}
		report(tool.TaskUpdate{Details: details, Event: event})
	}
	result, runErr := run.Wait(ctx)
	// The sub-task's final reply is its result; when it did not complete normally, it is the last output before the interruption.
	var out tool.TaskResult
	if result != nil {
		details.Usage = result.Usage
		if result.Final != nil {
			out.Text = result.Final.Text()
		}
	}
	out.Details = details
	return out, runErr
}
