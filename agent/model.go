package agent

import (
	"context"
	"errors"
	"iter"
	"maps"
	"strconv"

	"github.com/coldcoder126/rein/chat"
)

// streamAssistant calls the model once through WrapModel and returns the assistant message and the names of the tools actually offered to the model.
func (l *loop) streamAssistant(ctx context.Context, info TurnInfo) (chat.Message, map[string]bool, error) {
	turnIndex := info.TurnIndex
	req := l.request(turnIndex, l.messages)

	// Middlewares may rewrite the request's tools; the last request actually sent to the model wins, and the original request's tools apply when the model was not called.
	offered := toolNames(req.Tools)
	stream := chainModel(l.middlewares, info, func(ctx context.Context, req chat.Request) iter.Seq[chat.Event] {
		offered = toolNames(req.Tools)
		return l.agent.Model.Stream(ctx, req)
	})

	var final *chat.Message
	l.modelErr = nil
	for event := range stream(ctx, req) {
		// A snapshot later output does not change, safe to keep; Clone shares the content bytes, so one per event stays cheap.
		var snapshot chat.Message
		if event.Message != nil {
			snapshot = event.Message.Clone()
		}
		out := Event{Type: EventMessageUpdate, TurnIndex: turnIndex, Message: &snapshot}
		switch event.Type {
		case chat.EventStart:
			out.Type = EventMessageStart
		case chat.EventDone, chat.EventError:
			out.Type = EventMessageEnd
			final = &snapshot
			if event.Type == chat.EventError {
				l.modelErr = errorOf(event, snapshot)
			}
		default:
			assistantEvent := event
			assistantEvent.Message = &snapshot
			if event.ToolCall != nil {
				toolCall := *event.ToolCall
				assistantEvent.ToolCall = &toolCall
			}
			out.AssistantEvent = &assistantEvent
		}
		if err := l.emit(ctx, out); err != nil {
			return chat.Message{}, nil, err
		}
	}
	if final == nil {
		return chat.Message{}, nil, errors.New("agent: model stream ended before a terminal event")
	}
	return *final, offered, nil
}

// errorOf returns the typed error of an error event, rebuilt from the message when a middleware's event carries none.
func errorOf(event chat.Event, msg chat.Message) *chat.Error {
	if event.Err != nil {
		return chat.AsError(event.Err)
	}
	return &chat.Error{Kind: msg.ErrorKind, Message: msg.ErrorMessage}
}

// request builds the model request of a turn from the resolved system prompt and tools; turns and side calls share it,
// so a side call sends exactly what a turn would.
func (l *loop) request(turnIndex int, messages []chat.Message) chat.Request {
	req := chat.Request{
		Options:      l.agent.Options,
		SystemPrompt: l.instruction,
		Messages:     cloneMessages(messages),
		Tools:        make([]chat.ToolDef, 0, len(l.tools)),
	}
	for _, t := range l.tools {
		req.Tools = append(req.Tools, t.Def())
	}
	req.Metadata = maps.Clone(req.Metadata)
	if req.Metadata == nil {
		req.Metadata = make(map[string]string, 1)
	}
	req.Metadata["turn_index"] = strconv.Itoa(turnIndex)
	return req
}

// cloneMessages copies messages for middlewares to change, sharing only the read-only bytes; see chat.Message.Clone.
func cloneMessages(in []chat.Message) []chat.Message {
	out := make([]chat.Message, len(in))
	for i, msg := range in {
		out[i] = msg.Clone()
	}
	return out
}

func toolNames(defs []chat.ToolDef) map[string]bool {
	names := make(map[string]bool, len(defs))
	for _, def := range defs {
		names[def.Name] = true
	}
	return names
}
