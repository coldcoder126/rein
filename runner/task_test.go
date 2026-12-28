package runner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coldcoder126/rein/agent"
	"github.com/coldcoder126/rein/chat"
	"github.com/coldcoder126/rein/chat/chattest"
	"github.com/coldcoder126/rein/session"
	"github.com/coldcoder126/rein/tool"
	"github.com/coldcoder126/rein/tool/shell"
	tasktool "github.com/coldcoder126/rein/tool/task"
)

// taskRecorder collects background task callbacks.
type taskRecorder struct {
	mu       sync.Mutex
	calls    []string
	output   string
	finished chan finishedTask
}

type finishedTask struct {
	task     tool.Task
	delivery TaskResultDelivery
}

func newTaskRecorder() *taskRecorder {
	return &taskRecorder{finished: make(chan finishedTask, 4)}
}

func (rec *taskRecorder) install(c *Config) {
	c.OnTaskStarted = func(context.Context, tool.Task) { rec.add("started") }
	c.OnTaskProgressed = func(_ context.Context, _ tool.Task, u tool.TaskUpdate) {
		rec.add("progressed")
		rec.mu.Lock()
		rec.output += u.Output
		rec.mu.Unlock()
	}
	c.OnTaskFinished = func(_ context.Context, task tool.Task, delivery TaskResultDelivery) {
		rec.add("finished")
		rec.finished <- finishedTask{task, delivery}
	}
}

func (rec *taskRecorder) add(call string) {
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if n := len(rec.calls); n > 0 && rec.calls[n-1] == call {
		return
	}
	rec.calls = append(rec.calls, call)
}

func (rec *taskRecorder) order() string {
	rec.mu.Lock()
	defer rec.mu.Unlock()
	return strings.Join(rec.calls, ",")
}

func (rec *taskRecorder) wait(t *testing.T) finishedTask {
	t.Helper()
	select {
	case f := <-rec.finished:
		return f
	case <-time.After(5 * time.Second):
		t.Fatal("the task did not end")
		return finishedTask{}
	}
}

func subAgentCall(id, args string) chat.ToolCall {
	return chat.ToolCall{ID: id, Name: agent.SubAgentToolName, Arguments: []byte(args)}
}

// newSubAgentRunner creates a Runner whose main Agent can hand tasks to the specialized sub-agent worker and manage them with the task tool.
// worker also has the sub-agent and task tools attached, to confirm that sub-agents cannot spawn background tasks.
func newSubAgentRunner(t *testing.T, mainClient, workerClient chat.Client, rec *taskRecorder) (*Runner, *session.MemoryStore) {
	worker := &agent.Agent{Name: "worker", Description: "执行任务", Model: workerClient,
		Tools: []tool.Tool{lookupTool(), agent.SubAgentTool(agent.SubAgentConfig{}), tasktool.Tool()}}
	return newRunner(t, mainClient, func(c *Config) {
		c.Agent.Tools = append(c.Agent.Tools, agent.SubAgentTool(agent.SubAgentConfig{Agents: []*agent.Agent{worker}}), tasktool.Tool())
		rec.install(c)
	})
}

