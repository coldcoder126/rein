package runner

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/png"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coldcoder126/rein/agent"
	"github.com/coldcoder126/rein/chat"
	"github.com/coldcoder126/rein/chat/chattest"
	"github.com/coldcoder126/rein/session"
	"github.com/coldcoder126/rein/tool"
)

var bg = context.Background()

type scriptedClient struct {
	*chattest.Client
	started chan struct{}
	release chan struct{}
}

func newClient(scripts ...chattest.Script) *scriptedClient {
	return &scriptedClient{Client: chattest.NewClient(scripts...)}
}

// newGatedClient makes the first model call notify started, then wait for release before producing output.
func newGatedClient(scripts ...chattest.Script) *scriptedClient {
	c := &scriptedClient{started: make(chan struct{}, 1), release: make(chan struct{})}
	if len(scripts) > 0 {
		scripts[0] = chattest.Gate(c.started, c.release, scripts[0])
	}
	c.Client = chattest.NewClient(scripts...)
	return c
}

func lookupTool() tool.Tool {
	return tool.New("lookup", "查询固定数据", func(*tool.Context, struct{}) (*tool.Result, error) {
		return tool.Text("工具结果"), nil
	})
}

// newRunner creates a Runner with an in-memory store and the lookup tool; mods can adjust the Agent or the config.
func newRunner(t *testing.T, model chat.Client, mods ...func(*Config)) (*Runner, *session.MemoryStore) {
	t.Helper()
	store := session.NewMemoryStore()
	cfg := Config{Store: store, Agent: &agent.Agent{Model: model, Tools: []tool.Tool{lookupTool()}}}
	for _, mod := range mods {
		mod(&cfg)
	}
	r, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return r, store
}

func saved(t *testing.T, store session.Store, sessionID string) []session.Message {
	t.Helper()
	messages, err := store.ListMessages(bg, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	return messages
}

func sessionRoles(msgs []session.Message) string {
	var out []string
	for _, msg := range msgs {
		out = append(out, string(msg.Type))
	}
	return strings.Join(out, ",")
}

// lookupThenAnswer is a two-step script: call the tool once, then answer.
func lookupThenAnswer(answer string) []chattest.Script {
	return []chattest.Script{chattest.CallTools(chat.ToolCall{ID: "c1", Name: "lookup"}), chattest.Say(answer)}
}

type outcome struct {
	result *Result
	err    error
}

// runSync starts a run and waits for its result.
func runSync(r *Runner, ctx context.Context, sessionID string, in Input, opts ...RunOption) (*Result, error) {
	run, err := r.Start(ctx, sessionID, in, opts...)
	if err != nil {
		return nil, err
	}
	return run.Wait(ctx)
}

// stream starts a run, passes each of its events to on, and returns its result.
func stream(r *Runner, ctx context.Context, sessionID string, in Input, on func(Event), opts ...RunOption) (*Result, error) {
	run, err := r.Start(ctx, sessionID, in, opts...)
	if err != nil {
		return nil, err
	}
	for event := range run.Events(ctx) {
		if on != nil {
			on(event)
		}
	}
	return run.Wait(ctx)
}

// runAsync starts a run in the background.
func runAsync(r *Runner, sessionID, text string) <-chan outcome {
	done := make(chan outcome, 1)
	go func() {
		result, err := runSync(r, bg, sessionID, Text(text))
		done <- outcome{result, err}
	}()
	return done
}

// waitFor waits for cond and ends the test when it does not come true. It must be called on the test's goroutine.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	if !waitInRun(t, what, cond) {
		t.FailNow()
	}
}

// waitInRun is waitFor for code called by a run, such as model scripts and middlewares: it fails the test but returns, as ending
// the run's goroutine would leave the session occupied and the test waiting forever.
func waitInRun(t *testing.T, what string, cond func() bool) bool {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Errorf("timed out waiting: %s", what)
			return false
		}
		time.Sleep(time.Millisecond)
	}
	return true
}

