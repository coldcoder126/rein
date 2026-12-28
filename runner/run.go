package runner

import (
	"context"
	"slices"
	"time"

	"github.com/coldcoder126/rein/agent"
	"github.com/coldcoder126/rein/chat"
	"github.com/coldcoder126/rein/session"
	"github.com/coldcoder126/rein/tool"
)

// Result is the result of a run. It is still valid when Run.Wait returns an error and contains the messages produced so far.
type Result struct {
	SessionID string
	RunID     string
	// Status is how the run ended; it is StatusFailed when infrastructure such as the store fails.
	Status agent.Status
	// Messages are all messages stored by this run, and Final is the last assistant message.
	Messages []session.Message
	Final    *session.Message
	// Usage includes the tokens consumed by model calls, inside tools and generating summaries.
	Usage chat.Usage
	// Pending are the steer / follow-up messages not yet injected when the run ended, each in the queue it was sent to.
	// They did not enter history, except that a store failing to write them may have kept some: when the run ended with
	// a store error, check the history before sending them again.
	// Messages taken by Abort are returned by Abort, not here.
	Pending Queue
}

// Start processes one user input in a session: it occupies the session, stores the input, loads the history and drives the Agent
// to the end in the background, returning as soon as the run has started. The session is created if it does not exist;
// an empty sessionID generates a new one, see Run.SessionID. It returns ErrBusy at once when the session already has a run in progress
// (a background task's result being written to history is waited for instead), and an error when neither WithModel nor Agent.Model gives a model.
//
// The run keeps ctx's values but not its cancellation, so it goes on after the caller returns or a client disconnects;
// stop it with Abort. Watch it with Run.Events or Subscribe and get its result with Run.Wait.
//
// An empty in (Input{}) appends no new input and continues from the existing history, for example to wake the main Agent after a background
// task's result was written to history (see Config.TaskWake to have the Runner do this); the history must then end with a user-side message or a tool result.
func (r *Runner) Start(ctx context.Context, sessionID string, in Input, opts ...RunOption) (*Run, error) {
	var content []chat.ContentBlock
	if len(in.Content) > 0 {
		var err error
		if content, err = in.blocks(); err != nil {
			return nil, err
		}
	}
	options := newRunOptions(opts)
	if r.model(options.model) == nil {
		return nil, errNoModel
	}
	if sessionID == "" {
		sessionID = newID("session")
	}
	ctx = context.WithoutCancel(ctx)
	runCtx, cancel := context.WithCancel(ctx)
	run, err := r.acquire(sessionID, cancel, false)
	if err != nil {
		cancel()
		return nil, err
	}
	go r.drive(ctx, runCtx, run, content, options)
	return run, nil
}

// drive runs an occupied session's run to the end and frees the session.
func (r *Runner) drive(ctx, runCtx context.Context, run *Run, content []chat.ContentBlock, options runOptions) {
	run.result, run.err = r.process(ctx, runCtx, run, content, options)
	r.release(run.sessionID, run)
}

// ID returns the run ID, which every message stored by the run carries.
func (run *Run) ID() string { return run.id }

// SessionID returns the ID of the session the run belongs to.
func (run *Run) SessionID() string { return run.sessionID }

