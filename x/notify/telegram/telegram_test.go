package telegram

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/coldcoder126/rein/x/notify"
)

type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestErrorsDoNotContainToken(t *testing.T) {
	const secret = "SECRET"
	respond := func(status int, location string) roundTripper {
		return func(r *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: status, Header: http.Header{"Location": {location}}, Body: http.NoBody, Request: r}, nil
		}
	}
	fail := func(err error) roundTripper {
		return func(*http.Request) (*http.Response, error) { return nil, err }
	}
	tests := []struct {
		name      string
		token     string
		transport roundTripper
		want      string
		is        error
	}{
		{"invalid request", secret + "%ZZ", nil, "telegram: invalid request", nil},
		{"network failure", secret, fail(errors.New("dial " + secret)), "telegram: request failed", nil},
		{"canceled", secret, fail(context.Canceled), "telegram: context canceled", context.Canceled},
		{"timeout", secret, fail(context.DeadlineExceeded), "telegram: context deadline exceeded", context.DeadlineExceeded},
		{"invalid redirect", secret, respond(307, "http://h/"+secret+"%ZZ"), "telegram: request failed", nil},
		{"client error", secret, respond(401, ""), "telegram: HTTP 401", nil},
		{"server error", secret, respond(502, ""), "telegram: HTTP 502", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			n := New(tt.token, "1")
			n.client.Transport = tt.transport
			err := n.Notify(context.Background(), notify.Message{Body: "x"})
			if err == nil || err.Error() != tt.want {
				t.Fatalf("got %v, want %q", err, tt.want)
			}
			if tt.is != nil && !errors.Is(err, tt.is) {
				t.Fatalf("%v should match %v", err, tt.is)
			}
			for e := err; e != nil; e = errors.Unwrap(e) {
				if strings.Contains(e.Error(), secret) {
					t.Fatalf("the error chain contains the token: %v", e)
				}
			}
		})
	}
}
