package openai

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/coldcoder126/rein/chat"
)

func TestNewRequiresAModel(t *testing.T) {
	if client, err := New(Config{APIKey: "test"}); err == nil || client != nil {
		t.Fatalf("New without a model should fail: %v", err)
	}
}

func TestInfoDescribesEndpointAndModel(t *testing.T) {
	compatible := Endpoint{
		Provider: "compat",
		BaseURL:  "https://compat.example",
		Compat:   Compat{NoStoreParams: true, NoStructuredOutput: true, NoToolSearch: true},
	}
	info := mustNew(Config{Endpoint: compatible, Model: Model{Name: "m", MaxInputTokens: 1_000_000, MaxOutputTokens: 384_000}}).Info()
	if info.MaxInputTokens != 1_000_000 || info.MaxOutputTokens != 384_000 || info.Provider != "compat" || info.API != API || info.Model != "m" {
		t.Fatalf("the endpoint should set the provider and the model its limits: %+v", info)
	}
	if !info.AcceptsMedia("audio/wav") || info.AcceptsMedia("video/mp4") || info.StructuredOutput || info.FileScope != "" {
		t.Fatalf("media should be passed through, structured output and files off: %+v", info)
	}
	if info := mustNew(Config{Model: Model{Name: "m"}}).Info(); info.MaxInputTokens != 0 || info.MaxOutputTokens != 0 || !info.StructuredOutput {
		t.Fatalf("a model lacks nothing unless it says so, and declares no limits by default: %+v", info)
	}
}

func TestInfoImageReplayFollowsTextOnly(t *testing.T) {
	if !mustNew(Config{Model: plain}).Info().ImageOutput || mustNew(Config{Model: plain, Endpoint: Endpoint{Compat: Compat{NoMedia: true}}}).Info().ImageOutput {
		t.Fatal("ImageOutput should be off with TextOnly")
	}
}

// Plain http is accepted for loopback addresses, and for any host with AllowHTTP.
func TestNewChecksPlainHTTPBaseURL(t *testing.T) {
	for url, ok := range map[string]bool{
		"https://api.example.com/v1": true, "http://127.0.0.1:8080/v1": true, "http://localhost/v1": true, "http://[::1]:9/v1": true,
		"http://45.32.49.126:8080/v1": false, "http://api.example.com/v1": false,
	} {
		_, err := New(Config{Model: luna, Endpoint: Endpoint{BaseURL: url}})
		if (err == nil) != ok {
			t.Fatalf("%s: got %v, want ok=%v", url, err, ok)
		}
	}
	if _, err := New(Config{Model: luna, Endpoint: Endpoint{BaseURL: "http://45.32.49.126:8080/v1", AllowHTTP: true}}); err != nil {
		t.Fatalf("AllowHTTP should accept any http address: %v", err)
	}
}

// Over plain http, to loopback or with AllowHTTP to another host, the key from Config is sent through the configured
// HTTP client and its hooks, and OPENAI_API_KEY is not read.
func TestPlainHTTPSendsTheKey(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "sk-env")
	hosts := []string{"127.0.0.1"}
	if ip := lanIP(); ip != "" {
		hosts = append(hosts, ip)
	}
	for _, host := range hosts {
		ln, err := net.Listen("tcp", net.JoinHostPort(host, "0"))
		if err != nil {
			t.Fatal(err)
		}
		var auth string
		server := &httptest.Server{Listener: ln, Config: &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			auth = r.Header.Get("Authorization")
			serveEvents(ev("response.created", created), completed(""))(w, r)
		})}}
		server.Start()
		hooked := false
		client := mustNew(Config{Model: plain, APIKey: "sk-test",
			Endpoint:  Endpoint{BaseURL: server.URL + "/", AllowHTTP: true},
			HTTPHooks: chat.HTTPHooks{OnPayload: func(context.Context, []byte) []byte { hooked = true; return nil }}})
		if _, err := chat.Complete(context.Background(), client, chat.Request{Messages: []chat.Message{chat.NewUserTextMessage("hi")}}); err != nil {
			t.Fatalf("%s: %v", host, err)
		}
		server.Close()
		if auth != "Bearer sk-test" || !hooked {
			t.Fatalf("%s: Authorization %q, hooks ran %v", host, auth, hooked)
		}
	}
}

// lanIP returns a non-loopback IPv4 address of this machine, or "" when it has none.
func lanIP() string {
	addrs, _ := net.InterfaceAddrs()
	for _, addr := range addrs {
		if ipNet, ok := addr.(*net.IPNet); ok && !ipNet.IP.IsLoopback() && ipNet.IP.To4() != nil {
			return ipNet.IP.String()
		}
	}
	return ""
}
