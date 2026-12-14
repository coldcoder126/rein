package ffmpeg

import (
	"bytes"
	"context"
	"image"
	"image/jpeg"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/coldcoder126/rein/chat/api/openai"
)

// testVideo makes a 4 second 320x240 video at 25 fps with a tone, or skips the test without ffmpeg.
func testVideo(t *testing.T, audio bool) string {
	t.Helper()
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg is not installed")
	}
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe is not installed")
	}
	path := filepath.Join(t.TempDir(), "clip.mp4")
	args := []string{"-v", "error", "-f", "lavfi", "-i", "testsrc=duration=4:size=320x240:rate=25"}
	if audio {
		args = append(args, "-f", "lavfi", "-i", "sine=frequency=440:duration=4", "-c:a", "aac")
	}
	args = append(args, "-c:v", "libx264", "-pix_fmt", "yuv420p", path)
	if out, err := exec.Command("ffmpeg", args...).CombinedOutput(); err != nil {
		t.Fatalf("make test video: %v: %s", err, out)
	}
	return path
}

func TestMetadata(t *testing.T) {
	meta, err := Reader{}.Metadata(context.Background(), testVideo(t, true))
	if err != nil {
		t.Fatal(err)
	}
	if meta.Width != 320 || meta.Height != 240 || meta.FPS != 25 || !meta.HasAudio || meta.Duration < 3.9 || meta.Duration > 4.1 {
		t.Fatalf("metadata: %+v", meta)
	}
	if _, err := (Reader{}).Metadata(context.Background(), filepath.Join(t.TempDir(), "missing.mp4")); err == nil {
		t.Fatal("a missing file should fail")
	}
}

func TestReadFramesAndAudio(t *testing.T) {
	clip, err := Reader{}.Read(context.Background(), testVideo(t, true), openai.VideoReadRequest{
		Start: 1, End: 3, Audio: true,
		Frames: &openai.FrameOptions{FPS: 2, Crop: image.Rect(0, 0, 160, 120), Width: 80, Height: 60},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(clip.Frames) != 4 {
		t.Fatalf("want 4 frames at 2 fps over 2 seconds, got %d", len(clip.Frames))
	}
	for i, f := range clip.Frames {
		if want := 1 + float64(i)/2; f.Time != want || f.MIMEType != "image/jpeg" {
			t.Fatalf("frame %d: time %g, type %s", i, f.Time, f.MIMEType)
		}
	}
	img, err := jpeg.DecodeConfig(bytes.NewReader(clip.Frames[0].Data))
	if err != nil || img.Width != 80 || img.Height != 60 {
		t.Fatalf("frames should be cropped and scaled to 80x60: %+v, %v", img, err)
	}
	if clip.Audio == nil || clip.Audio.Start != 1 || clip.Audio.MIMEType != "audio/mp4" || len(clip.Audio.Data) == 0 {
		t.Fatalf("audio: %+v", clip.Audio)
	}
}

// A video without audio still gives its frames when audio is asked for too; audio alone fails.
func TestReadWithoutAudio(t *testing.T) {
	path := testVideo(t, false)
	clip, err := Reader{}.Read(context.Background(), path, openai.VideoReadRequest{Start: 0, End: 1, Audio: true, Frames: &openai.FrameOptions{FPS: 1}})
	if err != nil || len(clip.Frames) != 1 || clip.Audio != nil {
		t.Fatalf("clip %+v, err %v", clip, err)
	}
	if _, err := (Reader{}).Read(context.Background(), path, openai.VideoReadRequest{Start: 0, End: 1, Audio: true}); err == nil {
		t.Fatal("reading only audio from a silent video should fail")
	}
}
