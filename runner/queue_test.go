package runner

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/coldcoder126/rein/agent"
	"github.com/coldcoder126/rein/chat"
	"github.com/coldcoder126/rein/chat/chattest"
	"github.com/coldcoder126/rein/session"
)

func TestSteerIsInjectedBetweenTurnsAndFollowUpAtTheEnd(t *testing.T) {
	scripts := append(lookupThenAnswer("已按新要求处理"), chattest.Say("后续任务完成"))
	client := newGatedClient(scripts...)
	r, store := newRunner(t, client)
	done := runAsync(r, "s", "开始")
	<-client.started
	run := r.Current("s")
	// Queue while the first model call has not returned: follow-up first, then steer, but steer should be handled first.
	if err := run.FollowUp(Text("再做一件事")); err != nil {
		t.Fatal(err)
	}
	if err := run.FollowUp(Text("还有一件")); err != nil {
		t.Fatal(err)
	}
	if err := run.Steer(Text("改一下方向")); err != nil {
		t.Fatal(err)
	}
	close(client.release)
	out := <-done
	if out.err != nil || out.result.Status != agent.StatusCompleted {
		t.Fatalf("should complete normally: %+v %v", out.result, out.err)
	}
	requests := client.Requests()
	if len(requests) != 3 {
		t.Fatalf("one run should have three model calls: %d", len(requests))
	}
	second := requests[1].Messages
	if second[len(second)-1].TextContent() != "改一下方向" || second[len(second)-2].Role != chat.RoleTool {
		t.Fatalf("steer should be injected after the tool results and before the next model call: %+v", second)
	}
	if third := requests[2].Messages; third[len(third)-1].TextContent() != "再做一件事\n\n还有一件" {
		t.Fatalf("consecutive follow-ups should merge into one model message: %+v", third)
	}
	if got := sessionRoles(saved(t, store, "s")); got != "user,assistant,tool,user,assistant,user,user,assistant" {
		t.Fatalf("messages should be stored in the order they entered the context, each follow-up kept separately: %s", got)
	}
	if len(out.result.Pending.Steer)+len(out.result.Pending.FollowUp) != 0 {
		t.Fatalf("nothing should be pending once everything is processed: %+v", out.result.Pending)
	}
	if err := run.Steer(Text("太晚了")); !errors.Is(err, ErrNotRunning) {
		t.Fatalf("queuing on an ended run should return ErrNotRunning: %v", err)
	}
}

func TestAbortReturnsQueuedMessagesWithoutSavingThem(t *testing.T) {
	client := newGatedClient(chattest.Say("不会到达"))
	r, store := newRunner(t, client)
	var ended Event
	var queues []Queue
	done := make(chan outcome, 1)
	go func() {
		result, err := stream(r, bg, "s", Text("开始"), func(event Event) {
			switch event.Type {
			case EventRunEnd:
				ended = event
			case EventQueueUpdate:
				queues = append(queues, *event.Queue)
			}
		})
		done <- outcome{result, err}
	}()
	<-client.started
	run := r.Current("s")
	_ = run.Steer(Text("转向"))
	_ = run.FollowUp(Text("后续"))
	pending := run.Abort()
	out := <-done

	if len(pending.Steer) != 1 || pending.Steer[0].Text() != "转向" || len(pending.FollowUp) != 1 || pending.FollowUp[0].Text() != "后续" {
		t.Fatalf("Abort should return the messages not yet injected: %+v", pending)
	}
	if !errors.Is(out.err, context.Canceled) || out.result.Status != agent.StatusAborted || ended.Result != out.result {
		t.Fatalf("the run should end as aborted, reported in run_end: %v %s %+v", out.err, out.result.Status, ended)
	}
	if len(queues) == 0 || len(queues[len(queues)-1].Steer)+len(queues[len(queues)-1].FollowUp) != 0 {
		t.Fatalf("after queues change outside the run, the run should emit queue_update: %+v", queues)
	}
	all := saved(t, store, "s")
	if got := sessionRoles(all); got != "user,assistant" || all[1].ChatMessage.StopReason != chat.StopReasonAborted {
		t.Fatalf("the canceled assistant message should be stored, queued messages should not enter history: %s", got)
	}
	if q := run.Abort(); q.Steer != nil || q.FollowUp != nil || r.Current("s") != nil {
		t.Fatal("Abort on an ended run should return an empty queue")
	}
}

