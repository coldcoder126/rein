package openai

import (
	"context"
	"encoding/json"
	"fmt"
	"image"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/coldcoder126/rein/chat"
	"github.com/coldcoder126/rein/chat/chattest"
)

// fakeReader serves a 6 second video with one frame per read, and records the reads.
type fakeReader struct{ reads *[]VideoReadRequest }

func (fakeReader) Metadata(_ context.Context, path string) (VideoMetadata, error) {
	if path != "/videos/a.mp4" {
		return VideoMetadata{}, fmt.Errorf("no such file: %s", path)
	}
	return VideoMetadata{Duration: 6, Width: 640, Height: 360, FPS: 25, HasAudio: true}, nil
}

func (r fakeReader) Read(_ context.Context, _ string, req VideoReadRequest) (VideoClip, error) {
	if r.reads != nil {
		*r.reads = append(*r.reads, req)
	}
	return VideoClip{
		Frames: []VideoFrame{{Time: req.Start, MIMEType: "image/jpeg", Data: []byte{1}}},
		Audio:  &VideoAudio{Start: req.Start, MIMEType: "audio/mp4", Data: []byte{2}},
	}, nil
}

// serveRounds answers the nth request with the nth list of events and records the request bodies.
func serveRounds(bodies *[]string, rounds ...[]sseEvent) http.HandlerFunc {
	var mu sync.Mutex
	return func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		n := len(*bodies)
		*bodies = append(*bodies, string(body))
		mu.Unlock()
		serveEvents(rounds[min(n, len(rounds)-1)]...)(w, r)
	}
}

func videoRequest() chat.Request {
	return chat.Request{Messages: []chat.Message{{Role: chat.RoleUser, Content: []chat.ContentBlock{
		chat.Text("What happens?"), chat.LocalFile("/videos/a.mp4", "video/mp4"),
	}}}}
}

// A response that ends in video reads is answered with the reader and sent again, until the model answers; the calls and
// their outputs stay in the one assistant message, and the usage of every request is added up.
func TestStreamAnswersVideoReads(t *testing.T) {
	id := videoID("/videos/a.mp4")
	metaCall := `{"id":"vm_1","type":"video_metadata_call","call_id":"c1","execution":"client","video_id":"` + id + `"}`
	readCall := `{"id":"vr_1","type":"video_read_call","call_id":"c2","status":"completed","execution":"client","video_id":"` + id +
		`","start_seconds":1,"end_seconds":3,"modalities":["frames","audio"],"compression":0.2,"frames":{"fps":2,"crop":{"x":10,"y":20,"width":100,"height":50},"size":{"width":50,"height":25}}}`
	unknownCall := `{"id":"vm_2","type":"video_metadata_call","call_id":"c3","execution":"client","video_id":"other"}`
	answer := `{"id":"msg_1","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"It turns blue."}]}`
	var bodies []string
	var reads []VideoReadRequest
	client := newTestClient(t, Config{Model: plain, VideoReader: fakeReader{&reads}}, serveRounds(&bodies,
		[]sseEvent{ev("response.created", created), completed(metaCall + "," + unknownCall)},
		[]sseEvent{ev("response.created", created), completed(readCall)},
		[]sseEvent{ev("response.created", created), completed(answer)},
	))

	events := chattest.Record(client.Stream(context.Background(), videoRequest()))
	if err := chattest.CheckStream(events); err != nil {
		t.Fatal(err)
	}
	msg := events[len(events)-1].Message
	var names []string
	for _, block := range msg.Content {
		names = append(names, blockName(block))
	}
	want := "video_metadata_call video_metadata_call video_metadata_call_output video_metadata_call_output video_read_call video_read_call_output text"
	if got := strings.Join(names, " "); got != want || msg.TextContent() != "It turns blue." || msg.StopReason != chat.StopReasonStop {
		t.Fatalf("got blocks %q, text %q, stop %s", got, msg.TextContent(), msg.StopReason)
	}
	if msg.Usage.Input != 33 || msg.Usage.Output != 24 || msg.Usage.CacheRead != 15 {
		t.Fatalf("usage should add up over the three requests: %+v", msg.Usage)
	}

	wantRead := VideoReadRequest{Start: 1, End: 3, Audio: true, Compression: 0.2,
		Frames: &FrameOptions{FPS: 2, Crop: image.Rect(10, 20, 110, 70), Width: 50, Height: 25}}
	if len(reads) != 1 || fmt.Sprint(*reads[0].Frames) != fmt.Sprint(*wantRead.Frames) || reads[0].Start != 1 || reads[0].End != 3 || !reads[0].Audio || reads[0].Compression != 0.2 {
		t.Fatalf("read request: %+v", reads)
	}
	if len(bodies) != 3 {
		t.Fatalf("want 3 requests, got %d", len(bodies))
	}
	for _, want := range []string{
		`"call_id":"c1","execution":"client","output":{"duration_seconds":6,"has_audio":true,"height":360,"source_fps":25,"width":640},"type":"video_metadata_call_output"`,
		`"call_id":"c3","execution":"client","output":"unknown video_id","type":"video_metadata_call_output"`,
	} {
		if !strings.Contains(bodies[1], want) {
			t.Fatalf("second request misses %s: %s", want, bodies[1])
		}
	}
	if !strings.Contains(bodies[2], `"output":{"audio":{"audio_url":"data:audio/mp4;base64,Ag==","start_seconds":1},"frames":[{"image_url":"data:image/jpeg;base64,AQ==","timestamp_seconds":1}]},"status":"completed","type":"video_read_call_output"`) {
		t.Fatalf("third request misses the read output: %s", bodies[2])
	}
}

