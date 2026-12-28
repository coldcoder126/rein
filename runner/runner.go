// Package runner is the Agent runtime: it loads history by session ID, builds the context of each run, drives the Agent,
// persists messages, manages queued messages and history compaction, and runs in the background with events any number of receivers can follow.
//
// A Runner holds one Agent and one store and serves any number of sessions: different sessions can run concurrently,
// and each session has at most one run at a time. That guarantee only holds within one Runner instance: when several processes or
// instances share a store, the caller must ensure mutual exclusion per session (for example by routing a session to a fixed instance, or with a distributed lock). Who the Agent is (instructions, model, tools) is defined on agent.Agent,
// what is stored is defined in the session package, and the Runner only runs them.
package runner

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/coldcoder126/rein/agent"
	"github.com/coldcoder126/rein/chat"
	"github.com/coldcoder126/rein/session"
	"github.com/coldcoder126/rein/tool"
)

var (
	// ErrBusy means the session already has a run in progress.
	ErrBusy = errors.New("runner: session is busy")
	// ErrClosed means the Runner is shutting down or has shut down, see Runner.Shutdown.
	ErrClosed = errors.New("runner: closed")
	// ErrNotRunning means the run no longer takes queued messages: it is finishing or has ended, or it does not run the Agent.
	ErrNotRunning = errors.New("runner: run is not running")
	// ErrInvalidConfig means the Runner configuration is incomplete.
	ErrInvalidConfig = errors.New("runner: invalid config")

	errNoModel = errors.New("runner: no model: set Agent.Model or pass WithModel")
)

// Config is the configuration for creating a Runner.
type Config struct {
	// Agent is the Agent to run. Its Model may be nil when every run passes WithModel.
	// Do not modify it after handing it to the Runner: every run of every session reads this one definition without synchronization.
	Agent *agent.Agent
	// Store is the session store; an in-memory store is used when nil.
	Store session.Store
	// Converter converts session messages into model-visible messages; DefaultConverter is used when nil.
	Converter MessageConverter
	// Compactor is the history compaction strategy; SummaryCompactor with defaults is used when nil.
	// There is no compaction when the model declares no context limit (ModelInfo.MaxInputTokens is 0).
	Compactor Compactor
	// DisableCompaction turns compaction off.
	DisableCompaction bool
	// Middlewares are the runtime middlewares, applied to every run on this Runner, including the sub-agents it spawns.
	// Steps every Agent must go through rather than ones belonging to a particular Agent, such as approval, auditing and tracing, go here.
	// They wrap the Agent's own middlewares, so an Agent can only add its own behavior inside them; history compaction is innermost.
	Middlewares []agent.Middleware

	// The callbacks below track background tasks spawned by the Agent (sub-agents, background commands and so on). They are called synchronously
	// on the task's goroutine and must not block for long. task.Type tells the kind of task.

	// OnTaskStarted is called after a task starts running, exactly once per task and before the other callbacks.
	OnTaskStarted func(ctx context.Context, task tool.Task)
	// OnTaskProgressed is called every time a task reports progress, for live display. task is the snapshot with the progress merged;
	// for a sub-agent, update.Event is the Event of the run on the child session, the same as Run.Events hands out,
	// and for a background command update.Output is the new output.
	OnTaskProgressed func(ctx context.Context, task tool.Task, update tool.TaskUpdate)
	// OnTaskFinished is called after a task ends and its result has been sent back to the session that spawned it, exactly once per task and last.
	// When delivery is ResultSavedToHistory the main Agent has not seen the result yet; TaskWake lets the Runner wake it instead.
	// delivery is empty when the result could not be stored: task.Error then has the reason, and DeliverTaskResult can send it again.
	// The store may have kept it despite the error, so check the history first to avoid delivering it twice.
	OnTaskFinished func(ctx context.Context, task tool.Task, delivery TaskResultDelivery)

	// TaskWake decides whether a task's result starts a run when it reaches an idle session, and with which options (WithModel,
	// WithContext and so on; the options of the run that spawned the task are not carried over). The result is that run's input,
	// and results of other tasks ending meanwhile are injected into it. It is called for every finished task, on the task's
	// goroutine, before the session's state is known. The task counts as finished once that run has stored the result. Nil never wakes: results reaching an idle session are only written to history.
	TaskWake func(ctx context.Context, task tool.Task) (opts []RunOption, wake bool)
}

// TaskResultDelivery says how a background task's result was sent back to the session.
type TaskResultDelivery string

const (
	// ResultInjectedIntoRun means the session was running and the result was injected into that run, where the main Agent handles it.
	ResultInjectedIntoRun TaskResultDelivery = "injected_into_run"
	// ResultSavedToHistory means the session was idle and the result was only written to history; the main Agent has not seen it yet.
	ResultSavedToHistory TaskResultDelivery = "saved_to_history"
	// ResultStartedRun means the session was idle and TaskWake started a run with the result as its input.
	ResultStartedRun TaskResultDelivery = "started_run"
)

