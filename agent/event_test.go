package agent

import (
	"context"
	"testing"

	"github.com/coldcoder126/rein/chat"
	"github.com/coldcoder126/rein/chat/chattest"
)

func TestEventDeltaAccessors(t *testing.T) {
	client := chattest.NewClient(func(_ context.Context, b *chat.Builder) {
		b.ThinkingDelta("想一想")
		b.TextDelta("你")
		b.TextDelta("好")
		b.Done("")
	})
	var text, thinking string
	if _, err := (&Agent{Model: client}).Run(context.Background(), Input{
		Messages: user("hi"),
		Emit: func(_ context.Context, event Event) error {
			text += event.TextDelta()
			thinking += event.ThinkingDelta()
			return nil
		},
	}); err != nil {
		t.Fatal(err)
	}
	if text != "你好" || thinking != "想一想" {
		t.Fatalf("delta accessors should only return content on the matching events: %q %q", text, thinking)
	}
}