func TestSubAgentRunsInBackground(t *testing.T) {
	mainClient := newClient(
		chattest.CallTools(subAgentCall("c1", `{"agent":"worker","task":"查一下工具结果","description":"查工具"}`)),
		chattest.Say("已经开始了"),
		chattest.Say("结果是工具结果"),
	)
	workerClient := newGatedClient(chattest.CallTools(chat.ToolCall{ID: "w1", Name: "lookup"}), chattest.Say("子任务的结论"))
	rec := newTaskRecorder()
	r, store := newSubAgentRunner(t, mainClient, workerClient, rec)

	// The tool returns immediately: when the main run ends, the sub-task is still stuck in its first model call.
	result, err := runSync(r, bg, "parent", Text("开始"))
	if err != nil || result.Final.Text() != "已经开始了" {
		t.Fatalf("the main run should not wait for the sub-task: %+v %v", result, err)
	}
	running := r.ListTasks("parent")
	if len(running) != 1 || running[0].Status != tool.TaskRunning || running[0].Type != agent.SubAgentTaskType ||
		running[0].Description != "查工具" || running[0].Details.(agent.SubAgentDetails).Agent != "worker" {
		t.Fatalf("should list the running sub-task: %+v", running)
	}

	close(workerClient.release)
	f := rec.wait(t)
	d := f.task.Details.(agent.SubAgentDetails)
	if f.delivery != ResultSavedToHistory || f.task.Status != tool.TaskCompleted || f.task.Result != "子任务的结论" || d.Turns != 2 || d.LastTool != "lookup" {
		t.Fatalf("the result should be written to history while the parent session is idle: %+v", f)
	}
	if got := rec.order(); got != "started,progressed,finished" {
		t.Fatalf("wrong callback order: %s", got)
	}
	if len(r.ListTasks("parent")) != 0 {
		t.Fatal("the task should no longer be listed after its result is delivered")
	}

	parent := saved(t, store, "parent")
	notice := parent[len(parent)-1]
	if got := sessionRoles(parent); got != "user,assistant,tool,assistant,user" {
		t.Fatalf("the parent session should end with a result notice: %s", got)
	}
	if notice.Kind != session.KindTaskResult || notice.Visible || notice.Source != session.SourceSystem ||
		!strings.Contains(notice.Text(), `type="sub_agent" status="completed" description="查工具"`) || !strings.Contains(notice.Text(), "子任务的结论") {
		t.Fatalf("wrong result notice: %+v %q", notice, notice.Text())
	}
	if task, ok := notice.Details.(tool.Task); !ok || task.ID != f.task.ID {
		t.Fatalf("the result notice should carry the task snapshot: %+v", notice.Details)
	}
	if notice.RunID == "" || notice.RunID == parent[0].RunID {
		t.Fatalf("a result notice written to history while idle belongs to a short run of its own: %q", notice.RunID)
	}

	// The full sub-task is stored in a child session of its own (the session ID is the task ID), which records its parent.
	child := saved(t, store, f.task.ID)
	if got := sessionRoles(child); got != "user,assistant,tool,assistant" || child[0].Text() != "查一下工具结果" {
		t.Fatalf("the child session should hold every message of the sub-task: %s", got)
	}
	if s, err := store.GetSession(bg, f.task.ID); err != nil || s.ParentID != "parent" {
		t.Fatalf("the child session should record its parent: %+v %v", s, err)
	}
	if tools := workerClient.Requests()[0].Tools; len(tools) != 1 || tools[0].Name != "lookup" {
		t.Fatalf("sub-agents should not get tools that need background tasks: %+v", tools)
	}

	// Empty input continues from history: the main Agent handles the result written to history.
	result, err = runSync(r, bg, "parent", Input{})
	if err != nil || result.Final.Text() != "结果是工具结果" {
		t.Fatalf("empty input should continue the run from history: %+v %v", result, err)
	}
	if msgs := mainClient.Requests()[2].Messages; !strings.Contains(msgs[len(msgs)-1].TextContent(), "<task_result") {
		t.Fatalf("the woken model should see the result notice: %+v", msgs[len(msgs)-1])
	}
	if _, err := runSync(r, bg, "parent", Input{}); err == nil {
		t.Fatal("empty input should fail when history ends with an assistant message")
	}
}

func TestGeneralSubAgentUsesTheRunModel(t *testing.T) {
	base := newClient()
	other := newClient(chattest.CallTools(subAgentCall("c1", `{"task":"查一下","description":"查"}`)), chattest.Say("好"), chattest.Say("好"))
	rec := newTaskRecorder()
	r, _ := newRunner(t, base, func(c *Config) {
		c.Agent.Tools = append(c.Agent.Tools, agent.SubAgentTool(agent.SubAgentConfig{}), tasktool.Tool())
		rec.install(c)
	})
	if _, err := runSync(r, bg, "p", Text("开始"), WithModel(other)); err != nil {
		t.Fatal(err)
	}
	// The run calls the model twice and the sub-agent once; a result arriving before the run ends adds one more call.
	if f := rec.wait(t); f.task.Status != tool.TaskCompleted || len(other.Requests()) < 3 || len(base.Requests()) != 0 {
		t.Fatalf("the general sub-agent should run on the run's model: %+v requests=%d/%d", f.task, len(other.Requests()), len(base.Requests()))
	}
}

