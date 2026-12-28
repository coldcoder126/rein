package runner

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/coldcoder126/rein/agent"
	"github.com/coldcoder126/rein/chat"
	"github.com/coldcoder126/rein/session"
)

// CompactInput is the input of one compaction decision.
type CompactInput struct {
	// Messages are the session messages currently in the model context, with earlier summaries applied:
	// when there is a summary it comes first, followed by the kept messages and those added since.
	// They are shared with the run and read-only: a Compactor must not modify their content.
	Messages []session.Message
	// Tokens is the estimated context usage, and MaxInputTokens the model's context limit.
	Tokens         int
	MaxInputTokens int
	// Reason says how this compaction was triggered. With session.CompactionAuto the Compactor decides from the usage whether
	// to compact; with session.CompactionOverflow and session.CompactionManual it compacts as much as possible regardless of
	// the estimate, and in a manual compaction MaxInputTokens is 0 when the model declares no context limit.
	Reason session.CompactionReason
	// Instructions are the caller's extra requirements for the summary in a manual compaction; may be empty.
	Instructions string
	// Client is the model client of the session, which can be used to generate the summary.
	Client chat.Client
	// Continue sends the conversation as the model last saw it, followed by extra, as a side call of the Agent (see agent.SideCall):
	// the same system prompt, tools, options and messages, through the same middlewares. Summarizing through it reuses the
	// conversation's prompt cache. The conversation covers Messages up to and including ContinueThrough, so the kept part must
	// start no later than the message after it. Continue is nil when there is no such conversation, for example when no model call
	// has succeeded since the last summary.
	Continue        func(ctx context.Context, extra []chat.Message, opts agent.SideCallOptions) (*chat.Message, error)
	ContinueThrough string
}

// CompactResult describes a compaction: the messages before FirstKeptID are replaced by Summary.
type CompactResult struct {
	Summary string
	// FirstKeptID is the ID of the first kept message and must come from CompactInput.Messages.
	// It cannot be a tool result message, or its tool call would be summarized away and leave an orphan result, nor the
	// earlier summary, which the new one replaces.
	FirstKeptID string
	// Usage is the tokens consumed generating the summary, counted in the run result.
	Usage chat.Usage
}

// Compactor decides when and how to compact session history. Returning nil means no compaction this time.
//
// The Runner calls it automatically at three points: before each run, after each turn of a run, and when the model reports a context overflow;
// callers can also trigger it manually with Runner.Compact; see CompactInput.Reason.
// The original messages always stay in the store; compaction only affects what enters the model context.
type Compactor interface {
	Compact(ctx context.Context, in CompactInput) (*CompactResult, error)
}

// estimateTokens roughly estimates the tokens of a message at 3 bytes per token: close for Chinese, conservative for English.
func estimateTokens(msg session.Message) int {
	total := 0
	for _, block := range msg.Content() {
		switch block.Type {
		case chat.ContentTypeMedia:
			total += mediaTokens
		case chat.ContentTypeToolCall:
			if block.ToolCall != nil {
				total += (len(block.ToolCall.Name) + len(block.ToolCall.Arguments)) / 3
			}
		case chat.ContentTypeServerTool:
			total += len(block.Raw) / 3
		default:
			total += len(block.Text) / 3
		}
	}
	return total + 4
}

// effectiveMessages applies the latest summary, returning "summary + the messages it keeps + messages added since"
// and where the added part starts. Without a summary the messages are returned unchanged.
func effectiveMessages(all []session.Message) (out []session.Message, fresh int) {
	last := -1
	for i, msg := range all {
		if msg.Type == session.TypeSummary {
			last = i
		}
	}
	if last < 0 {
		return all, 0
	}
	out = append(out, all[last])
	var firstKept string
	if c := all[last].Compaction; c != nil {
		firstKept = c.FirstKeptID
	}
	keeping := false
	for _, msg := range all[:last] {
		keeping = keeping || msg.ID == firstKept
		if keeping && msg.Type != session.TypeSummary {
			out = append(out, msg)
		}
	}
	fresh = len(out)
	return append(out, all[last+1:]...), fresh
}