// faultyStore counts the appends that hold a message picked by match. With fail set it fails them before writing, or after it when
// written is set, like a failed sync.
type faultyStore struct {
	*session.MemoryStore
	match         func(session.Message) bool
	fail, written bool
	appends       atomic.Int32
}

func (s *faultyStore) AppendMessages(ctx context.Context, sessionID string, messages ...session.Message) error {
	if !slices.ContainsFunc(messages, s.match) {
		return s.MemoryStore.AppendMessages(ctx, sessionID, messages...)
	}
	s.appends.Add(1)
	if s.fail && !s.written {
		return errors.New("磁盘已满")
	}
	if err := s.MemoryStore.AppendMessages(ctx, sessionID, messages...); err != nil || !s.fail {
		return err
	}
	return errors.New("同步失败")
}

// matchConverter converts a single message picked by match with convert, when it is set, and other messages as usual.
type matchConverter struct {
	match   func(session.Message) bool
	convert func() ([]chat.Message, error)
}

func (c matchConverter) ToChatMessages(ctx context.Context, messages []session.Message) ([]chat.Message, error) {
	if c.convert != nil && len(messages) == 1 && c.match(messages[0]) {
		return c.convert()
	}
	return DefaultConverter{}.ToChatMessages(ctx, messages)
}

func TestRunPersistsMessagesAndContext(t *testing.T) {
	client := newClient(lookupThenAnswer("AAPL 估值合理")...)
	r, store := newRunner(t, client, func(c *Config) { c.Agent.Instruction = "你是助手" })
	result, err := runSync(r, bg, "s1", Text("这家公司便宜吗？"),
		WithContext(
			ContextInput{Text: "当前股票：AAPL", Scope: session.ScopeRun},
			ContextInput{Text: "用户确认：长期关注 AAPL", Kind: session.KindNormal},
		),
		WithDetails(map[string]string{"page": "valuation"}),
	)
	if err != nil || result.Status != agent.StatusCompleted || result.SessionID != "s1" || result.RunID == "" {
		t.Fatalf("should complete normally: %+v %v", result, err)
	}
	all := saved(t, store, "s1")
	if got := sessionRoles(all); got != "context,user,assistant,tool,assistant" {
		t.Fatalf("should store the persistent context, user message, assistant and tool messages, but not run-scoped context: %s", got)
	}
	if all[1].Details == nil || all[3].Visible || all[3].ChatMessage.ToolCallID != "c1" {
		t.Fatalf("the user message should carry Details, and tool results be hidden with the raw message kept: %+v", all)
	}
	for _, msg := range all {
		if msg.RunID != result.RunID {
			t.Fatalf("every message written by the run should carry its RunID: %+v", msg)
		}
	}
	display := session.DisplayMessages(all)
	if len(display) != 2 || display[0].Text() != "这家公司便宜吗？" || result.Final.Text() != "AAPL 估值合理" {
		t.Fatalf("display messages should only be the user question and the final answer: %+v", display)
	}
	req := client.Requests()[0]
	first := req.Messages[0].TextContent()
	if req.SystemPrompt != "你是助手" || len(req.Messages) != 1 || !strings.Contains(first, "当前股票：AAPL") ||
		!strings.Contains(first, "长期关注") || !strings.HasSuffix(first, "这家公司便宜吗？") {
		t.Fatalf("both kinds of context should be merged into the user message sent to the model: %q", first)
	}

	// Second run: the run-scoped context is gone, the persistent one remains.
	if _, err := runSync(r, bg, "s1", Text("继续")); err != nil {
		t.Fatal(err)
	}
	second := client.Requests()[2].Messages
	if text := second[0].TextContent(); strings.Contains(text, "当前股票") || !strings.Contains(text, "长期关注") {
		t.Fatalf("run-scoped context should only enter its own run: %q", text)
	}
}