func TestEnvironmentMiddlewaresApplyToSubAgents(t *testing.T) {
	var mu sync.Mutex
	var calls []string
	record := func(layer string) agent.Middleware {
		return agent.Middleware{WrapTool: func(ctx context.Context, inv *agent.ToolInvocation, next agent.ToolNext) (*tool.Result, error) {
			mu.Lock()
			calls = append(calls, fmt.Sprintf("%s:%s@%d:%s", layer, inv.Call.Name, inv.Depth, inv.AgentName))
			mu.Unlock()
			return next(ctx, inv), nil
		}}
	}
	worker := &agent.Agent{Name: "worker", Description: "执行任务", Middlewares: []agent.Middleware{record("worker")},
		Model: newClient(chattest.CallTools(chat.ToolCall{ID: "w1", Name: "lookup"}), chattest.Say("结论")),
		Tools: []tool.Tool{lookupTool()}}
	mainClient := newClient(chattest.CallTools(subAgentCall("c1", `{"agent":"worker","task":"查"}`)), chattest.Say("已开始"))
	rec := newTaskRecorder()
	r, _ := newRunner(t, mainClient, func(c *Config) {
		c.Agent.Name = "main"
		c.Agent.Tools = append(c.Agent.Tools, agent.SubAgentTool(agent.SubAgentConfig{Agents: []*agent.Agent{worker}}), tasktool.Tool())
		c.Agent.Middlewares = []agent.Middleware{record("main")}
		c.Middlewares = []agent.Middleware{record("env")}
		rec.install(c)
	})
	if _, err := runSync(r, bg, "s", Text("开始")); err != nil {
		t.Fatal(err)
	}
	if f := rec.wait(t); f.task.Status != tool.TaskCompleted {
		t.Fatalf("the sub-task should complete: %+v", f.task)
	}
	mu.Lock()
	got := strings.Join(calls, ",")
	mu.Unlock()
	// Runtime middlewares are outermost and apply to the main Agent and sub-agents; an Agent's own middlewares only apply to itself.
	if want := "env:sub_agent@0:main,main:sub_agent@0:main,env:lookup@1:worker,worker:lookup@1:worker"; got != want {
		t.Fatalf("wrong middleware scope:\n got %s\nwant %s", got, want)
	}
}

func TestSubAgentResultIsInjectedIntoRunningRun(t *testing.T) {
	mainStarted, mainRelease := make(chan struct{}, 1), make(chan struct{})
	mainClient := newClient(
		chattest.CallTools(subAgentCall("c1", `{"agent":"worker","task":"做点事"}`)),
		chattest.Gate(mainStarted, mainRelease, chattest.CallTools(chat.ToolCall{ID: "m1", Name: "lookup"})),
		chattest.Say("看到了结果"),
	)
	workerClient := newGatedClient(chattest.Say("子任务的结论"))
	rec := newTaskRecorder()
	r, store := newSubAgentRunner(t, mainClient, workerClient, rec)

	done := make(chan error, 1)
	go func() {
		_, err := runSync(r, bg, "parent", Text("开始"))
		done <- err
	}()
	<-mainStarted
	// The sub-task ends during the main run's second model call: its result is queued as a notice and injected after this turn's tools finish.
	close(workerClient.release)
	waitFor(t, "结果通知排队", func() bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		h := r.active["parent"]
		return h != nil && len(h.notices) == 1
	})
	close(mainRelease)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	f := rec.wait(t)
	if f.delivery != ResultInjectedIntoRun || f.task.Status != tool.TaskCompleted {
		t.Fatalf("the result should be injected into the run while the parent session is running: %+v", f)
	}
	if msgs := mainClient.Requests()[2].Messages; !strings.Contains(msgs[len(msgs)-1].TextContent(), "子任务的结论") {
		t.Fatalf("the next model call should see the result notice: %+v", msgs[len(msgs)-1])
	}
	parent := saved(t, store, "parent")
	if got := sessionRoles(parent); got != "user,assistant,tool,assistant,tool,user,assistant" {
		t.Fatalf("the result notice should be stored when injected: %s", got)
	}
	if notice := parent[5]; notice.Kind != session.KindTaskResult || notice.RunID == "" || notice.RunID != parent[0].RunID {
		t.Fatalf("an injected result notice should belong to the run that injected it: %+v", notice)
	}
}