// Runner runs one Agent and serves many sessions. It is safe for concurrent use.
type Runner struct {
	agent     *agent.Agent
	store     session.Store
	converter MessageConverter
	compactor Compactor
	// middlewares are the runtime middlewares; the Runner for sub-agents uses the same set.
	middlewares []agent.Middleware

	onTaskStarted    func(context.Context, tool.Task)
	onTaskProgressed func(context.Context, tool.Task, tool.TaskUpdate)
	onTaskFinished   func(context.Context, tool.Task, TaskResultDelivery)
	taskWake         func(context.Context, tool.Task) ([]RunOption, bool)

	mu     sync.Mutex
	active map[string]*Run
	// followers track the runs of sessions that Subscribe calls follow, keyed by session ID.
	followers map[string]*follower
	// tasks are the background tasks spawned by sessions on this Runner whose results have not been delivered, keyed by task ID.
	tasks map[string]*task

	// closed refuses new runs, compactions, tasks and deliveries once Shutdown has been called.
	closed bool
	// pending counts the background tasks and the deliveries of DeliverTaskResult until they are done, OnTaskFinished included.
	// It is only incremented under mu while not closed, so Shutdown can wait for it.
	pending      sync.WaitGroup
	shutdownOnce sync.Once
	// stopped is closed once Shutdown has finished everything: tasks delivered and runs ended.
	stopped chan struct{}
}

// Run is one occupation of a session, the handle for everything about it: it runs in the background whether or not anyone watches it,
// Events replays its events from the start to any number of receivers, Wait waits for its result, and Steer, FollowUp and Abort act on it.
// Start returns it, and Current finds the one in progress by session ID.
//
// Besides runs of the Agent, manual compaction and writing a background task result to an idle session's history occupy the session too.
// They are Runs as well, with their own events (run_start, the stored messages, run_end) and Result, so every occupation looks the same.
// All fields are guarded by Runner.mu; the state private to the run's goroutine is in runState.
type Run struct {
	r         *Runner
	id        string
	sessionID string
	cancel    context.CancelFunc
	done      chan struct{}

	// events are every event of the run so far. Earlier message_update events have their message snapshots dropped
	// (see record), so the log grows with the deltas rather than with a full snapshot per delta.
	events []Event
	// lastUpdate is the index in events of the latest message_update that still carries its snapshot, -1 for none.
	lastUpdate int
	// wake is closed and replaced whenever events grow or the run finishes, waking Events receivers.
	wake     chan struct{}
	finished bool
	// result and err are set before done is closed.
	result *Result
	err    error
	// next is the session's following occupation, set while the session has followers; nextReady is closed once it is set.
	next      *Run
	nextReady chan struct{}

	steer    []session.Message
	followUp []session.Message
	// queueChanged means the queues were changed by calls outside the run (Steer, FollowUp, Abort);
	// the run emits a queue_update before its next event.
	queueChanged bool

	// notices are task result notices waiting to be injected. They are queued separately from steer: steer messages go back to the caller
	// as Pending when the run ends, while notices must enter history, so those not injected are stored by the run when it ends.
	notices []session.Message
	// delivered registers, by notice message ID, the tasks waiting for their result to be delivered; they receive the outcome once the notice is injected or stored, or could not be stored.
	delivered map[string]chan taskDelivery
	// ending means the run is finishing and no longer accepts notices; senders wait for it to end and write to history instead.
	ending bool
	// writesTaskResult means the occupation only writes a task result to history; new runs wait for it rather than get ErrBusy.
	writesTaskResult bool
}

// New creates a Runner.
func New(cfg Config) (*Runner, error) {
	if cfg.Agent == nil {
		return nil, fmt.Errorf("%w: Agent must not be nil", ErrInvalidConfig)
	}
	if cfg.Store == nil {
		cfg.Store = session.NewMemoryStore()
	}
	if cfg.Converter == nil {
		cfg.Converter = DefaultConverter{}
	}
	if cfg.DisableCompaction {
		cfg.Compactor = nil
	} else if cfg.Compactor == nil {
		cfg.Compactor = SummaryCompactor{}
	}
	return &Runner{
		agent:     cfg.Agent,
		store:     cfg.Store,
		converter: cfg.Converter,
		compactor: cfg.Compactor,

		middlewares: cfg.Middlewares,

		onTaskStarted:    cfg.OnTaskStarted,
		onTaskProgressed: cfg.OnTaskProgressed,
		onTaskFinished:   cfg.OnTaskFinished,
		taskWake:         cfg.TaskWake,

		active:    make(map[string]*Run),
		followers: make(map[string]*follower),
		tasks:     make(map[string]*task),
		stopped:   make(chan struct{}),
	}, nil
}