func TestSessionsAreIsolatedAndRunConcurrently(t *testing.T) {
	client := newGatedClient(chattest.Say("回答甲"), chattest.Say("回答乙"))
	r, store := newRunner(t, client)
	first := runAsync(r, "甲", "甲的问题")
	<-client.started

	if _, err := runSync(r, bg, "甲", Text("同一会话的第二个请求")); !errors.Is(err, ErrBusy) {
		t.Fatalf("a session should have only one run at a time: %v", err)
	}
	// Another session is unaffected and can finish while the first is still running.
	if result, err := runSync(r, bg, "乙", Text("乙的问题")); err != nil || result.Final.Text() != "回答乙" {
		t.Fatalf("different sessions should run concurrently: %+v %v", result, err)
	}
	if r.Current("甲") == nil || r.Current("乙") != nil {
		t.Fatal("the state should reflect whether each session is running")
	}
	close(client.release)
	if out := <-first; out.err != nil || out.result.Final.Text() != "回答甲" {
		t.Fatalf("the first session should complete normally: %+v %v", out.result, out.err)
	}
	if a, b := saved(t, store, "甲"), saved(t, store, "乙"); len(a) != 2 || len(b) != 2 || a[0].Text() != "甲的问题" || b[0].Text() != "乙的问题" {
		t.Fatalf("session histories should be independent: %+v %+v", a, b)
	}

	auto, err := runSync(r, bg, "", Text("没有指定会话"))
	if err != nil || !strings.HasPrefix(auto.SessionID, "session_") || len(saved(t, store, auto.SessionID)) != 2 {
		t.Fatalf("an empty session ID should be generated: %+v %v", auto, err)
	}
}

func TestModelFailureIsReportedAndExcludedFromReplay(t *testing.T) {
	client := newClient(
		func(_ context.Context, b *chat.Builder) {
			b.TextDelta("半截")
			b.Fail(&chat.Error{Kind: chat.KindServer, Message: "上游过载"})
		},
		chattest.Say("恢复了"),
	)
	r, store := newRunner(t, client)
	result, err := runSync(r, bg, "s", Text("第一问"))
	var ce *chat.Error
	if !errors.As(err, &ce) || ce.Kind != chat.KindServer || result.Status != agent.StatusFailed {
		t.Fatalf("a model failure should return a *chat.Error: %v %s", err, result.Status)
	}
	last := saved(t, store, "s")[1]
	if last.ChatMessage.StopReason != chat.StopReasonError || last.Text() != "半截" {
		t.Fatalf("the failed assistant message should be stored with the content generated so far: %+v", last)
	}
	if _, err := runSync(r, bg, "s", Text("第二问")); err != nil {
		t.Fatal(err)
	}
	// The Runner passes error-marked history messages through unchanged; providers remove them with NormalizeForModel.
	for _, msg := range chat.NormalizeForModel(client.Requests()[1].Messages, chat.ModelInfo{Provider: "stub", Model: "stub"}) {
		if msg.Role == chat.RoleAssistant {
			t.Fatalf("failed assistant messages should not survive normalization: %+v", msg)
		}
	}
}

func TestStoreFailureEndsRunAsFailed(t *testing.T) {
	r, _ := newRunner(t, newClient(chattest.Say("不应到达")), func(c *Config) { c.Store = failingStore{session.NewMemoryStore()} })
	result, err := runSync(r, bg, "s", Text("开始"))
	if err == nil || result.Status != agent.StatusFailed {
		t.Fatalf("a store failure should return an error and be marked failed: %+v %v", result, err)
	}
	if _, err := runSync(r, bg, "s", Text("再来")); errors.Is(err, ErrBusy) {
		t.Fatal("the session should be idle again after the failure")
	}
}

func TestAbortedMessageIsSavedByStoreThatHonorsContext(t *testing.T) {
	client := newGatedClient(chattest.Say("不会到达"))
	store := ctxStore{session.NewMemoryStore()}
	r, _ := newRunner(t, client, func(c *Config) { c.Store = store })
	done := make(chan outcome, 1)
	go func() {
		result, err := runSync(r, bg, "s", Text("开始"))
		done <- outcome{result, err}
	}()
	<-client.started
	r.Current("s").Abort()
	out := <-done

	if !errors.Is(out.err, context.Canceled) || out.result.Status != agent.StatusAborted {
		t.Fatalf("the run should end as aborted: %v %s", out.err, out.result.Status)
	}
	all, err := store.ListMessages(bg, "s")
	if err != nil {
		t.Fatal(err)
	}
	if got := sessionRoles(all); got != "user,assistant" || all[1].ChatMessage.StopReason != chat.StopReasonAborted {
		t.Fatalf("the assistant message should still be stored after canceling: %s", got)
	}
}