func TestMaxTurnsLeavesUnprocessedMessagesPending(t *testing.T) {
	client := newGatedClient(lookupThenAnswer("不应到达")...)
	r, store := newRunner(t, client, func(c *Config) { c.Agent.MaxTurns = 1 })
	done := runAsync(r, "s", "开始")
	<-client.started
	_ = r.Current("s").Steer(Text("来不及处理"))
	close(client.release)
	out := <-done
	if !errors.Is(out.err, agent.ErrMaxTurnsExceeded) || out.result.Status != agent.StatusMaxTurns {
		t.Fatalf("should end with max_turns: %s %v", out.result.Status, out.err)
	}
	if len(out.result.Pending.Steer) != 1 || out.result.Pending.Steer[0].Text() != "来不及处理" {
		t.Fatalf("messages taken but not injected should be returned as pending: %+v", out.result.Pending)
	}
	if got := sessionRoles(saved(t, store, "s")); got != "user,assistant,tool" {
		t.Fatalf("messages not injected should not be stored: %s", got)
	}
}

type assistantConverter struct{ DefaultConverter }

func (c assistantConverter) ToChatMessages(ctx context.Context, messages []session.Message) ([]chat.Message, error) {
	out, err := c.DefaultConverter.ToChatMessages(ctx, messages)
	// Only change queued messages: converted on their own they are a single user message.
	if err == nil && len(out) == 1 && out[0].TextContent() == "转向" {
		out[0].Role = chat.RoleAssistant
	}
	return out, err
}

func TestQueuedMessagesMustConvertToUserMessages(t *testing.T) {
	client := newGatedClient(lookupThenAnswer("不应到达")...)
	r, _ := newRunner(t, client, func(c *Config) { c.Converter = assistantConverter{} })
	done := runAsync(r, "s", "开始")
	<-client.started
	_ = r.Current("s").Steer(Text("转向"))
	close(client.release)
	if out := <-done; out.err == nil || !strings.Contains(out.err.Error(), "only user messages are allowed") {
		t.Fatalf("should fail when the converter turns queued messages into another role: %v", out.err)
	}
}

const queuedText = "排队的消息"

func isQueued(m session.Message) bool { return m.Text() == queuedText }

func TestMessagesNotInjectedReturnToTheirQueue(t *testing.T) {
	nothing := func() ([]chat.Message, error) { return nil, nil }
	tests := []struct {
		name     string
		convert  func() ([]chat.Message, error)
		fail     bool
		maxTurns int
		writes   int32
	}{
		{name: "turn limit", maxTurns: 1},
		{name: "conversion fails", convert: func() ([]chat.Message, error) { return nil, errors.New("转换失败") }},
		{name: "converted to another role", convert: func() ([]chat.Message, error) {
			return []chat.Message{{Role: chat.RoleAssistant, Content: []chat.ContentBlock{chat.Text("x")}}}, nil
		}},
		// The write is not tried again, which would store the message twice.
		{name: "store fails on injection", fail: true, writes: 1},
		{name: "store fails on a message converted to nothing", convert: nothing, fail: true, writes: 1},
	}
	for _, tt := range tests {
		for _, followUp := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/followUp=%v", tt.name, followUp), func(t *testing.T) {
				client := newGatedClient(chattest.Say("一"), chattest.Say("二"))
				store := &faultyStore{MemoryStore: session.NewMemoryStore(), match: isQueued, fail: tt.fail, written: true}
				r, _ := newRunner(t, client, func(c *Config) {
					c.Store, c.Converter, c.Agent.MaxTurns = store, matchConverter{isQueued, tt.convert}, tt.maxTurns
				})
				run, err := r.Start(bg, "s", Text("开始"))
				if err != nil {
					t.Fatal(err)
				}
				<-client.started
				enqueue := run.Steer
				if followUp {
					enqueue = run.FollowUp
				}
				if err := enqueue(Text(queuedText)); err != nil {
					t.Fatal(err)
				}
				close(client.release)
				result, err := run.Wait(bg)
				if err == nil {
					t.Fatal("the run should fail")
				}
				back, other := result.Pending.Steer, result.Pending.FollowUp
				if followUp {
					back, other = other, back
				}
				if len(back) != 1 || !isQueued(back[0]) || len(other) != 0 {
					t.Fatalf("the message should come back in the queue it was sent to: %+v", result.Pending)
				}
				if got := store.appends.Load(); got != tt.writes {
					t.Fatalf("writes of the message: got %d, want %d", got, tt.writes)
				}
			})
		}
	}
}
