package runner

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/coldcoder126/rein/tool"
)

// outputLimit is how many bytes from the end of the output are kept in a task snapshot.
const outputLimit = 32 << 10

// task is a background task. snapshot and stopped are guarded by Runner.mu.
type task struct {
	snapshot tool.Task
	cancel   context.CancelFunc
	// stopped means the task was halted by Stop or Shutdown; reason, when set, becomes the task's Error.
	stopped bool
	reason  string
	// ended is closed by runTask once the final snapshot is settled; the result has not been sent back to the session yet.
	ended chan struct{}
}

type taskRun func(ctx context.Context, report func(tool.TaskUpdate)) (tool.TaskResult, error)

// startTask registers a task and runs it in the background. Tasks outlive the tool call and run that started them: they are not canceled with them and only Stop halts them.
// It returns ErrClosed after Shutdown.
func (r *Runner) startTask(ctx context.Context, snapshot tool.Task, run taskRun) (tool.Task, error) {
	base := context.WithoutCancel(ctx)
	runCtx, cancel := context.WithCancel(base)
	snapshot.Status, snapshot.StartedAt = tool.TaskRunning, time.Now()
	t := &task{snapshot: snapshot, cancel: cancel, ended: make(chan struct{})}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		cancel()
		return tool.Task{}, ErrClosed
	}
	r.tasks[snapshot.ID] = t
	r.pending.Add(1)
	r.mu.Unlock()
	go r.runTask(base, runCtx, t, run)
	return snapshot, nil
}

// runTask runs the task and sends its result back to the session that spawned it when it ends. Callbacks receive base, which stays usable after the task is stopped.
func (r *Runner) runTask(base, ctx context.Context, t *task, run taskRun) {
	defer r.pending.Done()
	defer t.cancel()
	if r.onTaskStarted != nil {
		r.onTaskStarted(base, r.snapshotOf(t))
	}
	result, err := run(ctx, func(u tool.TaskUpdate) {
		snapshot := r.updateTask(t, u)
		if r.onTaskProgressed != nil {
			r.onTaskProgressed(base, snapshot, u)
		}
	})
	snapshot := r.endTask(t, result, err)
	close(t.ended)

	delivery, err := r.deliverTaskResult(base, snapshot)
	r.mu.Lock()
	if err != nil {
		t.snapshot.Error = strings.TrimSpace(t.snapshot.Error + "\nfailed to write the result to the session: " + err.Error())
		snapshot = t.snapshot
	}
	delete(r.tasks, snapshot.ID)
	r.mu.Unlock()
	if r.onTaskFinished != nil {
		r.onTaskFinished(base, snapshot, delivery)
	}
}

func (r *Runner) snapshotOf(t *task) tool.Task {
	r.mu.Lock()
	defer r.mu.Unlock()
	return t.snapshot
}

// updateTask merges a progress report into the snapshot: only the tail of the output is kept, and Details are replaced as a whole.
func (r *Runner) updateTask(t *task, u tool.TaskUpdate) tool.Task {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := &t.snapshot
	if u.Output != "" {
		s.Output += u.Output
		if over := len(s.Output) - outputLimit; over > 0 {
			for over < len(s.Output) && !utf8.RuneStart(s.Output[over]) {
				over++
			}
			s.Output = s.Output[over:]
		}
	}
	if u.Details != nil {
		s.Details = u.Details
	}
	return *s
}

// endTask settles the final snapshot from the task's return values.
func (r *Runner) endTask(t *task, result tool.TaskResult, err error) tool.Task {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := &t.snapshot
	s.EndedAt = time.Now()
	s.Result = result.Text
	if result.Details != nil {
		s.Details = result.Details
	}
	switch {
	case err == nil:
		s.Status = tool.TaskCompleted
	case t.stopped:
		s.Status = tool.TaskStopped
		s.Error = t.reason
	default:
		s.Status = tool.TaskFailed
		s.Error = err.Error()
	}
	return *s
}

// ListTasks returns the background tasks spawned by the session whose results have not been delivered, ordered by start time.
func (r *Runner) ListTasks(sessionID string) []tool.Task {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.tasksOf(sessionID)
}

// StopTask stops a background task and waits for it to end. The result is still sent back to the session as a notice, with the stopped status.
// It returns tool.ErrTaskNotFound when the task does not exist or has already ended.
// Do not call it synchronously from this task's callbacks: they run on the task's goroutine and would wait on each other.
func (r *Runner) StopTask(ctx context.Context, id string) error {
	_, err := r.stopTask(ctx, "", id)
	return err
}

// stopTask stops a task; when sessionID is set, only tasks spawned by that session can be stopped.
func (r *Runner) stopTask(ctx context.Context, sessionID, id string) (tool.Task, error) {
	r.mu.Lock()
	t := r.tasks[id]
	if t == nil || (sessionID != "" && t.snapshot.SessionID != sessionID) {
		r.mu.Unlock()
		return tool.Task{}, tool.ErrTaskNotFound
	}
	if t.snapshot.Status == tool.TaskRunning {
		t.stopped = true
		t.cancel()
	}
	r.mu.Unlock()
	select {
	case <-t.ended:
	case <-ctx.Done():
		return tool.Task{}, ctx.Err()
	}
	return r.snapshotOf(t), nil
}

// tasksOf returns snapshots of the tasks spawned by the session; the caller must hold Runner.mu.
func (r *Runner) tasksOf(sessionID string) []tool.Task {
	var out []tool.Task
	for _, t := range r.tasks {
		if t.snapshot.SessionID == sessionID {
			out = append(out, t.snapshot)
		}
	}
	slices.SortFunc(out, func(a, b tool.Task) int { return a.StartedAt.Compare(b.StartedAt) })
	return out
}

// sessionTaskManager is the tool.TaskManager the Runner gives a session: it only sees and acts on tasks spawned by that session.
type sessionTaskManager struct {
	r         *Runner
	sessionID string
}

func (s sessionTaskManager) Start(ctx context.Context, spec tool.TaskSpec) (tool.Task, error) {
	if spec.Run == nil {
		return tool.Task{}, errors.New("runner: TaskSpec.Run must not be nil")
	}
	snapshot := tool.Task{ID: newID("task"), Type: spec.Type, SessionID: s.sessionID, Description: spec.Description}
	return s.r.startTask(ctx, snapshot, spec.Run)
}

func (s sessionTaskManager) List(context.Context) []tool.Task { return s.r.ListTasks(s.sessionID) }

func (s sessionTaskManager) Get(_ context.Context, id string) (tool.Task, error) {
	s.r.mu.Lock()
	defer s.r.mu.Unlock()
	t := s.r.tasks[id]
	if t == nil || t.snapshot.SessionID != s.sessionID {
		return tool.Task{}, tool.ErrTaskNotFound
	}
	return t.snapshot, nil
}

func (s sessionTaskManager) Stop(ctx context.Context, id string) (tool.Task, error) {
	return s.r.stopTask(ctx, s.sessionID, id)
}