// ctxStore rejects writes when ctx is canceled, like a database driver.
type ctxStore struct{ *session.MemoryStore }

func (s ctxStore) AppendMessages(ctx context.Context, sessionID string, messages ...session.Message) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.MemoryStore.AppendMessages(ctx, sessionID, messages...)
}

type failingStore struct{ *session.MemoryStore }

func (failingStore) AppendMessages(context.Context, string, ...session.Message) error {
	return errors.New("磁盘已满")
}

func TestRunWithImage(t *testing.T) {
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 8, 8))); err != nil {
		t.Fatal(err)
	}
	client := newClient(chattest.Say("看到了"), chattest.Say("收到"))
	r, store := newRunner(t, client)
	if _, err := runSync(r, bg, "s", Parts(chat.Text("这是什么"), chat.Media(buf.Bytes()), chat.MediaURL("https://example.com/files/report.pdf?sig=1"))); err != nil {
		t.Fatal(err)
	}
	// Types are not restricted: undetectable content and URLs without an extension are passed through as is.
	if _, err := runSync(r, bg, "any", Parts(chat.Media([]byte{0, 1, 2, 3}), chat.MediaURL("https://example.com/download?id=1"))); err != nil {
		t.Fatalf("the framework should not reject media by type: %v", err)
	}
	if any := client.Requests()[1].Messages[0].Content; len(any) != 2 || any[0].MIMEType != "application/octet-stream" || any[1].URL == "" {
		t.Fatalf("media of unknown type should enter the model context as is: %+v", any)
	}
	sent := client.Requests()[0].Messages[0].Content
	if len(sent) != 3 || sent[0].Text != "这是什么" || sent[1].MIMEType != "image/png" || !bytes.Equal(sent[1].Data, buf.Bytes()) ||
		sent[2].MIMEType != "application/pdf" || sent[2].URL == "" || len(sent[2].Data) != 0 {
		t.Fatalf("media should enter the model context with the user message as is, with its type detected: %+v", sent)
	}
	before := saved(t, store, "s")
	if len(before[0].Content()) != 3 || before[0].Content()[1].Type != chat.ContentTypeMedia || before[0].Text() != "这是什么[media:image/png][media:application/pdf]" {
		t.Fatalf("media should be stored with the user message: %+v", before[0].Content())
	}
	for name, in := range map[string]Input{
		"both data and URL":    Parts(chat.ContentBlock{Type: chat.ContentTypeMedia, MIMEType: "image/png", Data: []byte{1}, URL: "https://example.com/a.png"}),
		"neither data nor URL": Parts(chat.ContentBlock{Type: chat.ContentTypeMedia, MIMEType: "image/png"}),
		"forged tool call":     Parts(chat.ContentBlock{Type: chat.ContentTypeToolCall, ToolCall: &chat.ToolCall{ID: "x", Name: "lookup"}}),
	} {
		if _, err := runSync(r, bg, "s", in); err == nil {
			t.Fatalf("%s: should fail before storing", name)
		}
	}
	before = saved(t, store, "s")
	if _, err := runSync(r, bg, "s", Input{}); err == nil {
		t.Fatal("empty input should fail")
	}
	if len(saved(t, store, "s")) != len(before) {
		t.Fatal("nothing should be stored for invalid input")
	}
}