func TestSubAgentOutlivesAbortAndCanBeStopped(t *testing.T) {
	mainStarted := make(chan struct{}, 1)
	mainClient := newClient(
		chattest.CallTools(subAgentCall("c1", `{"agent":"worker","task":"很慢的任务"}`)),
		chattest.Gate(mainStarted, make(chan struct{}), chattest.Say("不会走到这里")),
	)
	workerClient := newGatedClient(chattest.Say("不会完成"))
	rec := newTaskRecorder()
	r, store := newSubAgentRunner(t, mainClient, workerClient, rec)

	done := make(chan error, 1)
	go func() {
		_, err := runSync(r, bg, "parent", Text("开始"))
		done <- err
	}()
	<-mainStarted
	r.Current("parent").Abort()
	if err := <-done; err == nil {
		t.Fatal("the main run should be canceled")
	}
	<-workerClient.started
	tasks := r.ListTasks("parent")
	if len(tasks) != 1 || tasks[0].Status != tool.TaskRunning {
		t.Fatalf("canceling the main run should not cancel background tasks: %+v", tasks)
	}
	id := tasks[0].ID

	other := sessionTaskManager{r, "other"}
	if _, err := other.Stop(bg, id); !errors.Is(err, tool.ErrTaskNotFound) {
		t.Fatalf("should not stop tasks spawned by other sessions: %v", err)
	}
	if _, err := other.Get(bg, id); !errors.Is(err, tool.ErrTaskNotFound) || len(other.List(bg)) != 0 {
		t.Fatalf("should not see tasks spawned by other sessions: %v", err)
	}
	if err := r.StopTask(bg, id); err != nil {
		t.Fatal(err)
	}
	f := rec.wait(t)
	if f.task.Status != tool.TaskStopped || f.delivery != ResultSavedToHistory {
		t.Fatalf("a stopped task should also send its result back to the parent session: %+v", f)
	}
	parent := saved(t, store, "parent")
	if last := parent[len(parent)-1]; !strings.Contains(last.Text(), `status="stopped"`) {
		t.Fatalf("the parent session should receive the stop notice: %q", last.Text())
	}
	if err := r.StopTask(bg, id); !errors.Is(err, tool.ErrTaskNotFound) {
		t.Fatalf("an ended task should be reported as not found: %v", err)
	}
}

func TestTaskToolStatusAndStop(t *testing.T) {
	var r *Runner
	// The second turn looks up the running task by ID and stops it: stop waits in the tool for the task to end, and the result is then injected into this run.
	statusAndStop := func(_ context.Context, b *chat.Builder) {
		id := r.ListTasks("parent")[0].ID
		b.ToolCall("s1", tasktool.ToolName, []byte(`{"action":"status","id":"`+id+`"}`))
		b.ToolCall("s2", tasktool.ToolName, []byte(`{"action":"stop","id":"`+id+`"}`))
		b.Done(chat.StopReasonToolUse)
	}
	rec := newTaskRecorder()
	// stop returns once the task has ended, just before its result is sent, so the last reply waits for the result to arrive.
	sayAfterResult := func(ctx context.Context, b *chat.Builder) {
		waitInRun(t, "the task's result to reach the run", func() bool {
			r.mu.Lock()
			defer r.mu.Unlock()
			return len(rec.finished) > 0 || len(r.active["parent"].notices) > 0
		})
		chattest.Say("已经停下了")(ctx, b)
	}
	mainClient := newClient(
		chattest.CallTools(subAgentCall("c1", `{"agent":"worker","task":"很慢的任务"}`)),
		statusAndStop,
		sayAfterResult,
	)
	workerClient := newGatedClient(chattest.Say("不会完成"))
	r, _ = newSubAgentRunner(t, mainClient, workerClient, rec)
	r.agent.SequentialTools = true

	result, err := runSync(r, bg, "parent", Text("开始"))
	if err != nil {
		t.Fatal(err)
	}
	var texts []string
	for _, msg := range result.Messages {
		if msg.Type == session.TypeTool {
			texts = append(texts, msg.Text())
		}
	}
	if len(texts) != 3 || !strings.Contains(texts[1], `"status":"running"`) || !strings.Contains(texts[2], `"status":"stopped"`) {
		t.Fatalf("wrong status and stop results: %v", texts)
	}
	f := rec.wait(t)
	if f.task.Status != tool.TaskStopped || f.delivery != ResultInjectedIntoRun {
		t.Fatalf("the result of a task stopped by the model should be injected into the current run: %+v", f)
	}
}

