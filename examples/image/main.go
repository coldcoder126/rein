// Image: an Agent that draws with an image model through a tool, and edits what it drew.
//
// Generated images are kept by the application under an ID, so the model can name the one to edit and the image
// content stays out of the conversation.
//
//	ANTHROPIC_API_KEY=... OPENAI_API_KEY=... go run ./examples/image
package main

import (
	"context"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"

	"github.com/coldcoder126/rein/agent"
	"github.com/coldcoder126/rein/chat"
	"github.com/coldcoder126/rein/chat/api/anthropic"
	"github.com/coldcoder126/rein/chat/api/openai"
	"github.com/coldcoder126/rein/tool"
)

type drawArgs struct {
	Prompt string `json:"prompt" jsonschema:"description=What to draw or how to change the base image"`
	Base   string `json:"base,omitempty" jsonschema:"description=ID of an earlier image to edit; leave out to draw a new one"`
}

// studio draws images and keeps them by ID.
type studio struct {
	client *openai.Client
	dir    string
	images map[string]chat.ContentBlock
}

func (s *studio) draw(ctx *tool.Context, in drawArgs) (*tool.Result, error) {
	req := openai.ImageRequest{Prompt: in.Prompt}
	if in.Base != "" {
		base, ok := s.images[in.Base]
		if !ok {
			return tool.Error("no image with ID " + in.Base), nil
		}
		req.Images = []chat.ContentBlock{base}
	}
	res, err := s.client.GenerateImage(ctx, req)
	if err != nil {
		return nil, err
	}
	data := res.Image.Data
	if len(data) == 0 {
		// Some compatible endpoints return a URL that expires, so keep the content instead.
		if data, err = download(ctx, res.Image.URL); err != nil {
			return nil, err
		}
	}
	id := fmt.Sprintf("image-%d", len(s.images)+1)
	s.images[id] = chat.Media(data)
	path := filepath.Join(s.dir, id+".png")
	if err := os.WriteFile(path, data, 0o644); err != nil {
		return nil, err
	}
	fmt.Println("saved", path)
	// Add the image to Content instead if the model should look at the result.
	result := tool.Text("Done, the image ID is " + id)
	result.Usage = res.Usage
	return result, nil
}

func download(ctx context.Context, url string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("download the image: %s", resp.Status)
	}
	return io.ReadAll(resp.Body)
}

func main() {
	model, err := anthropic.New(anthropic.Config{APIKey: os.Getenv("ANTHROPIC_API_KEY"), Model: anthropic.Model{Name: "claude-sonnet-5-5"}})
	if err != nil {
		log.Fatal(err)
	}
	client, err := openai.New(openai.Config{APIKey: os.Getenv("OPENAI_API_KEY"), Model: openai.Model{Name: "gpt-image-2"}})
	if err != nil {
		log.Fatal(err)
	}
	dir, err := os.MkdirTemp("", "rein-image-")
	if err != nil {
		log.Fatal(err)
	}
	s := &studio{client: client, dir: dir, images: map[string]chat.ContentBlock{}}
	a := &agent.Agent{
		Instruction: "You are an illustrator. Draw and edit images with the draw tool.",
		Model:       model,
		// Calls run one at a time because they share the images.
		Tools: []tool.Tool{tool.New("draw", "Draw a new image, or edit an earlier one.", s.draw, tool.RunSequentially())},
	}
	result, err := a.Run(context.Background(), agent.Text("Draw a watercolor lighthouse at dawn, then make a night version of that same image."))
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(result.Final.TextContent())
}
