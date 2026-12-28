package agent

import (
	"context"
	"sync"

	"github.com/coldcoder126/rein/chat"
	"github.com/coldcoder126/rein/tool"
)

// EventType is the type of an event during an Agent run.
type EventType string

const (
	EventAgentStart          EventType = "agent_start"
	EventAgentEnd            EventType = "agent_end"
	EventTurnStart           EventType = "turn_start"
	EventTurnEnd             EventType = "turn_end"
	EventMessageStart        EventType = "message_start"
	EventMessageUpdate       EventType = "message_update"
	EventMessageEnd          EventType = "message_end"
	EventToolExecutionStart  EventType = "tool_execution_start"
	EventToolExecutionUpdate EventType = "tool_execution_update"
	EventToolExecutionEnd    EventType = "tool_execution_end"
)

// Turn holds a turn's model response and its tool results. Messages injected at the start of a turn (steering, follow-up) are not here;
// they are emitted as message events with the same TurnIndex.
type Turn struct {
	Message     chat.Message
	ToolResults []chat.Message
}

// Event is a structured event emitted by the agent. What it points to is read-only: the run and its other events share it.
type Event struct {
	Type      EventType
	TurnIndex int
	// Message is a snapshot of the assistant or tool result message, safe to keep. It is a chat.Message.Clone of the
	// streaming message, so the bytes its blocks point to are shared and read-only, see chat.ContentBlock.
	Message *chat.Message
	// AssistantEvent is the model stream event carried by message_update; its Message matches the snapshot above.
	AssistantEvent *chat.Event
	ToolCall       *chat.ToolCall
	Update         *tool.Update
	Result         *tool.Result
	Turn           *Turn
	RunResult      *Result
	Err            error
}

// TextDelta returns the reply text delta of this event, or "" when it is not a text delta event.
func (e Event) TextDelta() string { return e.delta(chat.EventTextDelta) }

// ThinkingDelta returns the thinking text delta of this event, or "" when it is not a thinking delta event.
func (e Event) ThinkingDelta() string { return e.delta(chat.EventThinkingDelta) }

func (e Event) delta(kind chat.EventType) string {
	if e.AssistantEvent == nil || e.AssistantEvent.Type != kind {
		return ""
	}
	return e.AssistantEvent.Delta
}

// EventSink receives agent events. Returning an error stops the current run: no more events are emitted and no more tools start,
// tools already running are awaited, and Run returns the error.
type EventSink func(ctx context.Context, event Event) error

func (l *loop) emit(ctx context.Context, event Event) error {
	if l.in.Emit == nil {
		return nil
	}
	return l.in.Emit(ctx, event)
}

func (l *loop) emitMessage(ctx context.Context, turnIndex int, msg chat.Message) error {
	if err := l.emit(ctx, Event{Type: EventMessageStart, TurnIndex: turnIndex, Message: &msg}); err != nil {
		return err
	}
	return l.emit(ctx, Event{Type: EventMessageEnd, TurnIndex: turnIndex, Message: &msg})
}

// serializeEmit keeps the event handler from being called concurrently when tools run in parallel, and from being called again
// once it has failed: every later event returns the same error, so the run ends with it even when a tool or middleware drops it.
func (l *loop) serializeEmit() {
	if l.in.Emit == nil {
		return
	}
	sink := l.in.Emit
	var mu sync.Mutex
	l.in.Emit = func(ctx context.Context, event Event) error {
		mu.Lock()
		defer mu.Unlock()
		if err := l.emitErr.Load(); err != nil {
			return *err
		}
		err := sink(ctx, event)
		if err != nil {
			l.emitErr.Store(&err)
		}
		return err
	}
}