// estimateContext estimates context usage. Assistant messages produced after the summary carry real usage; the latest one is the baseline
// and only the messages after it are estimated roughly. Usage from before the summary reflects the size before compaction and cannot be used.
func estimateContext(messages []session.Message, fresh int, systemPrompt string) int {
	for i := len(messages) - 1; i >= fresh; i-- {
		cm := messages[i].ChatMessage
		if messages[i].Type != session.TypeAssistant || cm.Usage.TotalTokens == 0 || cm.StopReason == chat.StopReasonError {
			continue
		}
		total := cm.Usage.TotalTokens
		for _, msg := range messages[i+1:] {
			total += estimateTokens(msg)
		}
		return total
	}
	total := len(systemPrompt) / 3
	for _, msg := range messages {
		total += estimateTokens(msg)
	}
	return total
}

// CompactOptions adjusts a manual compaction.
type CompactOptions struct {
	// Instructions are extra requirements for the summary and may be empty; see CompactInput.Instructions.
	Instructions string
	// Model generates the summary instead of Agent.Model, typically the model the session currently runs on.
	Model chat.Client
}

// Compact immediately compacts the history of an idle session, for when the user asks for it, and returns the stored summary message and
// the tokens consumed generating it; the summary is nil when there is nothing to compact. On error the tokens already consumed are still returned.
//
// Compaction is a run of its own: Current returns it, Events gives run_start, the stored summary and run_end, and Abort cancels it.
// Meanwhile Start returns ErrBusy, and background task results are written to history after it ends.
// It returns ErrBusy while the session is running, and an error when compaction is disabled.
func (r *Runner) Compact(ctx context.Context, sessionID string, opts CompactOptions) (*session.Message, chat.Usage, error) {
	if r.compactor == nil {
		return nil, chat.Usage{}, errors.New("runner: compaction is disabled")
	}
	if r.model(opts.Model) == nil {
		return nil, chat.Usage{}, errNoModel
	}
	ctx, cancel := context.WithCancel(ctx)
	run, err := r.acquire(sessionID, cancel, true)
	if err != nil {
		cancel()
		return nil, chat.Usage{}, err
	}
	var summary *session.Message
	result, err := r.occupation(ctx, run, r.model(opts.Model), func(st *runState) (err error) {
		summary, err = st.compact(ctx, session.CompactionManual, opts.Instructions, st.sideCall, false)
		return err
	})
	return summary, result.Usage, err
}

// sideCaller makes a side call of the Agent with the given messages: agent.SideCall within a run, runState.sideCall outside one.
type sideCaller func(ctx context.Context, messages []chat.Message, opts agent.SideCallOptions) (*chat.Message, error)

// sideCall makes a side call outside a run, as a run of its own set up like process sets up the Agent, so the system prompt and
// tools resolve to what the session's next run would see.
func (st *runState) sideCall(ctx context.Context, messages []chat.Message, opts agent.SideCallOptions) (*chat.Message, error) {
	a := *st.r.agent
	a.Middlewares = slices.Concat(st.r.middlewares, a.Middlewares)
	return a.SideCall(st.services(ctx), agent.Input{RunInfo: st.info, Model: st.model, Messages: messages}, opts)
}

// summaryReserve is the room left for the summary instructions and output when the summary is asked for at the end of the
// conversation, at most a tenth of the context.
const summaryReserve = 8192

