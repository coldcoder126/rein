package runner

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/coldcoder126/rein/chat"
	"github.com/coldcoder126/rein/session"
	"github.com/coldcoder126/rein/tool"
)

// DeliverTaskResult sends the final result of a task this Runner is not running back to its session, as if the task had just ended:
// it is injected into the session's run, starts a run per Config.TaskWake, or is written to history. It is for tasks the business
// layer tracked with OnTaskStarted and OnTaskFinished that a restart cut off: deliver them as TaskFailed with the reason in Error,
// so the session does not wait for them forever. OnTaskFinished is not called. It returns ErrClosed after Shutdown.
// The delivery is empty whenever an error is returned. After a store error the result may be in history all the same, so check there
// before sending it again.
func (r *Runner) DeliverTaskResult(ctx context.Context, t tool.Task) (TaskResultDelivery, error) {
	if t.ID == "" || t.SessionID == "" {
		return "", errors.New("runner: the task needs an ID and a SessionID")
	}
	if t.Status == tool.TaskRunning || t.Status == "" {
		return "", fmt.Errorf("runner: task %s has no final status", t.ID)
	}
	r.mu.Lock()
	switch {
	case r.closed:
		r.mu.Unlock()
		return "", ErrClosed
	case r.tasks[t.ID] != nil:
		r.mu.Unlock()
		return "", fmt.Errorf("runner: task %s is still running here and delivers its own result", t.ID)
	}
	r.pending.Add(1)
	r.mu.Unlock()
	defer r.pending.Done()
	return r.deliverTaskResult(ctx, t)
}

// deliverTaskResult sends a task's result back to the session that spawned it as a notice and returns how it was delivered:
// while the session runs, the notice is queued until the run injects it or stores it while finishing;
// while the session is idle, the notice starts a run when TaskWake asks for one (never after Shutdown), or else the session is occupied briefly and the notice is written to history.
// The delivery is empty when the result could not be stored.
func (r *Runner) deliverTaskResult(ctx context.Context, t tool.Task) (delivery TaskResultDelivery, err error) {
	defer func() {
		if err != nil {
			delivery = ""
		}
	}()
	msg := taskNotice(t)
	sessionID := t.SessionID
	ctx = context.WithoutCancel(ctx)
	options, wake := r.wakeOptions(ctx, t)
	for {
		r.mu.Lock()
		h := r.active[sessionID]
		switch {
		case h == nil && wake && !r.closed:
			runCtx, cancel := context.WithCancel(ctx)
			run := r.occupy(sessionID, cancel, false)
			r.mu.Unlock()
			// The result counts as delivered once the run has stored it, so a failure to store it is reported like any other.
			stored := make(chan error, 1)
			options.notice, options.stored = &msg, stored
			go r.drive(ctx, runCtx, run, nil, options)
			return ResultStartedRun, <-stored
		case h == nil:
			// While it is occupied new runs wait for it, and other senders wait for it to be released.
			hold := r.occupy(sessionID, func() {}, true)
			hold.writesTaskResult = true
			r.mu.Unlock()
			_, err := r.occupation(ctx, hold, r.agent.Model, func(st *runState) error { return st.save(ctx, msg) })
			return ResultSavedToHistory, err
		case !h.ending:
			ch := make(chan taskDelivery, 1)
			h.notices = append(h.notices, msg)
			if h.delivered == nil {
				h.delivered = make(map[string]chan taskDelivery)
			}
			h.delivered[msg.ID] = ch
			r.mu.Unlock()
			d := <-ch
			return d.delivery, d.err
		default:
			// The run is finishing and no longer accepts notices: wait for it to end, then write to history instead.
			r.mu.Unlock()
			<-h.done
		}
	}
}

// wakeOptions asks TaskWake whether the task's result should start a run, and with which options.
// Without a model there is nothing to wake, and the result is written to history instead.
func (r *Runner) wakeOptions(ctx context.Context, t tool.Task) (runOptions, bool) {
	if r.taskWake == nil {
		return runOptions{}, false
	}
	opts, wake := r.taskWake(ctx, t)
	options := newRunOptions(opts)
	return options, wake && r.model(options.model) != nil
}

// taskDelivery is the outcome of sending a task's result through a run; err means it could not be stored.
type taskDelivery struct {
	delivery TaskResultDelivery
	err      error
}

// notifyDelivered tells waiting tasks how their results were delivered. The caller must hold Runner.mu.
// When messages is empty, every task still waiting is told.
func (h *Run) notifyDelivered(d taskDelivery, messages []session.Message) {
	if messages == nil {
		for id, ch := range h.delivered {
			ch <- d
			delete(h.delivered, id)
		}
		return
	}
	for _, msg := range messages {
		if ch := h.delivered[msg.ID]; ch != nil {
			ch <- d
			delete(h.delivered, msg.ID)
		}
	}
}

// taskNotice turns a task's result into the notice sent back to the session: visible to the model, hidden from the user by default, with the task's final snapshot as Details.
func taskNotice(t tool.Task) session.Message {
	var body strings.Builder
	fmt.Fprintf(&body, "<task_result id=\"%s\" type=\"%s\" status=\"%s\" description=\"%s\">\n",
		xmlEscape(t.ID), xmlEscape(t.Type), t.Status, xmlEscape(t.Description))
	if t.Error != "" {
		fmt.Fprintf(&body, "error: %s\n\n", t.Error)
	}
	if t.Result != "" {
		body.WriteString(t.Result + "\n")
	}
	body.WriteString("</task_result>")
	msg := session.UserMessage([]chat.ContentBlock{chat.Text(body.String())}, t)
	msg.ID = newID("msg")
	msg.SessionID = t.SessionID
	msg.Visible, msg.Source, msg.Kind = false, session.SourceSystem, session.KindTaskResult
	return msg
}
