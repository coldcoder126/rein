package openai

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"strings"

	goopenai "github.com/openai/openai-go/v3"

	"github.com/coldcoder126/rein/chat"
)

// ImageRequest describes an image for Client.GenerateImage.
type ImageRequest struct {
	// Prompt says what to draw, or how to change Images; it must be set.
	Prompt string
	// Images are the images to edit or to use as references, as media blocks with inline data. Empty draws from the prompt alone.
	Images []chat.ContentBlock
	// Size (such as "1024x1024") and Quality are passed on as is, since the accepted values depend on the model; empty leaves the choice to it.
	Size    string
	Quality string
}

// ImageResult is the image made by Client.GenerateImage.
type ImageResult struct {
	// Image is a media block, ready to put in a message or a tool result. It has the data or the URL, whichever the endpoint returned:
	// OpenAI's GPT image models return data, while some compatible endpoints return a URL that expires, so store its content before keeping it in history.
	Image chat.ContentBlock
	Usage chat.Usage
}

// GenerateImage makes one image with the Images API, for image models such as gpt-image-2 set as Config.Model: without
// req.Images it generates one, otherwise it edits them. These models do not chat, so Stream does not work with them;
// to let an Agent draw, call GenerateImage from a tool. A chat model draws by itself with Config.ImageGeneration instead.
func (c *Client) GenerateImage(ctx context.Context, req ImageRequest) (*ImageResult, error) {
	if strings.TrimSpace(req.Prompt) == "" {
		return nil, &chat.Error{Kind: chat.KindInvalidRequest, Message: "openai: ImageRequest.Prompt must not be empty"}
	}
	files, err := imageFiles(req.Images)
	if err != nil {
		return nil, err
	}
	client, err := c.newSDKClient(ctx)
	if err != nil {
		return nil, err
	}

	var resp *goopenai.ImagesResponse
	if len(files) == 0 {
		resp, err = client.Images.Generate(ctx, goopenai.ImageGenerateParams{
			Model:   c.cfg.Model.Name,
			Prompt:  req.Prompt,
			Size:    goopenai.ImageGenerateParamsSize(req.Size),
			Quality: goopenai.ImageGenerateParamsQuality(req.Quality),
		})
	} else {
		image := goopenai.ImageEditParamsImageUnion{OfFileArray: files}
		if len(files) == 1 {
			image = goopenai.ImageEditParamsImageUnion{OfFile: files[0]}
		}
		resp, err = client.Images.Edit(ctx, goopenai.ImageEditParams{
			Model:   c.cfg.Model.Name,
			Prompt:  req.Prompt,
			Image:   image,
			Size:    goopenai.ImageEditParamsSize(req.Size),
			Quality: goopenai.ImageEditParamsQuality(req.Quality),
		})
	}
	if err != nil {
		return nil, c.wrapError(ctx, err)
	}

	block, err := imageBlock(resp.Data)
	if err != nil {
		return nil, &chat.Error{Kind: chat.KindServer, Message: "openai: invalid image response", Err: err}
	}
	return &ImageResult{Image: block, Usage: chat.Usage{
		Input:       int(resp.Usage.InputTokens),
		Output:      int(resp.Usage.OutputTokens),
		TotalTokens: int(resp.Usage.TotalTokens),
	}}, nil
}

// imageFiles converts the images to edit into files of the multipart request.
func imageFiles(blocks []chat.ContentBlock) ([]io.Reader, error) {
	files := make([]io.Reader, len(blocks))
	for i, block := range blocks {
		if !block.IsImage() || len(block.Data) == 0 {
			return nil, &chat.Error{Kind: chat.KindInvalidRequest, Message: fmt.Sprintf("openai: ImageRequest.Images[%d] must be an image with inline data", i)}
		}
		name := cmp.Or(block.Name, "image."+strings.TrimPrefix(block.MIMEType, "image/"))
		files[i] = goopenai.File(bytes.NewReader(block.Data), name, block.MIMEType)
	}
	return files, nil
}

// imageBlock returns the first image of a response as a media block.
func imageBlock(images []goopenai.Image) (chat.ContentBlock, error) {
	if len(images) == 0 || images[0].B64JSON == "" && images[0].URL == "" {
		return chat.ContentBlock{}, errors.New("no image data or URL")
	}
	if images[0].B64JSON != "" {
		data, err := base64.StdEncoding.DecodeString(images[0].B64JSON)
		return chat.Media(data), err
	}
	block := chat.MediaURL(images[0].URL)
	if !block.IsImage() {
		// The URL has no telling extension; PNG is the API's default format.
		block = block.WithMIME("image/png")
	}
	return block, nil
}
