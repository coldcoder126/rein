// Package ffmpeg reads local videos for openai.Config.VideoReader with the ffprobe and ffmpeg commands, which must be on
// PATH. It reads only the interval the model asks for, so large videos are never decoded or loaded whole.
package ffmpeg

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/coldcoder126/rein/chat/api/openai"
)

// Reader is an openai.VideoReader backed by ffprobe and ffmpeg. Frames are JPEG and audio is mono AAC in M4A, which keeps
// the history the reads are replayed in small.
type Reader struct{}

var _ openai.VideoReader = Reader{}

// Metadata reads the duration, display size, frame rate and audio presence with ffprobe.
func (Reader) Metadata(ctx context.Context, path string) (openai.VideoMetadata, error) {
	out, err := run(ctx, "ffprobe", "-v", "error", "-show_entries",
		"stream=codec_type,width,height,avg_frame_rate:stream_side_data=rotation:format=duration", "-of", "json", path)
	if err != nil {
		return openai.VideoMetadata{}, err
	}
	var probe struct {
		Streams []struct {
			CodecType    string `json:"codec_type"`
			Width        int    `json:"width"`
			Height       int    `json:"height"`
			AvgFrameRate string `json:"avg_frame_rate"`
			SideData     []struct {
				Rotation float64 `json:"rotation"`
			} `json:"side_data_list"`
		} `json:"streams"`
		Format struct {
			Duration string `json:"duration"`
		} `json:"format"`
	}
	if err := json.Unmarshal(out, &probe); err != nil {
		return openai.VideoMetadata{}, fmt.Errorf("ffprobe: parse output: %w", err)
	}
	var meta openai.VideoMetadata
	meta.Duration, _ = strconv.ParseFloat(probe.Format.Duration, 64)
	video := -1
	for i, s := range probe.Streams {
		switch s.CodecType {
		case "video":
			if video < 0 {
				video = i
			}
		case "audio":
			meta.HasAudio = true
		}
	}
	if video < 0 {
		return openai.VideoMetadata{}, fmt.Errorf("%s has no video stream", filepath.Base(path))
	}
	s := probe.Streams[video]
	meta.Width, meta.Height, meta.FPS = s.Width, s.Height, frameRate(s.AvgFrameRate)
	// Frames come out rotated upright, so a quarter turn swaps the display size.
	for _, d := range s.SideData {
		if math.Mod(math.Abs(d.Rotation), 180) == 90 {
			meta.Width, meta.Height = meta.Height, meta.Width
		}
	}
	return meta, nil
}

// Read extracts the frames and audio of the interval with ffmpeg, seeking to its start without decoding what comes before.
func (Reader) Read(ctx context.Context, path string, req openai.VideoReadRequest) (openai.VideoClip, error) {
	if req.End <= req.Start {
		return openai.VideoClip{}, fmt.Errorf("empty interval %g-%g", req.Start, req.End)
	}
	dir, err := os.MkdirTemp("", "rein-video-")
	if err != nil {
		return openai.VideoClip{}, err
	}
	defer os.RemoveAll(dir)
	interval := []string{"-v", "error", "-ss", seconds(req.Start), "-t", seconds(req.End - req.Start), "-i", path}

	var clip openai.VideoClip
	if f := req.Frames; f != nil {
		if f.FPS <= 0 {
			return openai.VideoClip{}, fmt.Errorf("invalid frame rate %g", f.FPS)
		}
		filters := []string{"fps=" + seconds(f.FPS)}
		if c := f.Crop; !c.Empty() {
			filters = append(filters, fmt.Sprintf("crop=%d:%d:%d:%d", c.Dx(), c.Dy(), c.Min.X, c.Min.Y))
		}
		if f.Width > 0 || f.Height > 0 {
			filters = append(filters, fmt.Sprintf("scale=%d:%d", sizeOrAuto(f.Width), sizeOrAuto(f.Height)))
		}
		args := append(slices.Clone(interval), "-vf", strings.Join(filters, ","), "-q:v", "3", filepath.Join(dir, "%05d.jpg"))
		if _, err := run(ctx, "ffmpeg", args...); err != nil {
			return openai.VideoClip{}, err
		}
		names, _ := filepath.Glob(filepath.Join(dir, "*.jpg"))
		slices.Sort(names)
		for i, name := range names {
			// The fps filter emits frame i at i/fps from the seek point.
			at := req.Start + float64(i)/f.FPS
			if at >= req.End {
				break
			}
			data, err := os.ReadFile(name)
			if err != nil {
				return openai.VideoClip{}, err
			}
			clip.Frames = append(clip.Frames, openai.VideoFrame{Time: at, MIMEType: "image/jpeg", Data: data})
		}
	}
	if req.Audio {
		out := filepath.Join(dir, "audio.m4a")
		args := append(slices.Clone(interval), "-map", "0:a:0", "-ac", "1", "-ar", "24000", "-c:a", "aac", "-b:a", "48k", out)
		if _, err := run(ctx, "ffmpeg", args...); err != nil {
			// A video without audio still gives its frames.
			if len(clip.Frames) == 0 {
				return openai.VideoClip{}, err
			}
			return clip, nil
		}
		data, err := os.ReadFile(out)
		if err != nil {
			return openai.VideoClip{}, err
		}
		clip.Audio = &openai.VideoAudio{Start: req.Start, MIMEType: "audio/mp4", Data: data}
	}
	return clip, nil
}

func run(ctx context.Context, name string, args ...string) ([]byte, error) {
	var stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return nil, fmt.Errorf("%s: %w: %s", name, err, msg)
		}
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	return out, nil
}

// frameRate parses ffprobe's "num/den" rate.
func frameRate(rate string) float64 {
	num, den, ok := strings.Cut(rate, "/")
	n, _ := strconv.ParseFloat(num, 64)
	if !ok {
		return n
	}
	d, _ := strconv.ParseFloat(den, 64)
	if d == 0 {
		return 0
	}
	return n / d
}

func seconds(v float64) string { return strconv.FormatFloat(v, 'f', -1, 64) }

// sizeOrAuto lets ffmpeg derive a missing side from the aspect ratio, keeping it even.
func sizeOrAuto(v int) int {
	if v > 0 {
		return v
	}
	return -2
}
