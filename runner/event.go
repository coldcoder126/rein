package runner

import (
	"context"
	"iter"
	"slices"

	"github.com/coldcoder126/rein/agent"
	"github.com/coldcoder126/rein/session"
)

// EventType is the type of an event during a run.
type EventType string

const (
	EventRunStart EventType = "run_start"
	// EventRunEnd is the last event of a run and carries the run result.
	EventRunEnd EventType = "run_end"
	// EventMessageSaved is emitted after a message has been stored.
	EventMessageSaved EventType = "message_saved"
	// EventQueueUpdate is emitted when the queued messages change.
	EventQueueUpdate EventType = "queue_update"
	// EventAgentEvent forwards events of the Agent run (model stream, tool execution and so on).
	EventAgentEvent EventType = "agent_event"
	// EventCompaction is emitted after the history was compacted; Message is the stored summary message.
	EventCompaction EventType = "compaction"
)

// Queue holds the messages waiting to be injected.
type Queue struct {
	Steer    []session.Message
	FollowUp []session.Message
}

// Event is an event during a run.
type Event struct {
	Type      EventType
	SessionID string
	RunID     string

	Message    *session.Message
	AgentEvent *agent.Event
	Queue      *Queue
	// Result carries the run result on run_end.
	Result *Result
}

// TextDelta returns the reply text delta of this event, or "" when it is not a text delta event.
func (e Event) TextDelta() string {
	if e.AgentEvent == nil {
		return ""
	}
	return e.AgentEvent.TextDelta()
}

// ThinkingDelta returns the thinking text delta of this event, or "" when it is not a thinking delta event.
func (e Event) ThinkingDelta() string {
	if e.AgentEvent == nil {
		return ""
	}
	return e.AgentEvent.ThinkingDelta()
}

// Events returns the events of the run from the first one, then each new one as it happens, ending after run_end or when ctx is done.
// Any number of receivers can iterate, each at its own pace, and a slow receiver never holds up the run. Call Wait for the run's error.
//
// The events are kept in memory while the Run is referenced. To bound that, a replayed message_update keeps only its delta
// once a newer message_update exists (AgentEvent.Message is nil); message_end carries the complete message.
func (run *Run) Events(ctx context.Context) iter.Seq[Event] {
	return func(yield func(Event) bool) {
		mu := &run.r.mu
		for next := 0; ; {
			mu.Lock()
			batch := slices.Clone(run.events[next:])
			finished, wake := run.finished, run.wake
			mu.Unlock()
			for _, event := range batch {
				if ctx.Err() != nil || !yield(event) {
					return
				}
			}
			next += len(batch)
			if len(batch) > 0 {
				continue
			}
			if finished {
				return
			}
			select {
			case <-wake:
			case <-ctx.Done():
				return
			}
		}
	}
}

// Subscribe follows a session: it replays the events of the run in progress, if any, from its start, then hands over the events of
// that run and of every later run of the session in order, until ctx is done. While the session is idle it waits for the next run.
// No run is missed, even one that starts and ends while the receiver is still busy with the previous one.
// It suits views that attach to a session at any time, such as a page reopened in the middle of a reply; earlier runs are read from the store.
// It also ends once Shutdown has finished, after the session's last run.
func (r *Runner) Subscribe(ctx context.Context, sessionID string) iter.Seq[Event] {
	return func(yield func(Event) bool) {
		r.mu.Lock()
		f := r.followers[sessionID]
		if f == nil {
			f = &follower{latest: r.active[sessionID]}
			if f.latest == nil {
				// A placeholder for the session's last occupation, so that the next run links after it.
				f.latest = &Run{nextReady: make(chan struct{})}
			}
			r.followers[sessionID] = f
		}
		f.n++
		cur := f.latest
		inProgress := r.active[sessionID] == cur
		r.mu.Unlock()
		defer func() {
			r.mu.Lock()
			if f.n--; f.n == 0 {
				delete(r.followers, sessionID)
			}
			r.mu.Unlock()
		}()

		follow := func(run *Run) bool {
			for event := range run.Events(ctx) {
				if !yield(event) {
					return false
				}
			}
			return true
		}
		if inProgress && !follow(cur) {
			return
		}
		for {
			select {
			case <-cur.nextReady:
			case <-r.stopped:
				// No run starts after Shutdown has finished; one already linked is still followed.
				select {
				case <-cur.nextReady:
				default:
					return
				}
			case <-ctx.Done():
				return
			}
			if cur = cur.next; !follow(cur) {
				return
			}
		}
	}
}

// follower links the runs of a session while Subscribe calls follow it: latest is the session's most recent occupation, each Run links
// to the one after it, and n counts the followers so that the last one to leave removes it.
type follower struct {
	latest *Run
	n      int
}

// emit records an event in the run's log for its receivers. When the queues were changed by calls outside the run, a queue_update
// is recorded first, so every event is recorded in order by the run itself.
func (st *runState) emit(event Event) {
	st.r.mu.Lock()
	defer st.r.mu.Unlock()
	if st.run.queueChanged {
		st.run.queueChanged = false
		queue := &Queue{Steer: session.CloneMessages(st.run.steer), FollowUp: session.CloneMessages(st.run.followUp)}
		st.run.record(Event{Type: EventQueueUpdate, SessionID: st.info.SessionID, RunID: st.info.RunID, Queue: queue})
	}
	event.SessionID, event.RunID = st.info.SessionID, st.info.RunID
	st.run.record(event)
}

// record appends an event to the log and wakes the receivers. Only the latest message_update keeps its message snapshot:
// every snapshot holds the whole message so far, and keeping one per delta would grow quadratically with the reply.
// The caller must hold Runner.mu.
func (run *Run) record(event Event) {
	if event.AgentEvent != nil && event.AgentEvent.Type == agent.EventMessageUpdate {
		if i := run.lastUpdate; i >= 0 {
			run.events[i] = withoutSnapshot(run.events[i])
		}
		run.lastUpdate = len(run.events)
	}
	run.events = append(run.events, event)
	close(run.wake)
	run.wake = make(chan struct{})
}

// withoutSnapshot returns a copy of a message_update event without its message snapshot, keeping the delta.
// It copies rather than modifies, since receivers may still hold the original.
func withoutSnapshot(event Event) Event {
	ae := *event.AgentEvent
	ae.Message = nil
	if ae.AssistantEvent != nil {
		ce := *ae.AssistantEvent
		ce.Message = nil
		ae.AssistantEvent = &ce
	}
	event.AgentEvent = &ae
	return event
}
