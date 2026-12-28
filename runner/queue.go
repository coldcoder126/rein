package runner

import (
	"context"
	"fmt"
	"slices"

	"github.com/coldcoder126/rein/chat"
	"github.com/coldcoder126/rein/session"
)

// Steer interjects mid-run: the message is injected after the current turn's tools finish and before the next model call,
// to correct or add to the task in progress. It never interrupts tools that are executing.
// It returns ErrNotRunning once the run is finishing, and for occupations that do not run the Agent (compaction, task results).
func (run *Run) Steer(in Input) error {
	return run.enqueue(in, &run.steer)
}

// FollowUp queues a follow-up message, injected when the model gives its final reply and the run would end; the current task is not affected.
// It returns ErrNotRunning in the same cases as Steer.
func (run *Run) FollowUp(in Input) error {
	return run.enqueue(in, &run.followUp)
}

// Abort cancels the run and returns the queued messages not yet injected (they do not enter history); it returns an empty queue
// once the run has ended. It does not wait for the run to end; call Wait for that.
func (run *Run) Abort() Queue {
	run.r.mu.Lock()
	defer run.r.mu.Unlock()
	if run.finished {
		return Queue{}
	}
	run.queueChanged = true
	run.cancel()
	return run.drainQueues()
}

// enqueue adds a message to queue, a field of run that is only read and written while holding Runner.mu.
func (run *Run) enqueue(in Input, queue *[]session.Message) error {
	content, err := in.blocks()
	if err != nil {
		return err
	}
	msg := session.UserMessage(content, nil)
	msg.SessionID = run.sessionID

	run.r.mu.Lock()
	defer run.r.mu.Unlock()
	// Messages queued after the run started finishing are no longer injected.
	if run.ending {
		return ErrNotRunning
	}
	*queue = append(*queue, msg)
	run.queueChanged = true
	return nil
}

// drainQueues takes every message from both queues; the caller must hold Runner.mu.
func (run *Run) drainQueues() Queue {
	q := Queue{Steer: run.steer, FollowUp: run.followUp}
	run.steer, run.followUp = nil, nil
	return q
}

// injectBatch is a batch of messages taken from the queues, see runState.batches.
type injectBatch struct {
	messages []session.Message
	// followUp means its messages other than task results are follow-ups rather than steer messages.
	followUp bool
	// remaining is how many model messages this batch converts to (consecutive user messages are merged).
	remaining int
	saved     bool
}

// drain takes all task result notices, then all steer messages, or follow-up messages with followUp, converts them into chat
// messages and records them as a batch for the Agent to inject.
func (st *runState) drain(ctx context.Context, followUp bool) ([]chat.Message, error) {
	st.r.mu.Lock()
	queue := &st.run.steer
	if followUp {
		queue = &st.run.followUp
	}
	// The notices are not part of queue_update, so taking them does not count as a queue change.
	st.run.queueChanged = st.run.queueChanged || len(*queue) > 0
	messages := append(st.run.notices, *queue...)
	st.run.notices, *queue = nil, nil
	st.r.mu.Unlock()
	if len(messages) == 0 {
		return nil, nil
	}
	// Recorded before the conversion, so when that fails finishQueues still handles the messages.
	st.batches = append(st.batches, injectBatch{messages: messages, followUp: followUp})
	batch := &st.batches[len(st.batches)-1]
	converted, err := st.r.converter.ToChatMessages(ctx, messages)
	if err != nil {
		return nil, err
	}
	if len(converted) == 0 {
		// The converter hides these messages from the model, so nothing will be injected: they go to history right away.
		if err := st.saveBatch(ctx, batch, ResultSavedToHistory); err != nil {
			return nil, err
		}
		st.batches = st.batches[:len(st.batches)-1]
		return nil, nil
	}
	for _, msg := range converted {
		if msg.Role != chat.RoleUser {
			return nil, fmt.Errorf("runner: MessageConverter turned a queued message into a %s message; only user messages are allowed", msg.Role)
		}
	}
	batch.remaining = len(converted)
	return converted, nil
}

// acceptInjected records that the Agent injected a queued message: only now is its batch of session messages stored, and task
// results in it count as delivered. The batch is done once all the messages it converted to are injected.
func (st *runState) acceptInjected(ctx context.Context) error {
	if len(st.batches) == 0 {
		return nil
	}
	batch := &st.batches[0]
	if !batch.saved {
		if err := st.saveBatch(ctx, batch, ResultInjectedIntoRun); err != nil {
			return err
		}
	}
	if batch.remaining--; batch.remaining <= 0 {
		st.batches = st.batches[1:]
	}
	return nil
}

// saveBatch stores a batch and tells the tasks whose results are in it. A failed write is not tried again, as the store may have
// kept some of the messages: the task results are reported as failed and leave the batch, while the other messages stay in it
// and go back to the caller in Result.Pending.
func (st *runState) saveBatch(ctx context.Context, batch *injectBatch, delivery TaskResultDelivery) error {
	err := st.save(ctx, batch.messages...)
	st.r.mu.Lock()
	st.run.notifyDelivered(taskDelivery{delivery, err}, batch.messages)
	st.r.mu.Unlock()
	if err != nil {
		batch.messages = slices.DeleteFunc(batch.messages, func(m session.Message) bool { return m.Kind == session.KindTaskResult })
		return err
	}
	batch.saved = true
	return nil
}

// finishQueues closes the queues when the run ends: steer and follow-up messages not injected go to Result.Pending, and task results
// not injected are stored, so the model sees them in the next run. Its error is that of storing them.
func (st *runState) finishQueues(ctx context.Context) error {
	st.r.mu.Lock()
	st.run.ending = true
	notices := st.run.notices
	st.run.notices = nil
	st.result.Pending = st.run.drainQueues()
	st.run.queueChanged = st.run.queueChanged || len(st.result.Pending.Steer)+len(st.result.Pending.FollowUp) > 0
	st.r.mu.Unlock()
	// Messages taken but not injected go before those still queued: steer and follow-up messages back to the caller, task results to history.
	var taken Queue
	var unseen []session.Message
	for _, batch := range st.batches {
		if batch.saved {
			continue
		}
		for _, msg := range batch.messages {
			switch {
			case msg.Kind == session.KindTaskResult:
				unseen = append(unseen, msg)
			case batch.followUp:
				taken.FollowUp = append(taken.FollowUp, msg)
			default:
				taken.Steer = append(taken.Steer, msg)
			}
		}
	}
	st.result.Pending.Steer = append(taken.Steer, st.result.Pending.Steer...)
	st.result.Pending.FollowUp = append(taken.FollowUp, st.result.Pending.FollowUp...)
	err := st.save(ctx, append(unseen, notices...)...)
	st.r.mu.Lock()
	st.run.notifyDelivered(taskDelivery{ResultSavedToHistory, err}, nil)
	st.r.mu.Unlock()
	return err
}
