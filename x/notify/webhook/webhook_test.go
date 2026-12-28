package webhook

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

func TestErrorsDoNotContainURL(t *testing.T) {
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
		url       string
		transport roundTripper
		want      string
		is        error
	}{
		{"invalid request", "http://h/" + secret + "%ZZ", nil, "webhook: invalid request", nil},
		{"network failure", "http://h/" + secret, fail(errors.New("dial " + secret)), "webhook: request failed", nil},
		{"canceled", "http://h/" + secret, fail(context.Canceled), "webhook: context canceled", context.Canceled},
		{"timeout", "http://h/" + secret, fail(context.DeadlineExceeded), "webhook: context deadline exceeded", context.DeadlineExceeded},
		{"invalid redirect", "http://h/" + secret, respond(307, "http://h/"+secret+"%ZZ"), "webhook: request failed", nil},
		{"client error", "http://h/" + secret, respond(401, ""), "webhook: HTTP 401", nil},
		{"server error", "http://h/" + secret, respond(502, ""), "webhook: HTTP 502", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			n := New(tt.url)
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
					t.Fatalf("the error chain contains the URL: %v", e)
				}
			}
		})
	}
}