// compact compacts the session history when needed and stores the summary, returning the stored summary message, or nil when it did not compact.
// When the model declares no context limit, only manual compaction happens.
//
// The Compactor gets the conversation to summarize through as a side call made with call. latest asks for the conversation up to the
// newest message, as the coming turn would send it; otherwise, or when that would not fit, it ends at the last assistant message
// whose model call succeeded, whose input and output fit within the context and whose input is cached.
func (st *runState) compact(ctx context.Context, reason session.CompactionReason, instructions string, call sideCaller, latest bool) (*session.Message, error) {
	r := st.r
	limit := st.model.Info().MaxInputTokens
	if r.compactor == nil || (limit <= 0 && reason != session.CompactionManual) {
		return nil, nil
	}
	all, err := st.messages(ctx)
	if err != nil {
		return nil, err
	}
	messages, fresh := effectiveMessages(all)
	in := CompactInput{
		Messages:       slices.Clone(messages),
		Tokens:         estimateContext(messages, fresh, r.agent.Instruction),
		MaxInputTokens: max(limit, 0),
		Reason:         reason,
		Instructions:   instructions,
		Client:         st.model,
	}
	through := len(messages) - 1
	if !latest || (limit > 0 && in.Tokens+min(summaryReserve, limit/10) > limit) {
		for through >= 0 && !succeeded(messages[through]) {
			through--
		}
	}
	if through >= 0 {
		covered := messages[:through+1]
		withContext := latest || covered[len(covered)-1].RunID == st.info.RunID
		in.ContinueThrough = covered[len(covered)-1].ID
		in.Continue = func(ctx context.Context, extra []chat.Message, opts agent.SideCallOptions) (*chat.Message, error) {
			conversation, err := st.chatMessages(ctx, covered, withContext)
			if err != nil {
				return nil, err
			}
			return call(ctx, append(conversation, extra...), opts)
		}
	}
	result, err := r.compactor.Compact(ctx, in)
	if err != nil || result == nil {
		return nil, err
	}
	st.result.Usage = st.result.Usage.Add(result.Usage)
	valid := false
	for _, msg := range messages {
		valid = valid || (msg.ID == result.FirstKeptID && msg.Type != session.TypeTool && msg.Type != session.TypeSummary)
	}
	if !valid {
		return nil, fmt.Errorf("runner: Compactor returned an invalid FirstKeptID %q", result.FirstKeptID)
	}
	summary := session.SummaryMessage(result.Summary, session.Compaction{
		FirstKeptID:           result.FirstKeptID,
		Reason:                reason,
		EstimatedTokensBefore: in.Tokens,
		Usage:                 result.Usage,
	})
	summary.ID = newID("msg")
	if err := st.save(ctx, summary); err != nil {
		return nil, err
	}
	saved := st.result.Messages[len(st.result.Messages)-1]
	return &saved, nil
}

// succeeded reports whether msg is an assistant message whose model call succeeded.
func succeeded(msg session.Message) bool {
	stop := msg.ChatMessage.StopReason
	return msg.Type == session.TypeAssistant && stop != chat.StopReasonError && stop != chat.StopReasonAborted
}

// wrapTurn is the per-turn middleware hooked into the Agent, inside the Agent's own middlewares.
// Before each turn it decides whether to compact, and replaces the history the turn uses when it does; the first turn asks for the
// conversation up to the previous run, as cached by it, and later turns for the conversation so far.
// When a turn fails because the context was exceeded it forces a compaction and lets the loop call the model again with the
// compacted history, recovering at most once per run.
func (st *runState) wrapTurn(ctx context.Context, info agent.TurnInfo, next agent.TurnNext) (*agent.TurnResult, error) {
	summary, err := st.compact(ctx, session.CompactionAuto, "", agent.SideCall, info.TurnIndex > 0)
	if err != nil {
		return nil, err
	}
	if summary != nil {
		messages, err := st.buildMessages(ctx)
		if err != nil {
			return nil, err
		}
		if err := agent.SetMessages(ctx, messages); err != nil {
			return nil, err
		}
	}
	result, err := next(ctx)
	if err != nil || result.Status != agent.StatusFailed || result.Turn.Message.ErrorKind != chat.KindContextLength || st.recovered {
		return result, err
	}
	// The failed assistant message is already stored and is excluded on replay.
	st.recovered = true
	if summary, err = st.compact(ctx, session.CompactionOverflow, "", agent.SideCall, false); err != nil || summary == nil {
		return result, err
	}
	if result.Messages, err = st.buildMessages(ctx); err != nil {
		return nil, err
	}
	result.Status = ""
	return result, nil
}
