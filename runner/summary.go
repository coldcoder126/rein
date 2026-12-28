package runner

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/coldcoder126/rein/agent"
	"github.com/coldcoder126/rein/chat"
	"github.com/coldcoder126/rein/session"
)

const (
	defaultTriggerRatio     = 0.8
	defaultKeepRatio        = 0.2
	defaultSummaryMaxTokens = 4096
	// summaryItemLimit is how many bytes of each message are kept in the summary input, so huge tool results cannot blow up the summary request.
	summaryItemLimit = 4000
	mediaTokens      = 1500
)

const defaultSummaryPrompt = `Summarize the conversation so far so that the assistant can continue the work with only this summary in place of the earlier messages.

Write a concise but complete summary that preserves:
- the user's goals, requirements and preferences
- key facts, decisions and conclusions reached, including exact values, names and identifiers
- what tools were used and their important results
- what is still in progress or pending

Write the summary in the language the user has been using. Output only the summary.`

// continueNote is added to the instructions when the summary is asked for within the conversation, where tools are still offered.
const continueNote = `The most recent messages will stay visible after the summary, so focus on what comes before them.
Do not call any tools: reply with the summary text only.`

// SummaryCompactor is the default compaction strategy: when context usage exceeds a threshold, it keeps the most recent messages
// as they are and has the model summarize the earlier part. The cut prefers user messages and never separates a tool call from its result.
// The zero value works.
type SummaryCompactor struct {
	// TriggerRatio is the context usage ratio that triggers compaction, 0.8 by default.
	TriggerRatio float64
	// KeepRatio is the share of the context limit kept as recent messages after compaction, 0.2 by default.
	KeepRatio float64
	// Prompt is the instruction for generating the summary; an empty one uses the built-in prompt.
	Prompt string
	// Client is the model that generates the summary; empty uses the session's model. A cheaper model can be used.
	//
	// With the session's model the summary is asked for at the end of the conversation through CompactInput.Continue,
	// reusing its prompt cache. Otherwise, or when Continue is nil, the messages are sent as a plain text transcript
	// with Prompt as the system prompt, which no cache covers.
	Client chat.Client
	// Options are the parameters of the summary request. MaxTokens of 0 becomes 4096 and applies to both ways; the other
	// fields only apply to the transcript, as the conversation keeps its own. There an empty CacheRetention disables caching,
	// since the transcript is used only once.
	Options chat.Options
}

func (c SummaryCompactor) Compact(ctx context.Context, in CompactInput) (*CompactResult, error) {
	trigger, keep := c.TriggerRatio, c.KeepRatio
	if trigger <= 0 {
		trigger = defaultTriggerRatio
	}
	if keep <= 0 {
		keep = defaultKeepRatio
	}
	force := in.Reason != session.CompactionAuto
	if !force && float64(in.Tokens) < trigger*float64(in.MaxInputTokens) {
		return nil, nil
	}
	cut := cutIndex(in.Messages, int(keep*float64(in.MaxInputTokens)), force)
	conversation := in.Continue != nil && c.Client == nil
	if conversation {
		// The summary covers the conversation only up to ContinueThrough; a later cut would drop the messages in between.
		if i := slices.IndexFunc(in.Messages, func(m session.Message) bool { return m.ID == in.ContinueThrough }); i >= 0 {
			cut = min(cut, i+1)
		}
		for cut > 0 && cut < len(in.Messages) && in.Messages[cut].Type == session.TypeTool {
			cut--
		}
	}
	if cut <= 0 {
		return nil, nil
	}

	prompt := c.Prompt
	if prompt == "" {
		prompt = defaultSummaryPrompt
	}
	if text := strings.TrimSpace(in.Instructions); text != "" {
		prompt += "\n\nAdditional instructions from the user for this summary:\n" + text
	}
	options := c.Options
	if options.MaxTokens <= 0 {
		options.MaxTokens = defaultSummaryMaxTokens
	}
	var msg *chat.Message
	var err error
	if conversation {
		msg, err = in.Continue(ctx, []chat.Message{chat.NewUserTextMessage(prompt + "\n\n" + continueNote)}, agent.SideCallOptions{MaxTokens: options.MaxTokens})
	} else {
		client := c.Client
		if client == nil {
			client = in.Client
		}
		if options.CacheRetention == "" {
			options.CacheRetention = chat.CacheRetentionNone
		}
		msg, err = chat.Complete(ctx, client, chat.Request{
			SystemPrompt: prompt,
			Options:      options,
			Messages:     []chat.Message{chat.NewUserTextMessage(transcript(in.Messages[:cut]))},
		})
	}
	if err != nil {
		return nil, fmt.Errorf("runner: generate summary: %w", err)
	}
	summary := strings.TrimSpace(msg.TextContent())
	if summary == "" {
		return nil, fmt.Errorf("runner: the model returned no summary text")
	}
	return &CompactResult{Summary: summary, FirstKeptID: in.Messages[cut].ID, Usage: msg.Usage}, nil
}

// cutIndex returns where the kept part starts, or 0 when there is nothing to summarize.
//
// It walks back from the end until keepTokens to find a rough position, then prefers to align backward to the nearest user message
// so the kept part starts with a complete exchange; if that would keep more than twice the budget (for example when one question
// led to a long chain of tool calls), it aligns forward to the nearest message that is not a tool result instead.
func cutIndex(messages []session.Message, keepTokens int, force bool) int {
	kept := 0
	start := len(messages)
	for start > 0 && kept < keepTokens {
		start--
		kept += estimateTokens(messages[start])
	}
	if start == 0 || start == len(messages) {
		// By the estimate every message fits within the keep budget, or there is no budget (the model declares no limit).
		// Only when asked to compact as much as possible is it cut in half; otherwise summarizing one or two messages is pointless.
		if !force {
			return 0
		}
		start = len(messages) / 2
	}
	extra := 0
	for i := start; i > 0 && extra <= keepTokens; i-- {
		if messages[i].Type == session.TypeUser {
			return i
		}
		extra += estimateTokens(messages[i-1])
	}
	for ; start < len(messages); start++ {
		if start > 0 && messages[start].Type != session.TypeTool {
			return start
		}
	}
	return 0
}

// transcript writes the messages to summarize as a plain text transcript, so the model does not treat them as a conversation to continue.
func transcript(messages []session.Message) string {
	var sb strings.Builder
	sb.WriteString("Summarize the following conversation.\n\n<conversation>\n")
	for _, msg := range messages {
		text := msg.Transcript()
		if text == "" {
			continue
		}
		if len(text) > summaryItemLimit {
			text = strings.ToValidUTF8(text[:summaryItemLimit], "") + "\n[truncated]"
		}
		label := string(msg.Type)
		if msg.Type == session.TypeSummary {
			label = "earlier summary"
		}
		fmt.Fprintf(&sb, "[%s]\n%s\n\n", label, text)
	}
	sb.WriteString("</conversation>")
	return sb.String()
}