func blockName(block chat.ContentBlock) string {
	if block.Type == chat.ContentTypeServerTool {
		return block.Name
	}
	return string(block.Type)
}

// When a response calls functions as well, the reads are answered and the stream ends for the caller to run the functions;
// the reads then go back with the function results.
func TestStreamAnswersVideoReadsBeforeFunctionCalls(t *testing.T) {
	id := videoID("/videos/a.mp4")
	metaCall := `{"id":"vm_1","type":"video_metadata_call","call_id":"c1","execution":"client","video_id":"` + id + `"}`
	fnCall := `{"id":"fc_1","type":"function_call","call_id":"call_1","name":"lookup","arguments":"{}","status":"completed"}`
	var bodies []string
	client := newTestClient(t, Config{Model: plain, VideoReader: fakeReader{}}, serveRounds(&bodies,
		[]sseEvent{ev("response.created", created), completed(metaCall + "," + fnCall)},
	))
	events := chattest.Record(client.Stream(context.Background(), videoRequest()))
	if err := chattest.CheckStream(events); err != nil {
		t.Fatal(err)
	}
	msg := events[len(events)-1].Message
	if len(bodies) != 1 || msg.StopReason != chat.StopReasonToolUse || len(msg.Content) != 3 || msg.Content[2].Name != "video_metadata_call_output" {
		t.Fatalf("requests %d, stop %s, content %+v", len(bodies), msg.StopReason, msg.Content)
	}

	history := append(videoRequest().Messages, *msg,
		chat.Message{Role: chat.RoleTool, ToolCallID: "call_1", ToolName: "lookup", Content: []chat.ContentBlock{chat.Text("ok")}})
	input := paramsBody(t, mustNew(Config{Model: plain, VideoReader: fakeReader{}}), chat.Request{Messages: history}).Input
	var types []string
	for _, raw := range input {
		var item struct{ Type string }
		if err := json.Unmarshal(raw, &item); err != nil {
			t.Fatal(err)
		}
		types = append(types, item.Type)
	}
	if got := strings.Join(types, " "); got != "message video_metadata_call function_call video_metadata_call_output function_call_output" {
		t.Fatalf("replayed items: %s", got)
	}
}
