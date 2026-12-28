package runner

import (
	"context"
	"strings"
	"testing"

	"github.com/coldcoder126/rein/agent"
	"github.com/coldcoder126/rein/chat"
	"github.com/coldcoder126/rein/chat/chattest"
	"github.com/coldcoder126/rein/session"
)

func TestEventsComeInOrder(t *testing.T) {
	client := newClient(lookupThenAnswer("完成")...)
	r, _ := newRunner(t, client)
	var order []string
	result, err := stream(r, bg, "s", Text("开始"), func(event Event) {
		switch {
		case event.Type == EventMessageSaved && event.Message.Type == session.TypeAssistant:
			order = append(order, "saved")
		case event.Type == EventAgentEvent && event.AgentEvent.Type == agent.EventMessageEnd && event.AgentEvent.Message.Role == chat.RoleAssistant:
			order = append(order, "agent_end")
		case event.Type == EventRunStart || event.Type == EventRunEnd:
			order = append(order, string(event.Type))
		}
		if event.SessionID != "s" || event.RunID == "" {
			t.Errorf("events should carry the session and run IDs: %+v", event)
		}
	})
	if err != nil || result == nil || result.Final.Text() != "完成" {
		t.Fatalf("run_end should carry the run result: %+v %v", result, err)
	}
	if got := strings.Join(order, ","); got != "run_start,saved,agent_end,saved,agent_end,run_end" {
		t.Fatalf("message_saved should come before the corresponding agent event: %s", got)
	}
}

func TestEventsAndSubscribeReplayToEveryReceiver(t *testing.T) {
	reply := func(_ context.Context, b *chat.Builder) {
		b.TextDelta("你")
		b.TextDelta("好")
		b.Done(chat.StopReasonStop)
	}
	client := newGatedClient(reply, chattest.Say("再见"))
	r, _ := newRunner(t, client)
	run, err := r.Start(bg, "s", Text("开始"))
	if err != nil {
		t.Fatal(err)
	}
	<-client.started
	// A view attaching mid-run gets the run from its start, then the later runs of the session.
	ctx, cancel := context.WithCancel(bg)
	followed := make(chan Event, 100)
	go func() {
		for event := range r.Subscribe(ctx, "s") {
			followed <- event
		}
		close(followed)
	}()
	attached := <-followed // make sure the view attached before the run ends
	close(client.release)

	var live, replayed []Event
	for event := range run.Events(bg) {
		live = append(live, event)
	}
	for event := range run.Events(bg) {
		replayed = append(replayed, event)
	}
	if len(live) == 0 || len(replayed) != len(live) || replayed[0].Type != EventRunStart || replayed[len(replayed)-1].Type != EventRunEnd {
		t.Fatalf("every receiver should get the whole run: live=%d replayed=%d", len(live), len(replayed))
	}
	var text string
	var updates, snapshots int
	for _, event := range replayed {
		text += event.TextDelta()
		if ae := event.AgentEvent; ae != nil && ae.Type == agent.EventMessageUpdate {
			updates++
			if ae.Message != nil {
				snapshots++
			}
		}
	}
	if text != "你好" || updates < 2 || snapshots != 1 {
		t.Fatalf("a replay should keep every delta and only the latest snapshot: %q updates=%d snapshots=%d", text, updates, snapshots)
	}

	next := func(events ...Event) []Event {
		for event := range followed {
			events = append(events, event)
			if event.Type == EventRunEnd {
				break
			}
		}
		return events
	}
	if first := next(attached); len(first) != len(live) || first[0].RunID != run.ID() {
		t.Fatalf("Subscribe should replay the run in progress from its start: %d events", len(first))
	}
	second, err := stream(r, bg, "s", Text("再来"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if events := next(); len(events) == 0 || events[0].Type != EventRunStart || events[0].RunID != second.RunID {
		t.Fatalf("Subscribe should follow the next run of the session: %+v", events)
	}
	cancel()
	for range followed {
	}
	r.mu.Lock()
	following := len(r.followers)
	r.mu.Unlock()
	if following != 0 {
		t.Fatalf("a canceled Subscribe should stop following: %d", following)
	}
}

func TestSubscribeMissesNoRunWhileReceiverIsBusy(t *testing.T) {
	client := newGatedClient(chattest.Say("一"), chattest.Say("二"))
	r, _ := newRunner(t, client)
	first, err := r.Start(bg, "s", Text("开始"))
	if err != nil {
		t.Fatal(err)
	}
	<-client.started
	ctx, cancel := context.WithCancel(bg)
	defer cancel()
	followed := make(chan Event) // unbuffered: the receiver is busy until the test reads
	go func() {
		for event := range r.Subscribe(ctx, "s") {
			followed <- event
		}
	}()
	<-followed
	// Both runs start and end while the receiver is still stuck on the first event it handed over.
	close(client.release)
	if _, err := first.Wait(bg); err != nil {
		t.Fatal(err)
	}
	second, err := runSync(r, bg, "s", Text("再来"))
	if err != nil {
		t.Fatal(err)
	}
	var ends []string
	for len(ends) < 2 {
		if event := <-followed; event.Type == EventRunEnd {
			ends = append(ends, event.RunID)
		}
	}
	if ends[0] != first.ID() || ends[1] != second.RunID {
		t.Fatalf("Subscribe should hand over every run in order: %v", ends)
	}
}

func TestEventsStopWhenContextIsDone(t *testing.T) {
	r, _ := newRunner(t, newClient(chattest.Say("一")))
	run, err := r.Start(bg, "s", Text("开始"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := run.Wait(bg); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(bg)
	defer cancel()
	n := 0
	for range run.Events(ctx) {
		if n++; n == 2 {
			cancel()
		}
	}
	if n != 2 {
		t.Fatalf("no event should follow the cancellation, even when more are recorded: %d", n)
	}
}

func TestEventTextDelta(t *testing.T) {
	r, _ := newRunner(t, newClient(chattest.Say("你好")))
	var text string
	if _, err := stream(r, bg, "s", Text("hi"), func(event Event) { text += event.TextDelta() + event.ThinkingDelta() }); err != nil {
		t.Fatal(err)
	}
	if text != "你好" {
		t.Fatalf("should get the text delta directly from the event: %q", text)
	}
}