func TestFailedSubAgentIsStillRecorded(t *testing.T) {
	mainClient := newClient(
		chattest.CallTools(subAgentCall("c1", `{"agent":"worker","task":"会失败的任务"}`)),
		chattest.Say("已经开始了"),
	)
	workerClient := newGatedClient(func(_ context.Context, b *chat.Builder) {
		b.TextDelta("做到一半")
		b.Fail(&chat.Error{Kind: chat.KindServer, Message: "子模型过载"})
	})
	rec := newTaskRecorder()
	r, store := newSubAgentRunner(t, mainClient, workerClient, rec)
	if _, err := runSync(r, bg, "parent", Text("开始")); err != nil {
		t.Fatal(err)
	}
	close(workerClient.release) // fail only after the main run ended, so the notice is written to history
	f := rec.wait(t)
	if f.task.Status != tool.TaskFailed || !strings.Contains(f.task.Error, "子模型过载") || f.task.Result != "做到一半" {
		t.Fatalf("a failed sub-task should record the reason and the output before the interruption: %+v", f.task)
	}
	parent := saved(t, store, "parent")
	if last := parent[len(parent)-1]; !strings.Contains(last.Text(), `status="failed"`) || !strings.Contains(last.Text(), "error: ") {
		t.Fatalf("the parent session should receive the failure notice: %q", last.Text())
	}
	child := saved(t, store, f.task.ID)
	if got := sessionRoles(child); got != "user,assistant" || child[1].ChatMessage.StopReason != chat.StopReasonError {
		t.Fatalf("a failed sub-task should also leave a record for auditing: %s", got)
	}
}

// gatedExecutor prints one line, waits for release to close, then prints another line and exits successfully.
type gatedExecutor struct{ release chan struct{} }

func (e gatedExecutor) Run(ctx context.Context, command string, out io.Writer) (int, error) {
	fmt.Fprintf(out, "%s started\n", command)
	select {
	case <-e.release:
	case <-ctx.Done():
		return -1, ctx.Err()
	}
	fmt.Fprintln(out, "done")
	return 0, nil
}

func TestBackgroundShellCommand(t *testing.T) {
	mainClient := newClient(
		chattest.CallTools(chat.ToolCall{ID: "c1", Name: shell.ToolName, Arguments: []byte(`{"command":"build","description":"构建","run_in_background":true}`)}),
		chattest.Say("构建已经开始"),
	)
	exec := gatedExecutor{release: make(chan struct{})}
	rec := newTaskRecorder()
	r, store := newRunner(t, mainClient, func(c *Config) {
		c.Agent.Tools = append(c.Agent.Tools, shell.Tool(shell.Config{Executor: exec}), tasktool.Tool())
		rec.install(c)
	})
	if _, err := runSync(r, bg, "s", Text("构建一下")); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "命令开始输出", func() bool {
		tasks := r.ListTasks("s")
		return len(tasks) == 1 && tasks[0].Output == "build started\n"
	})
	if tasks := r.ListTasks("s"); tasks[0].Type != shell.TaskType || tasks[0].Description != "构建" {
		t.Fatalf("a background command should be registered as a shell task: %+v", tasks[0])
	}

	close(exec.release)
	f := rec.wait(t)
	if f.task.Status != tool.TaskCompleted || f.delivery != ResultSavedToHistory || f.task.Result != "build started\ndone\n[exit code: 0]" ||
		f.task.Details.(shell.Details).ExitCode != 0 || rec.output != "build started\ndone\n" {
		t.Fatalf("after the command ends its result should come back to the session, with the progress callback receiving all output: %+v %q", f, rec.output)
	}
	messages := saved(t, store, "s")
	if last := messages[len(messages)-1]; last.Kind != session.KindTaskResult || !strings.Contains(last.Text(), `type="shell" status="completed"`) {
		t.Fatalf("the session should receive the command's result notice: %q", last.Text())
	}
}

func isTaskResult(m session.Message) bool { return m.Kind == session.KindTaskResult }

