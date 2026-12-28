package chat

import (
	"context"
	"iter"
	"strings"
)

// Usage holds the standard token usage of one model call.
type Usage struct {
	Input       int `json:"input"`
	Output      int `json:"output"`
	CacheRead   int `json:"cache_read"`
	CacheWrite  int `json:"cache_write"`
	TotalTokens int `json:"total_tokens"`
}

// Add returns the sum of two Usage values.
func (u Usage) Add(other Usage) Usage {
	return Usage{
		Input:       u.Input + other.Input,
		Output:      u.Output + other.Output,
		CacheRead:   u.CacheRead + other.CacheRead,
		CacheWrite:  u.CacheWrite + other.CacheWrite,
		TotalTokens: u.TotalTokens + other.TotalTokens,
	}
}

// ModelInfo describes the runtime configuration of a model.
type ModelInfo struct {
	// Provider is the vendor serving the model (anthropic, deepseek...), for display, usage and errors.
	Provider string
	// API is the protocol of the endpoint (anthropic-messages, openai-responses...). Replies keep provider-private data
	// (signatures, item IDs) that only the same provider, API and model can replay.
	API             string
	Model           string
	MaxInputTokens  int
	MaxOutputTokens int
	// MediaInput lists the MIME types of the media the endpoint accepts as input: exact types ("application/pdf"), type
	// wildcards ("image/*") or "*/*" for any; empty for a text-only endpoint. Media of other types in user messages and tool
	// results is replaced with a note before the request is sent (see NormalizeForModel).
	MediaInput []string
	// ImageOutput reports whether model-generated images in assistant messages can be replayed to this model;
	// when false, replaying history replaces those images with placeholder text.
	ImageOutput bool
	// StructuredOutput reports whether the model natively supports output constrained by a JSON Schema;
	// when false, the provider writes the format requirements into the system prompt.
	StructuredOutput bool
	// FileScope names the file store this endpoint reads uploaded files from (see FileRef.Scope), empty when it reads none.
	// Media blocks whose file belongs to another scope fall back to their data or URL on replay.
	FileScope string
	// LocalMedia lists, in the same form as MediaInput, the media types the client reads itself from local files (a FileRef
	// with Scope FileScopeLocal, see LocalFile). Local files of other types are replaced with a note before the request is sent.
	LocalMedia []string
	// ImageLimits are the image specs the model accepts, for callers that process images with imageproc; zero fields use the defaults.
	ImageLimits ImageLimits
}

// AcceptsMedia reports whether the endpoint accepts media of the given MIME type as input; see MediaInput.
func (m ModelInfo) AcceptsMedia(mimeType string) bool { return matchMedia(m.MediaInput, mimeType) }

// ReadsLocal reports whether the client reads local files of the given MIME type itself; see LocalMedia.
func (m ModelInfo) ReadsLocal(mimeType string) bool { return matchMedia(m.LocalMedia, mimeType) }

func matchMedia(patterns []string, mimeType string) bool {
	kind, _, _ := strings.Cut(mimeType, "/")
	for _, pattern := range patterns {
		if pattern == "*/*" || strings.EqualFold(pattern, mimeType) || strings.EqualFold(pattern, kind+"/*") {
			return true
		}
	}
	return false
}

// ImageLimits describe the image specs a model accepts.
type ImageLimits struct {
	MaxWidth  int
	MaxHeight int
	// MaxBytes limits the size after base64 encoding.
	MaxBytes    int
	JPEGQuality int
}

// DefaultImageLimits are conservative defaults: at most 2000 pixels on the longest side and at most 4.5MB of base64 (below Anthropic's 5MB limit).
var DefaultImageLimits = ImageLimits{
	MaxWidth:    2000,
	MaxHeight:   2000,
	MaxBytes:    4_718_592,
	JPEGQuality: 80,
}

// WithDefaults fills zero fields from DefaultImageLimits.
func (l ImageLimits) WithDefaults() ImageLimits {
	if l.MaxWidth <= 0 {
		l.MaxWidth = DefaultImageLimits.MaxWidth
	}
	if l.MaxHeight <= 0 {
		l.MaxHeight = DefaultImageLimits.MaxHeight
	}
	if l.MaxBytes <= 0 {
		l.MaxBytes = DefaultImageLimits.MaxBytes
	}
	if l.JPEGQuality <= 0 {
		l.JPEGQuality = DefaultImageLimits.JPEGQuality
	}
	return l
}

// ReasoningLevel is a provider-neutral thinking effort, mapped by each provider to its own parameter
// (Anthropic's adaptive thinking effort or thinking budget, OpenAI's reasoning.effort).
type ReasoningLevel string

