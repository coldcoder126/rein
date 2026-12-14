package ffmpeg

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coldcoder126/rein/chat"
	"github.com/coldcoder126/rein/chat/api/openai"
	"github.com/coldcoder126/rein/chat/chattest"
)

// TestIntegrationVideo has a video model watch a local video through Reader over two turns: red for 3 seconds, then blue,
// with a tone throughout. It needs REIN_INTEGRATION=1, ffmpeg, and the key from OPENAI_API_KEY or env.yaml;
// REIN_OPENAI_VIDEO_MODEL picks the model.
func TestIntegrationVideo(t *testing.T) {
	if testing.Short() || os.Getenv("REIN_INTEGRATION") != "1" {
		t.Skip("set REIN_INTEGRATION=1 to run real model integration tests")
	}
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg is not installed")
	}
	path := filepath.Join(t.TempDir(), "clip.mp4")
	out, err := exec.Command("ffmpeg", "-v", "error",
		"-f", "lavfi", "-i", "color=c=red:s=320x240:d=3:r=25", "-f", "lavfi", "-i", "color=c=blue:s=320x240:d=3:r=25",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=6",
		"-filter_complex", "[0][1]concat=n=2:v=1:a=0[v]", "-map", "[v]", "-map", "2:a",
		"-c:v", "libx264", "-pix_fmt", "yuv420p", "-c:a", "aac", path).CombinedOutput()
	if err != nil {
		t.Fatalf("make test video: %v: %s", err, out)
	}

	model := os.Getenv("REIN_OPENAI_VIDEO_MODEL")
	if model == "" {
		model = "gpt-6.3-astra"
	}
	client, err := openai.New(openai.Config{Model: openai.Model{Name: model}, VideoReader: Reader{},
		APIKey: chattest.EnvKey(t, "OPENAI_API_KEY", "openai-api-key"), Timeout: 2 * time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	history := []chat.Message{{Role: chat.RoleUser, Content: []chat.ContentBlock{
		chat.Text("What colors does this video show, when does it change, and is there any sound? Answer in one sentence."),
		chat.LocalFile(path, "video/mp4"),
	}}}
	first, err := chat.Complete(ctx, client, chat.Request{Messages: history})
	if err != nil {
		t.Fatal(err)
	}
	reads := 0
	for _, block := range first.Content {
		if block.Name == "video_read_call_output" {
			reads++
		}
	}
	answer := strings.ToLower(first.TextContent())
	if reads == 0 || !strings.Contains(answer, "red") || !strings.Contains(answer, "blue") {
		t.Fatalf("the model should read the video and see red then blue: %d reads, %q", reads, first.TextContent())
	}
	t.Logf("first turn: %d reads, %q, usage %+v", reads, first.TextContent(), first.Usage)

	history = append(history, *first, chat.NewUserTextMessage("What color is the last frame? One word."))
	second, err := chat.Complete(ctx, client, chat.Request{Messages: history})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.ToLower(second.TextContent()), "blue") {
		t.Fatalf("the second turn should answer from the replayed reads: %q", second.TextContent())
	}
	t.Logf("second turn: %q, usage %+v", second.TextContent(), second.Usage)
}