// model returns override when set, otherwise Agent.Model.
func (r *Runner) model(override chat.Client) chat.Client {
	if override != nil {
		return override
	}
	return r.agent.Model
}

// Store returns the underlying session store, for reading history.
func (r *Runner) Store() session.Store { return r.store }

// Current returns the session's run in progress, or nil when the session is idle. It suits requests that know only the session,
// such as a reopened page: follow the run with Events, then call Wait, after which the session is free.
func (r *Runner) Current(sessionID string) *Run {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.active[sessionID]
}

// acquire occupies the session and registers a Run, returning ErrBusy when the session already has a run and ErrClosed after Shutdown.
// Writing a task result occupies the session only briefly, so acquire waits for that instead.
// When ending is true the Run accepts no interjections or notices from the start, for occupations that do not run the Agent (such as manual compaction).
func (r *Runner) acquire(sessionID string, cancel context.CancelFunc, ending bool) (*Run, error) {
	r.mu.Lock()
	for {
		if r.closed {
			r.mu.Unlock()
			return nil, ErrClosed
		}
		h := r.active[sessionID]
		if h == nil {
			run := r.occupy(sessionID, cancel, ending)
			r.mu.Unlock()
			return run, nil
		}
		if !h.writesTaskResult {
			r.mu.Unlock()
			return nil, ErrBusy
		}
		r.mu.Unlock()
		<-h.done
		r.mu.Lock()
	}
}

// occupy registers a new Run for an idle session and links it after the previous one for the session's followers.
// The caller must hold Runner.mu.
func (r *Runner) occupy(sessionID string, cancel context.CancelFunc, ending bool) *Run {
	run := &Run{r: r, id: newID("run"), sessionID: sessionID, cancel: cancel, done: make(chan struct{}),
		lastUpdate: -1, wake: make(chan struct{}), nextReady: make(chan struct{}), ending: ending}
	r.active[sessionID] = run
	if f := r.followers[sessionID]; f != nil {
		f.latest.next = run
		close(f.latest.nextReady)
		f.latest = run
	}
	return run
}

// release frees the session: it unregisters the Run, cancels it and wakes Wait and Events receivers.
func (r *Runner) release(sessionID string, run *Run) {
	r.mu.Lock()
	delete(r.active, sessionID)
	run.finished = true
	close(run.wake)
	r.mu.Unlock()
	run.cancel()
	close(run.done)
}

func newID(prefix string) string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err == nil {
		return fmt.Sprintf("%s_%s", prefix, hex.EncodeToString(b[:]))
	}
	return fmt.Sprintf("%s_%d", prefix, time.Now().UnixNano())
}

// shutdownReason is the error of the tasks Shutdown stops.
const shutdownReason = "runner is shutting down"

// Shutdown stops the Runner, for a planned exit such as a deploy: from the call on, Start, Compact, new background tasks and
// DeliverTaskResult get ErrClosed. Runs in progress are aborted, keeping what the model has written as an aborted message and
// their queued steer / follow-up messages in Result.Pending; background tasks are stopped with the reason in Task.Error, and their
// results are written to history without waking the session. It then waits until every result is delivered (OnTaskFinished
// included) and every run has ended, after which Subscribe calls end.
//
// It returns ctx.Err() if ctx ends first, while the work goes on in the background; calling it again waits again.
// Tools and tasks that ignore cancellation hold it up until ctx ends. Do not call it from a task callback: they would wait on each other.
// Shut the Runner down before the HTTP server that streams its events, with a timeout of its own.
func (r *Runner) Shutdown(ctx context.Context) error {
	r.shutdownOnce.Do(func() {
		// Everything is stopped under one lock, so no run injects a stopped task's result and calls the model once more.
		r.mu.Lock()
		r.closed = true
		for _, run := range r.active {
			// Cancel rather than Abort: the queued messages stay for Result.Pending instead of being dropped.
			run.cancel()
		}
		for _, t := range r.tasks {
			if t.snapshot.Status == tool.TaskRunning {
				t.stopped, t.reason = true, shutdownReason
				t.cancel()
			}
		}
		r.mu.Unlock()
		go r.finishShutdown()
	})
	select {
	case <-r.stopped:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// finishShutdown waits for the tasks and deliveries, then for the runs left, and closes stopped.
// No run can start meanwhile: acquire refuses, wakes are off and only deliveries, which pending covers, occupy a session.
func (r *Runner) finishShutdown() {
	r.pending.Wait()
	for {
		r.mu.Lock()
		runs := slices.Collect(maps.Values(r.active))
		r.mu.Unlock()
		if len(runs) == 0 {
			break
		}
		for _, run := range runs {
			<-run.done
		}
	}
	close(r.stopped)
}
