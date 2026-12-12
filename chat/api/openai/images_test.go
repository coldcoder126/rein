package openai

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/coldcoder126/rein/chat"
)

var pngData = []byte("\x89PNG\r\n\x1a\n-data")

func imageServer(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	return mustNew(Config{Model: Model{Name: "image-model"}, APIKey: "test", Endpoint: Endpoint{BaseURL: server.URL + "/"}})
}

func respondJSON(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, body)
}

func TestGenerateImage(t *testing.T) {
	client := imageServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/images/generations" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		if len(body) != 4 || body["model"] != "image-model" || body["prompt"] != "a cat" || body["size"] != "1536x1024" || body["quality"] != "low" {
			t.Errorf("wrong body: %v", body)
		}
		respondJSON(w, 200, `{"created":1,"data":[{"b64_json":"`+base64.StdEncoding.EncodeToString(pngData)+`"}],
			"usage":{"input_tokens":5,"output_tokens":7,"total_tokens":12}}`)
	})
	got, err := client.GenerateImage(context.Background(), ImageRequest{Prompt: "a cat", Size: "1536x1024", Quality: "low"})
	if err != nil {
		t.Fatal(err)
	}
	if string(got.Image.Data) != string(pngData) || got.Image.MIMEType != "image/png" || got.Usage != (chat.Usage{Input: 5, Output: 7, TotalTokens: 12}) {
		t.Fatalf("wrong result: %+v", got)
	}
}

func TestGenerateImageURL(t *testing.T) {
	for url, mime := range map[string]string{
		"https://example.com/a.webp?sig=1": "image/webp",
		"https://example.com/a":            "image/png",
	} {
		client := imageServer(t, func(w http.ResponseWriter, _ *http.Request) {
			respondJSON(w, 200, `{"created":1,"data":[{"url":"`+url+`"}]}`)
		})
		got, err := client.GenerateImage(context.Background(), ImageRequest{Prompt: "a cat"})
		if err != nil {
			t.Fatal(err)
		}
		if got.Image.URL != url || got.Image.MIMEType != mime || len(got.Image.Data) != 0 {
			t.Fatalf("%s: wrong image: %+v", url, got.Image)
		}
	}
}

func TestGenerateImageEdits(t *testing.T) {
	for count, field := range map[int]string{1: "image", 2: "image[]"} {
		client := imageServer(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/images/edits" || r.FormValue("model") != "image-model" || r.FormValue("prompt") != "at night" || r.FormValue("size") != "1024x1024" {
				t.Errorf("unexpected request %s %v", r.URL.Path, r.Form)
			}
			files := r.MultipartForm.File[field]
			if len(files) != count {
				t.Errorf("got %d files in %q, want %d: %v", len(files), field, count, r.MultipartForm.File)
			}
			for _, file := range files {
				f, err := file.Open()
				if err != nil {
					t.Error(err)
					continue
				}
				data, _ := io.ReadAll(f)
				if string(data) != string(pngData) || file.Filename != "image.png" || file.Header.Get("Content-Type") != "image/png" {
					t.Errorf("wrong file: %q %v", data, file.Header)
				}
			}
			respondJSON(w, 200, `{"created":1,"data":[{"url":"https://example.com/b.png"}]}`)
		})
		images := make([]chat.ContentBlock, count)
		for i := range images {
			images[i] = chat.Media(pngData)
		}
		if _, err := client.GenerateImage(context.Background(), ImageRequest{Prompt: "at night", Images: images, Size: "1024x1024"}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestGenerateImageErrors(t *testing.T) {
	for _, tc := range []struct {
		name   string
		req    ImageRequest
		status int
		body   string
		want   chat.ErrorKind
	}{
		{name: "no prompt", want: chat.KindInvalidRequest},
		{name: "image by URL", req: ImageRequest{Prompt: "p", Images: []chat.ContentBlock{chat.MediaURL("https://example.com/a.png")}}, want: chat.KindInvalidRequest},
		{name: "not an image", req: ImageRequest{Prompt: "p", Images: []chat.ContentBlock{chat.Media([]byte("%PDF-1.7"))}}, want: chat.KindInvalidRequest},
		{name: "API error", req: ImageRequest{Prompt: "p"}, status: 401, body: `{"error":{"message":"bad key","code":"invalid_api_key"}}`, want: chat.KindAuth},
		{name: "no image", req: ImageRequest{Prompt: "p"}, status: 200, body: `{"created":1,"data":[]}`, want: chat.KindServer},
		{name: "empty image", req: ImageRequest{Prompt: "p"}, status: 200, body: `{"created":1,"data":[{}]}`, want: chat.KindServer},
		{name: "bad base64", req: ImageRequest{Prompt: "p"}, status: 200, body: `{"created":1,"data":[{"b64_json":"%"}]}`, want: chat.KindServer},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := imageServer(t, func(w http.ResponseWriter, _ *http.Request) {
				if tc.status == 0 {
					t.Error("the request should fail locally")
				}
				respondJSON(w, tc.status, tc.body)
			})
			_, err := client.GenerateImage(context.Background(), tc.req)
			var ce *chat.Error
			if !errors.As(err, &ce) || ce.Kind != tc.want {
				t.Fatalf("got %v, want kind %s", err, tc.want)
			}
		})
	}
}