const (
	// ReasoningOff turns thinking off; models that cannot turn it off use the lowest effort.
	// The exception is Gemini: models that cannot turn it off, such as Gemini 4, may reject the request, so use
	// ReasoningLow with them.
	ReasoningOff    ReasoningLevel = "off"
	ReasoningLow    ReasoningLevel = "low"
	ReasoningMedium ReasoningLevel = "medium"
	ReasoningHigh   ReasoningLevel = "high"
	// ReasoningXHigh falls back to high when the model does not support it.
	ReasoningXHigh ReasoningLevel = "xhigh"
	// ReasoningMax is the highest effort; it falls back to xhigh when the model does not support it.
	ReasoningMax ReasoningLevel = "max"
)

// CacheRetention is how long a prompt cache entry is kept.
type CacheRetention string

const (
	CacheRetentionNone CacheRetention = "none"
	// CacheRetentionShort is the default (5 minutes on Anthropic, 30 minutes on OpenAI).
	CacheRetentionShort CacheRetention = "short"
	// CacheRetentionLong uses the provider's long retention (1 hour on Anthropic, 12 hours on OpenAI), with more expensive writes.
	CacheRetentionLong CacheRetention = "long"
)

// ImageSize is the resolution tier of a generated image.
type ImageSize string

const (
	ImageSize1K ImageSize = "1K"
	ImageSize2K ImageSize = "2K"
	ImageSize4K ImageSize = "4K"
)

// ImageOptions shape the images a model generates; the zero value uses the model defaults. Providers without image
// generation, and clients with it turned off, ignore them.
type ImageOptions struct {
	// AspectRatio is width:height, such as "1:1", "16:9" or "9:16".
	AspectRatio string
	// Size is the resolution tier; see ImageSize.
	Size ImageSize
}

// ToolChoiceMode controls whether and how the model calls tools.
type ToolChoiceMode string

const (
	ToolChoiceAuto ToolChoiceMode = "auto"
	// ToolChoiceNone forbids tool calls.
	ToolChoiceNone ToolChoiceMode = "none"
	// ToolChoiceRequired requires at least one tool call.
	ToolChoiceRequired ToolChoiceMode = "required"
	// ToolChoiceTool requires a call to the tool named by ToolChoice.Name.
	ToolChoiceTool ToolChoiceMode = "tool"
)

// ToolChoice constrains tool calls; the zero value uses the model's default behavior (auto). It is ignored when the request has no tools.
type ToolChoice struct {
	Mode ToolChoiceMode
	// Name is only used when Mode is ToolChoiceTool.
	Name string
}

// ForceTool returns a ToolChoice that requires a call to the named tool.
func ForceTool(name string) ToolChoice { return ToolChoice{Mode: ToolChoiceTool, Name: name} }

// Options are the model parameters of one request. The agent passes them through unchanged, so new parameters need no changes in upper layers.
// The model is not among them: a Client talks to one model, and another model is another Client.
type Options struct {
	MaxTokens int
	// Temperature uses the model default when nil; it can be set to 0 explicitly. The Anthropic API does not take one, so
	// that provider ignores it.
	Temperature *float64
	// Output, when set, requires output that follows a JSON Schema; see OutputFormat.
	Output *OutputFormat
	// ToolChoice constrains tool calls; see ToolChoice.
	ToolChoice ToolChoice
	// Reasoning uses the model's default behavior when empty.
	Reasoning ReasoningLevel
	// CacheRetention defaults to CacheRetentionShort when empty; providers without explicit caching ignore it.
	CacheRetention CacheRetention
	// CacheKey groups requests for prompt caching on providers that take a key (OpenAI's prompt_cache_key, which routes
	// requests on older models and separates cache accounting on newer ones); others ignore it. Empty sends no key.
	CacheKey string
	// Image shapes generated images; see ImageOptions.
	Image    ImageOptions
	Metadata map[string]string
}

// Float returns a pointer to v, for setting Options.Temperature.
func Float(v float64) *float64 { return &v }

// Request is a chat request.
type Request struct {
	Options
	SystemPrompt string
	Messages     []Message
	Tools        []ToolDef
}

// Client is the lowest-level chat client interface. It neither executes tools nor stores history.
//
// The event sequence returned by Stream honors this contract:
//   - it starts with EventStart and ends with exactly one EventDone or EventError;
//   - text, thinking and tool call blocks come as paired Start/Delta/End events, and Index is the block's position in Message.Content;
//     image and server tool blocks have no deltas: a single EventImage or EventServerTool gives the complete block;
//   - every failure (including cancellation) is reported through EventError, whose Message keeps the content generated so far;
//     on failure a tool call block that is still open has incomplete arguments and is dropped (no end event);
//   - Event.Message is a live object that advances with the events and is only valid during the callback; call Clone to keep it;
//   - when the caller stops iterating early, the implementation should release the underlying connection immediately.
type Client interface {
	Stream(ctx context.Context, req Request) iter.Seq[Event]
	Info() ModelInfo
}