// Wait waits for the run to end and returns its result. When the model fails, the run is aborted or the turn limit is reached,
// a non-nil error is returned and Result is still valid: Status gives the end status and Messages the messages produced and stored so far.
// ctx only bounds the waiting and does not stop the run. Once Wait returns, the session is free for the next run.
func (run *Run) Wait(ctx context.Context) (*Result, error) {
	select {
	case <-run.done:
		return run.result, run.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// process drives one run on the run's goroutine. ctx carries the caller's values without cancellation and is used for the work
// that must finish anyway; runCtx is canceled by Abort.
func (r *Runner) process(ctx, runCtx context.Context, run *Run, content []chat.ContentBlock, options runOptions) (*Result, error) {
	st := r.newRunState(run, r.model(options.model), options.parent)
	st.emit(Event{Type: EventRunStart})
	err := st.execute(runCtx, content, options)
	if saveErr := st.finishQueues(ctx); saveErr != nil && err == nil {
		err, st.result.Status = saveErr, agent.StatusFailed
	}
	if st.result.Status == "" {
		st.result.Status = agent.StatusFailed
	}
	st.emit(Event{Type: EventRunEnd, Result: st.result})
	return st.result, err
}

// occupation drives an occupation that does not run the Agent (manual compaction, writing a task result) on the caller's goroutine:
// it records run_start, does work, ends with run_end and the Result, and frees the session.
func (r *Runner) occupation(ctx context.Context, run *Run, model chat.Client, work func(st *runState) error) (*Result, error) {
	st := r.newRunState(run, model, nil)
	st.emit(Event{Type: EventRunStart})
	err := work(st)
	switch {
	case err == nil:
		st.result.Status = agent.StatusCompleted
	case ctx.Err() != nil:
		st.result.Status = agent.StatusAborted
	default:
		st.result.Status = agent.StatusFailed
	}
	st.emit(Event{Type: EventRunEnd, Result: st.result})
	run.result, run.err = st.result, err
	r.release(run.sessionID, run)
	return st.result, err
}

// newRunState creates the state of a run on the given model. A non-nil parent is the run that started it as a sub-task.
func (r *Runner) newRunState(run *Run, model chat.Client, parent *tool.RunInfo) *runState {
	info := tool.RunInfo{SessionID: run.sessionID, RunID: run.id, RootSessionID: run.sessionID}
	if parent != nil {
		info.ParentSessionID, info.RootSessionID = parent.SessionID, parent.RootSessionID
	}
	return &runState{r: r, run: run, info: info, model: model, result: &Result{SessionID: run.sessionID, RunID: run.id}}
}

// runState is the private state of a run, only accessed on the run's goroutine, so it needs no lock.
// It connects the Agent run to the session: the callbacks given to the Agent (storing, taking queues, compaction, background tasks) hang off it.
// The part shared with others is in run and requires Runner.mu.
type runState struct {
	r    *Runner
	run  *Run
	info tool.RunInfo
	// model is the model of this run: the one given by WithModel, or Agent.Model.
	model  chat.Client
	result *Result
	// batches are messages taken from the queues and waiting for the Agent to inject them. They are stored when actually injected,
	// so messages that were canceled or never injected because the turns ran out do not enter history. There are two exceptions:
	// messages the converter turns into nothing are stored at once, and task results not injected are stored when the run ends.
	batches []injectBatch
	// runContext is the run-scoped context of this run, merged again whenever the history is rebuilt mid-run,
	// before the message with the ID contextBefore (see mergeRunContext).
	runContext    []session.Message
	contextBefore string
	// history are the session's messages as loaded from the store on first use (see messages) plus those this run stored since.
	// While a session is occupied its run is the only writer, so the store is read once per run.
	history []session.Message
	loaded  bool
	// recovered means this run has already recovered from one context overflow; another overflow is not compacted and retried.
	recovered bool
}

// storeInput creates the session and stores the input of the run: its persistent context, the notice that woke it and the user message.
func (st *runState) storeInput(ctx context.Context, content []chat.ContentBlock, options runOptions) error {
	r := st.r
	// Like save, creating the session ignores the run's cancellation: a run aborted at once still stores its input.
	if err := r.store.EnsureSession(context.WithoutCancel(ctx), session.Session{ID: st.info.SessionID, ParentID: st.info.ParentSessionID, CreatedAt: time.Now()}); err != nil {
		return err
	}
	var initial []session.Message
	for _, input := range options.context {
		msg := input.message()
		if msg.Scope == session.ScopePersistent {
			initial = append(initial, msg)
		} else {
			st.runContext = append(st.runContext, msg)
		}
	}
	if options.notice != nil {
		initial = append(initial, *options.notice)
	}
	if len(content) > 0 {
		user := session.UserMessage(content, options.details)
		// The context stored ahead of the input is part of it: forking before the input leaves both out.
		if len(initial) > 0 {
			initial[0].ID = newID("msg")
			user.InputStartID = initial[0].ID
		}
		initial = append(initial, user)
	}
	return st.save(ctx, initial...)
}

func (st *runState) execute(ctx context.Context, content []chat.ContentBlock, options runOptions) error {
	r := st.r
	err := st.storeInput(ctx, content, options)
	if options.stored != nil {
		options.stored <- err
	}
	if err != nil {
		return err
	}

	// Middlewares from outside in: the runtime's, the Agent's own, and this run's history compaction, which also checks before the first turn.
	// The Agent definition is shared, so the runtime middlewares are attached to a copy.
	a := *r.agent
	a.Middlewares = slices.Concat(r.middlewares, a.Middlewares)
	in := agent.Input{
		RunInfo:     st.info,
		Model:       st.model,
		Emit:        st.handleAgentEvent,
		Middlewares: []agent.Middleware{{WrapTurn: st.wrapTurn}},
		// Task result notices are taken in two places: those arriving between turns are injected in the next turn, and those arriving when the loop would end make it run one more turn.
		Steering: func(ctx context.Context) ([]chat.Message, error) {
			return st.drain(ctx, false)
		},
		FollowUp: func(ctx context.Context) ([]chat.Message, error) {
			return st.drain(ctx, true)
		},
	}

	ctx = st.services(ctx)
	messages, err := st.buildMessages(ctx)
	if err != nil {
		return err
	}
	in.Messages = messages
	result, err := a.Run(ctx, in)
	if result != nil {
		st.result.Usage = st.result.Usage.Add(result.Usage)
		st.result.Status = result.Status
	}
	return err
}

func (st *runState) handleAgentEvent(ctx context.Context, event agent.Event) error {
	if event.Type == agent.EventMessageEnd && event.Message != nil {
		switch event.Message.Role {
		case chat.RoleAssistant, chat.RoleTool:
			if err := st.save(ctx, session.FromChat(*event.Message)); err != nil {
				return err
			}
		case chat.RoleUser:
			// The Agent injected a queued message: only now is the corresponding batch of session messages stored, and task results in it count as delivered.
			if len(st.batches) > 0 {
				batch := &st.batches[0]
				if !batch.saved {
					if err := st.saveBatch(ctx, batch, ResultInjectedIntoRun); err != nil {
						return err
					}
				}
				if batch.remaining--; batch.remaining <= 0 {
					st.batches = st.batches[1:]
				}
			}
		}
	}
	st.emit(Event{Type: EventAgentEvent, AgentEvent: &event})
	return nil
}

// services adds what the Runner provides to the Agent through ctx. Background tasks spawned by the main run are executed by the Runner,
// and each sub-agent task runs in a session of its own. Sub-tasks cannot spawn background tasks: their ctx inherits from the parent run,
// so the parent session's task manager must be removed explicitly.
func (st *runState) services(ctx context.Context) context.Context {
	if st.info.ParentSessionID != "" {
		return tool.WithTaskManager(ctx, nil)
	}
	ctx = tool.WithTaskManager(ctx, sessionTaskManager{st.r, st.info.SessionID})
	return agent.WithSubAgentExecutor(ctx, subAgentExecutor{st.r})
}

// buildMessages loads the history from the store and converts it into model-visible messages, applying the latest summary and merging this run's context.
func (st *runState) buildMessages(ctx context.Context) ([]chat.Message, error) {
	all, err := st.messages(ctx)
	if err != nil {
		return nil, err
	}
	messages, _ := effectiveMessages(all)
	return st.chatMessages(ctx, messages, true)
}

// messages returns the session's messages that can still enter the model context: everything, or with a session.TailLister
// store only what the latest compaction left. The store is read on the first call; later calls return that plus the messages
// this run stored since. The result is shared and must not be modified.
func (st *runState) messages(ctx context.Context) ([]session.Message, error) {
	if st.loaded {
		return st.history, nil
	}
	var err error
	if tail, ok := st.r.store.(session.TailLister); ok {
		st.history, err = tail.ListTail(ctx, st.info.SessionID)
	} else {
		st.history, err = st.r.store.ListMessages(ctx, st.info.SessionID)
	}
	if err != nil {
		return nil, err
	}
	st.loaded = true
	return st.history, nil
}

// chatMessages converts effective session messages into model-visible messages, merging this run's context when withContext is set.
// The same messages always convert to the same result, so a conversation rebuilt from the store matches what the model was sent.
func (st *runState) chatMessages(ctx context.Context, messages []session.Message, withContext bool) ([]chat.Message, error) {
	if withContext {
		messages = st.mergeRunContext(messages)
	}
	out, err := st.r.converter.ToChatMessages(ctx, messages)
	if err != nil {
		return nil, err
	}
	// A failed or canceled assistant message at the end is not replayed to the model; once it is removed the history ends with a user message or a tool result,
	// which is needed to continue after compacting on overflow.
	for n := len(out); n > 0; n = len(out) {
		last := out[n-1]
		if last.Role != chat.RoleAssistant || (last.StopReason != chat.StopReasonError && last.StopReason != chat.StopReasonAborted) {
			break
		}
		out = out[:n-1]
	}
	return out, nil
}

// mergeRunContext inserts the run-scoped context where the run first placed it: before the last user message when the run started,
// so it merges with the user input into one model message. Later rebuilds keep that place even after steering adds user messages;
// when compaction has summarized that message away, the context goes right after the summary.
func (st *runState) mergeRunContext(messages []session.Message) []session.Message {
	if len(st.runContext) == 0 {
		return messages
	}
	insertAt := -1
	if st.contextBefore == "" {
		insertAt = len(messages)
		for i := len(messages) - 1; i >= 0; i-- {
			if messages[i].Type == session.TypeUser {
				insertAt = i
				st.contextBefore = messages[i].ID
				break
			}
		}
	} else {
		insertAt = slices.IndexFunc(messages, func(m session.Message) bool { return m.ID == st.contextBefore })
	}
	if insertAt < 0 {
		insertAt = 0
		if len(messages) > 0 && messages[0].Type == session.TypeSummary {
			insertAt = 1
		}
	}
	out := make([]session.Message, 0, len(messages)+len(st.runContext))
	out = append(out, messages[:insertAt]...)
	out = append(out, session.CloneMessages(st.runContext)...)
	return append(out, messages[insertAt:]...)
}

// save writes messages to the store and adds them to the run result. message_saved is emitted only after they are stored.
func (st *runState) save(ctx context.Context, messages ...session.Message) error {
	if len(messages) == 0 {
		return nil
	}
	// Messages already produced must still be written after the run is canceled (such as a half-generated assistant message), so storing ignores cancellation.
	ctx = context.WithoutCancel(ctx)
	now := time.Now()
	for i := range messages {
		if messages[i].ID == "" {
			messages[i].ID = newID("msg")
		}
		messages[i].SessionID = st.info.SessionID
		messages[i].RunID = st.info.RunID
		if messages[i].Scope == "" {
			messages[i].Scope = session.ScopePersistent
		}
		if messages[i].CreatedAt.IsZero() {
			messages[i].CreatedAt = now
		}
	}
	if err := st.r.store.AppendMessages(ctx, st.info.SessionID, messages...); err != nil {
		return err
	}
	if st.loaded {
		st.history = append(st.history, messages...)
	}
	for _, msg := range messages {
		msg := msg.Clone()
		st.result.Messages = append(st.result.Messages, msg)
		if msg.Type == session.TypeAssistant {
			st.result.Final = &msg
		}
		st.emit(Event{Type: EventMessageSaved, Message: &msg})
		if msg.Type == session.TypeSummary {
			st.emit(Event{Type: EventCompaction, Message: &msg})
		}
	}
	return nil
}
