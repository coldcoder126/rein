package openai

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"image"
	"math"
	"slices"
	"sync"

	"github.com/coldcoder126/rein/chat"
)

// VideoReader reads local videos for the model, see Config.VideoReader. path is the FileRef.ID of the video's media block.
// An error is handed to the model as the result of that read, so it can try again or answer without it.
type VideoReader interface {
	Metadata(ctx context.Context, path string) (VideoMetadata, error)
	Read(ctx context.Context, path string, req VideoReadRequest) (VideoClip, error)
}

// VideoMetadata describes a video.
type VideoMetadata struct {
	// Duration is the length in seconds.
	Duration float64
	// Width and Height are the display size in pixels.
	Width, Height int
	// FPS is the source frame rate.
	FPS      float64
	HasAudio bool
}

// VideoReadRequest is an interval of a video the model asks to see or hear.
type VideoReadRequest struct {
	// Start and End bound the interval in seconds: Start included, End excluded and capped at the duration.
	Start, End float64
	// Frames asks for frames; nil when only audio is asked for.
	Frames *FrameOptions
	// Audio asks for the audio of the interval.
	Audio bool
	// Compression is the model's compression hint, between 0 and 1. OpenAI does not document it; a reader may ignore it.
	Compression float64
}

// FrameOptions shape the frames of a read.
type FrameOptions struct {
	// FPS is the sampling rate in frames per second.
	FPS float64
	// Crop is the region to keep in full-resolution display pixels, applied before resizing; empty for the whole frame.
	Crop image.Rectangle
	// Width and Height are the output size after cropping; zero keeps it.
	Width, Height int
}

// VideoClip is what a read returns. Either part may be empty when the interval has no frames or no audio, but a read
// that asked for frames must return at least one.
type VideoClip struct {
	// Frames are JPEG or PNG images in increasing time order, timed within the requested interval.
	Frames []VideoFrame
	// Audio is a WAV or M4A recording of the interval, nil when there is none.
	Audio *VideoAudio
}

// VideoFrame is one frame of a clip.
type VideoFrame struct {
	// Time is the frame's timestamp in source seconds.
	Time     float64
	MIMEType string
	Data     []byte
}

// VideoAudio is the audio of a clip.
type VideoAudio struct {
	// Start is the recording's start in source seconds, the requested start.
	Start    float64
	MIMEType string
	Data     []byte
}

// maxVideoRounds bounds the requests one Stream call sends to answer video reads.
const maxVideoRounds = 16

// videoID is the video_id of a local video: the API takes at most 64 characters, so paths are hashed.
func videoID(path string) string {
	sum := sha256.Sum256([]byte(path))
	return hex.EncodeToString(sum[:])
}

// localVideos maps the video IDs of the local videos in the messages to their paths.
func localVideos(msgs []chat.Message) map[string]string {
	paths := map[string]string{}
	for _, m := range msgs {
		for _, block := range m.Content {
			if block.IsVideo() && block.File != nil && block.File.Scope == chat.FileScopeLocal {
				paths[videoID(block.File.ID)] = block.File.ID
			}
		}
	}
	return paths
}

// videoCall is a video_metadata_call or video_read_call the client must answer.
type videoCall struct {
	Type         string   `json:"type"`
	CallID       string   `json:"call_id"`
	VideoID      string   `json:"video_id"`
	StartSeconds float64  `json:"start_seconds"`
	EndSeconds   float64  `json:"end_seconds"`
	Modalities   []string `json:"modalities"`
	Compression  float64  `json:"compression"`
	Frames       *struct {
		FPS  float64 `json:"fps"`
		Crop *struct {
			X, Y, Width, Height float64
		} `json:"crop"`
		Size *struct {
			Width, Height float64
		} `json:"size"`
	} `json:"frames"`
}

func (c videoCall) request() VideoReadRequest {
	req := VideoReadRequest{
		Start:       c.StartSeconds,
		End:         c.EndSeconds,
		Audio:       slices.Contains(c.Modalities, "audio"),
		Compression: c.Compression,
	}
	if slices.Contains(c.Modalities, "frames") && c.Frames != nil {
		opts := &FrameOptions{FPS: c.Frames.FPS}
		if crop := c.Frames.Crop; crop != nil {
			x, y := int(math.Round(crop.X)), int(math.Round(crop.Y))
			opts.Crop = image.Rect(x, y, x+int(math.Round(crop.Width)), y+int(math.Round(crop.Height)))
		}
		if size := c.Frames.Size; size != nil {
			opts.Width, opts.Height = int(math.Round(size.Width)), int(math.Round(size.Height))
		}
		req.Frames = opts
	}
	return req
}

// readVideos answers the calls with the reader, concurrently, and returns the output items in call order.
func readVideos(ctx context.Context, reader VideoReader, calls []videoCall, paths map[string]string) []json.RawMessage {
	out := make([]json.RawMessage, len(calls))
	var wg sync.WaitGroup
	for i, call := range calls {
		wg.Go(func() { out[i] = answerVideo(ctx, reader, call, paths) })
	}
	wg.Wait()
	return out
}

func answerVideo(ctx context.Context, reader VideoReader, call videoCall, paths map[string]string) json.RawMessage {
	item := map[string]any{"call_id": call.CallID, "execution": "client"}
	path, known := paths[call.VideoID]
	switch call.Type {
	case "video_metadata_call":
		item["type"] = "video_metadata_call_output"
		item["output"] = "unknown video_id"
		if known {
			if meta, err := reader.Metadata(ctx, path); err != nil {
				item["output"] = "cannot read the video: " + err.Error()
			} else {
				item["output"] = map[string]any{"duration_seconds": meta.Duration, "width": meta.Width, "height": meta.Height,
					"has_audio": meta.HasAudio, "source_fps": meta.FPS}
			}
		}
	default:
		item["type"] = "video_read_call_output"
		item["status"] = "completed"
		item["output"] = "unknown video_id"
		if known {
			item["output"] = readOutput(ctx, reader, path, call.request())
		}
	}
	raw, _ := json.Marshal(item)
	return raw
}

// readOutput returns the media of a read, or a diagnostic string when it fails.
func readOutput(ctx context.Context, reader VideoReader, path string, req VideoReadRequest) any {
	clip, err := reader.Read(ctx, path, req)
	if err != nil {
		return "cannot read the video: " + err.Error()
	}
	if req.Frames != nil && len(clip.Frames) == 0 {
		return "no frames could be read in this interval"
	}
	media := map[string]any{}
	if len(clip.Frames) > 0 {
		frames := make([]map[string]any, len(clip.Frames))
		for i, f := range clip.Frames {
			frames[i] = map[string]any{"image_url": dataURL(f.MIMEType, f.Data), "timestamp_seconds": f.Time}
		}
		media["frames"] = frames
	}
	if clip.Audio != nil {
		media["audio"] = map[string]any{"audio_url": dataURL(clip.Audio.MIMEType, clip.Audio.Data), "start_seconds": clip.Audio.Start}
	}
	if len(media) == 0 {
		return "nothing could be read in this interval"
	}
	return media
}

func dataURL(mimeType string, data []byte) string {
	return "data:" + mimeType + ";base64," + base64.StdEncoding.EncodeToString(data)
}