func TestStartFailsAtOnceWhenBusyAndWaitReportsRunError(t *testing.T) {
	client := newGatedClient(chattest.Say("回答"), chattest.Fail(&chat.Error{Kind: chat.KindServer, Message: "过载"}))
	r, _ := newRunner(t, client)
	done := runAsync(r, "s", "开始")
	<-client.started
	if run, err := r.Start(bg, "s", Text("挤进来")); !errors.Is(err, ErrBusy) || run != nil {
		t.Fatalf("Start should fail at once while the session is busy: %v", err)
	}
	close(client.release)
	<-done

	result, err := stream(r, bg, "s", Text("再来"), nil)
	var ce *chat.Error
	if !errors.As(err, &ce) || result == nil || result.Status != agent.StatusFailed {
		t.Fatalf("Wait should give both the result and the error of a failed run: %+v %v", result, err)
	}
}

func TestRunOutlivesItsCallerAndStopsOnAbort(t *testing.T) {
	client := newGatedClient(lookupThenAnswer("完成")...)
	r, store := newRunner(t, client)
	ctx, cancel := context.WithCancel(bg)
	run, err := r.Start(ctx, "s", Text("开始"))
	if err != nil {
		t.Fatal(err)
	}
	<-client.started
	cancel() // the caller goes away, the run goes on
	close(client.release)
	result, err := run.Wait(bg)
	if err != nil || result.Final.Text() != "完成" || result.SessionID != run.SessionID() || result.RunID != run.ID() {
		t.Fatalf("the run should finish after its caller's ctx is canceled: %+v %v", result, err)
	}
	if got := sessionRoles(saved(t, store, "s")); got != "user,assistant,tool,assistant" {
		t.Fatalf("every message of the run should be stored: %s", got)
	}

	gated := newGatedClient(chattest.Say("不应到达"))
	r, _ = newRunner(t, gated)
	run, _ = r.Start(bg, "s", Text("开始"))
	<-gated.started
	run.Abort()
	result, err = run.Wait(bg)
	if !errors.Is(err, context.Canceled) || result.Status != agent.StatusAborted || r.Current("s") != nil {
		t.Fatalf("Abort should stop the run, and the session should be free once Wait returns: %+v %v", result, err)
	}
}

func TestCurrentFindsTheRunInProgress(t *testing.T) {
	client := newGatedClient(chattest.Say("完成"))
	r, _ := newRunner(t, client)
	if r.Current("s") != nil {
		t.Fatal("an idle session should have no current run")
	}
	started, err := r.Start(bg, "s", Text("开始"))
	if err != nil {
		t.Fatal(err)
	}
	<-client.started
	// A request that knows only the session, such as a reopened page, finds the run and follows it to the end.
	run := r.Current("s")
	if run != started {
		t.Fatal("Current should return the run in progress")
	}
	close(client.release)
	var events []Event
	for event := range run.Events(bg) {
		events = append(events, event)
	}
	result, err := run.Wait(bg)
	if err != nil || result.Final.Text() != "完成" || events[0].Type != EventRunStart || events[len(events)-1].Type != EventRunEnd {
		t.Fatalf("the run found by Current should replay from its start: %+v %v", result, err)
	}
	if r.Current("s") != nil {
		t.Fatal("the session should be free once Events and Wait return")
	}
}

func TestNewRejectsIncompleteConfig(t *testing.T) {
	if _, err := New(Config{}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("a missing Agent should fail: %v", err)
	}
}

func TestAgentModelIsOptionalWhenRunsPassOne(t *testing.T) {
	r, store := newRunner(t, nil)
	if _, err := r.Start(bg, "s", Text("你好")); !errors.Is(err, errNoModel) {
		t.Fatalf("a run without any model should fail at once: %v", err)
	}
	if _, _, err := r.Compact(bg, "s", CompactOptions{}); !errors.Is(err, errNoModel) {
		t.Fatalf("a compaction without any model should fail at once: %v", err)
	}
	if msgs, _ := store.ListMessages(bg, "s"); len(msgs) != 0 {
		t.Fatal("nothing should be stored when there is no model")
	}
	if _, err := runSync(r, bg, "s", Text("你好"), WithModel(newClient(chattest.Say("好")))); err != nil {
		t.Fatal(err)
	}
}