func TestTaskResultDeliveredWhileRunning(t *testing.T) {
	tests := []struct {
		name string
		// fail and written are those of the faultyStore, and convert is that of the matchConverter.
		fail, written bool
		convert       func() ([]chat.Message, error)
		// steer queues a steer message too, taken together with the result.
		steer, abort bool
		// roles are the stored messages, with task results as "result".
		roles            string
		delivery         TaskResultDelivery
		failed, runFails bool
		// pending counts the steer and follow-up messages that come back.
		pending [2]int
	}{
		{name: "injected", roles: "user,assistant,result,assistant,user,assistant", delivery: ResultInjectedIntoRun},
		{name: "stored at the end of an aborted run", abort: true, roles: "user,result", delivery: ResultSavedToHistory, runFails: true, pending: [2]int{0, 1}},
		{name: "store fails on injection", fail: true, roles: "user,assistant", failed: true, runFails: true, pending: [2]int{0, 1}},
		{name: "store fails on injection with a steer message", fail: true, steer: true, roles: "user,assistant", failed: true, runFails: true, pending: [2]int{1, 1}},
		{name: "store fails at the end", fail: true, abort: true, roles: "user", failed: true, runFails: true, pending: [2]int{0, 1}},
		{name: "store fails after writing", fail: true, written: true, roles: "user,assistant,result", failed: true, runFails: true, pending: [2]int{0, 1}},
		{name: "conversion fails", convert: func() ([]chat.Message, error) { return nil, errors.New("转换失败") }, roles: "user,assistant,result", delivery: ResultSavedToHistory, runFails: true, pending: [2]int{0, 1}},
		// The follow-up injected next must not be taken for the hidden result.
		{name: "converted to nothing", convert: func() ([]chat.Message, error) { return nil, nil }, roles: "user,assistant,result,user,assistant", delivery: ResultSavedToHistory},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := newGatedClient(chattest.Say("一"), chattest.Say("二"), chattest.Say("三"))
			store := &faultyStore{MemoryStore: session.NewMemoryStore(), match: isTaskResult, fail: tt.fail, written: tt.written}
			r, _ := newRunner(t, client, func(c *Config) { c.Store, c.Converter = store, matchConverter{isTaskResult, tt.convert} })
			run, err := r.Start(bg, "s", Text("开始"))
			if err != nil {
				t.Fatal(err)
			}
			<-client.started
			if err := run.FollowUp(Text("继续")); err != nil {
				t.Fatal(err)
			}
			if tt.steer {
				if err := run.Steer(Text("转向")); err != nil {
					t.Fatal(err)
				}
			}
			type outcome struct {
				delivery TaskResultDelivery
				err      error
			}
			delivered := make(chan outcome, 1)
			go func() {
				d, err := r.DeliverTaskResult(bg, tool.Task{ID: "t", SessionID: "s", Status: tool.TaskCompleted})
				delivered <- outcome{d, err}
			}()
			waitFor(t, "the result to be queued", func() bool {
				r.mu.Lock()
				defer r.mu.Unlock()
				return len(run.notices) > 0
			})
			var aborted Queue
			if tt.abort {
				aborted = run.Abort()
			}
			close(client.release)
			result, err := run.Wait(bg)
			if (err != nil) != tt.runFails {
				t.Fatalf("run error: %v", err)
			}
			if got := <-delivered; got.delivery != tt.delivery || (got.err != nil) != tt.failed {
				t.Fatalf("wrong delivery: %+v", got)
			}
			if got := [2]int{len(aborted.Steer) + len(result.Pending.Steer), len(aborted.FollowUp) + len(result.Pending.FollowUp)}; got != tt.pending {
				t.Fatalf("pending steer and follow-up messages: got %v, want %v", got, tt.pending)
			}
			var roles []string
			for _, msg := range saved(t, store, "s") {
				switch {
				case isTaskResult(msg):
					roles = append(roles, "result")
				case msg.ChatMessage.StopReason != chat.StopReasonAborted:
					roles = append(roles, string(msg.Type))
				}
			}
			if got := strings.Join(roles, ","); got != tt.roles {
				t.Fatalf("stored messages: got %s, want %s", got, tt.roles)
			}
		})
	}
}

func TestStoreFailureWhileFinishingEndsRunAsFailed(t *testing.T) {
	var r *Runner
	delivered := make(chan error, 1)
	// The result arrives after the Agent has finished, so only the end of the run stores it.
	late := agent.Middleware{WrapRun: func(ctx context.Context, _ tool.RunInfo, next agent.RunNext) (*agent.Result, error) {
		result, err := next(ctx)
		go func() {
			_, err := r.DeliverTaskResult(bg, tool.Task{ID: "t", SessionID: "s", Status: tool.TaskCompleted})
			delivered <- err
		}()
		waitInRun(t, "the result to be queued", func() bool {
			r.mu.Lock()
			defer r.mu.Unlock()
			return len(r.active["s"].notices) > 0
		})
		return result, err
	}}
	r, _ = newRunner(t, newClient(chattest.Say("一")), func(c *Config) {
		c.Store = &faultyStore{MemoryStore: session.NewMemoryStore(), match: isTaskResult, fail: true}
		c.Middlewares = []agent.Middleware{late}
	})
	result, err := runSync(r, bg, "s", Text("开始"))
	if err == nil || result.Status != agent.StatusFailed {
		t.Fatalf("a run whose last write failed should end as failed: %s %v", result.Status, err)
	}
	if <-delivered == nil {
		t.Fatal("the result should be reported as not stored")
	}
}
