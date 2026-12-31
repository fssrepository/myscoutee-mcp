package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func testClient(t *testing.T, h http.HandlerFunc) *Client {
	t.Helper()
	return clientWithHandler(t, "alice", "desktop", h)
}

func clientWithHandler(t *testing.T, token, identity string, h http.HandlerFunc) *Client {
	t.Helper()
	c, err := NewClient("https://api.example/api/", token, identity)
	if err != nil {
		t.Fatal(err)
	}
	c.HTTP.Transport = responseTransport(func(r *http.Request) (*http.Response, error) {
		if r.Body != nil {
			defer r.Body.Close()
		}
		r = r.Clone(r.Context())
		if r.Body == nil {
			r.Body = http.NoBody
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		return rec.Result(), nil
	})
	return c
}

func TestConnectionIsBoundToRequestAndIdentity(t *testing.T) {
	var calls atomic.Int32
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method != "POST" || r.URL.Path != "/api/integrations/v1/connect" || r.Header.Get("Authorization") != "Bearer bob" || r.Header.Get("X-MyScoutee-Client-Id") != "" {
			t.Error("wrong handshake or client identity")
		}
		fmt.Fprint(w, `{"connected":true,"profileId":"b","operations":["events.list"],"inviteGroups":[]}`)
	})
	ctx := c.WithConnection(t.Context(), Connection{Connected: true, ProfileID: "a", Operations: []string{"profile.read"}})
	original, err := c.Connection(ctx)
	if err != nil || original.ProfileID != "a" || !original.Allows("profile.read") || original.Allows("events.list") || calls.Load() != 0 {
		t.Fatal("handshake not reused within request")
	}
	other := c.OAuthClient("bob")
	for _, request := range []context.Context{ctx, t.Context()} {
		got, err := other.Connection(request)
		if err != nil || got.ProfileID != "b" || !got.Allows("events.list") || got.Allows("profile.read") {
			t.Fatalf("incorrect permissions: %+v %v", got, err)
		}
	}
	if c.Token != "alice" || c.ClientID != "desktop" || calls.Load() != 2 {
		t.Fatal("identity or cache shared across requests")
	}
	anonymous := c.OAuthClient("")
	if _, err := anonymous.Connection(ctx); err == nil {
		t.Fatal("anonymous handshake accepted")
	}
	if _, err := anonymous.Call(ctx, testOperation(), nil); err == nil {
		t.Fatal("anonymous operation accepted")
	}
}

func TestHandshakeRequiresExplicitCapabilities(t *testing.T) {
	for _, body := range []string{
		`{"connected":false,"profileId":"p","operations":[],"inviteGroups":[]}`,
		`{"connected":true,"operations":[],"inviteGroups":[]}`,
		`{"connected":true,"profileId":"p","inviteGroups":[]}`,
		`{"connected":true,"profileId":"p","operations":[]}`,
	} {
		c := testClient(t, func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, body) })
		if got, err := c.Connection(t.Context()); err == nil || got.Connected {
			t.Errorf("accepted incomplete handshake %s", body)
		}
	}
}

func TestOperationSeparatesPathQueryAndBody(t *testing.T) {
	var calls atomic.Int32
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		body, _ := io.ReadAll(r.Body)
		if r.Method != "PATCH" || r.URL.EscapedPath() != "/api/integrations/v1/events/a%20b%3F%23" || r.URL.RawQuery != "q=A%26B%2BC" || string(body) != `{"approved":true}` || r.Header.Get("Content-Type") != "application/json" {
			t.Errorf("wrong request %s %s %s", r.Method, r.URL, body)
		}
		fmt.Fprint(w, `{"ok":true}`)
	})
	op := testOperation()
	op.Method = "PATCH"
	op.Parameters = append(op.Parameters, Parameter{Name: "q", In: "query"}, Parameter{Name: "optional", In: "query"})
	got, err := c.Call(t.Context(), op, map[string]any{"externalId": "a b?#", "q": "A&B+C", "request": map[string]bool{"approved": true}, "ignored": 42})
	if err != nil || got.(map[string]any)["ok"] != true {
		t.Fatalf("%v %v", got, err)
	}
	for _, args := range []map[string]any{nil, {"externalId": "id", "request": make(chan int)}} {
		if _, err := c.Call(t.Context(), op, args); err == nil {
			t.Fatal("invalid operation accepted")
		}
	}
	if calls.Load() != 1 {
		t.Fatal("invalid request sent")
	}
}

func TestEventsWireContractAndErrors(t *testing.T) {
	for _, tc := range []struct {
		name, action, method, suffix, body string
		status                             int
	}{
		{"list", "list", "GET", "", `{"result":{"events":[]}}`, 200},
		{"subscribe", "subscribe", "POST", "/subscribe", `{"result":{"id":"a"}}`, 200},
		{"unsubscribe", "unsubscribe", "POST", "/unsubscribe", `{"result":{}}`, 200},
		{"rejected", "subscribe", "POST", "/subscribe", `{"error":{"code":-32602,"message":"invalid delivery","data":{"reason":"missing"}}}`, 200},
		{"no payload", "list", "GET", "", `{}`, 200},
		{"denied", "list", "GET", "", "private backend body", 403},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
				b, _ := io.ReadAll(r.Body)
				if r.Method != tc.method || r.URL.Path != "/api/integrations/v1/mcp/events"+tc.suffix || r.Header.Get("Authorization") != "Bearer alice" || tc.method == "GET" && len(b) != 0 || tc.method == "POST" && string(b) != `{"name":"joined"}` {
					t.Error("invalid event request")
				}
				w.WriteHeader(tc.status)
				fmt.Fprint(w, tc.body)
			})
			got, err := c.Events(t.Context(), tc.action, map[string]string{"name": "joined"})
			switch tc.name {
			case "rejected":
				var e *EventError
				if !errors.As(err, &e) || e.Code != -32602 || e.Error() != "invalid delivery" || string(e.Data) != `{"reason":"missing"}` {
					t.Fatalf("protocol error lost %v", err)
				}
			case "denied":
				var e *HTTPError
				if !errors.As(err, &e) || e.Status != 403 || strings.Contains(err.Error(), tc.body) {
					t.Fatal("backend error not sanitized")
				}
			case "no payload":
				if err == nil || got != nil {
					t.Fatal("missing result accepted")
				}
			default:
				if err != nil || !json.Valid(got) || string(got) != strings.TrimSuffix(strings.TrimPrefix(tc.body, `{"result":`), "}") {
					t.Fatalf("%s %v", got, err)
				}
			}
		})
	}
	if _, err := (&Client{}).Events(t.Context(), "unknown", nil); err == nil {
		t.Fatal("unknown event method accepted")
	}
}

func TestPublicHelpIsAnonymousAndBounded(t *testing.T) {
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" || r.Header.Get("X-MyScoutee-Client-Id") != "" || r.URL.Path != "/api/help/active" {
			t.Error("public help sent private headers")
		}
		switch r.URL.Query().Get("lang") {
		case "hu&en":
			fmt.Fprint(w, `"help"`)
		case "long":
			fmt.Fprint(w, `"`+strings.Repeat("x", 2<<20)+`"`)
		default:
			fmt.Fprint(w, "invalid")
		}
	})
	var result string
	if err := c.GetHelp(t.Context(), "hu&en", &result); err != nil || result != "help" {
		t.Fatal(result, err)
	}
	for _, lang := range []string{"long", "invalid"} {
		if err := c.GetHelp(t.Context(), lang, &result); err == nil {
			t.Fatal("invalid response accepted")
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := c.GetHelp(ctx, "hu", &result); err == nil {
		t.Fatal("cancelled request succeeded")
	}
}

type responseTransport func(*http.Request) (*http.Response, error)

func (f responseTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestClientOriginAndResponseLimits(t *testing.T) {
	for _, base := range []string{"%", "https:///api", "https://user@api.test", "https://api.test?q=test", "https://api.test#test", "file://host/a", "http://host.example"} {
		if _, err := NewClient(base, "secret", "desktop"); err == nil {
			t.Errorf("accepted origin %s", base)
		}
	}
	for _, base := range []string{"http://localhost", "http://127.0.0.1", "http://[::1]", "https://api.test"} {
		if _, err := NewClient(base, "secret", "desktop"); err != nil {
			t.Errorf("%s: %v", base, err)
		}
	}
	c, err := NewClient("https://api.test", "secret", "desktop")
	if err != nil {
		t.Fatal(err)
	}
	op := Operation{Method: "GET", Path: "/{id}", Parameters: []Parameter{{Name: "id", In: "path"}, {Name: "ignored", In: "header"}}}
	calls := 0
	c.HTTP.Transport = responseTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.URL.Path != "/integrations/v1/item" || r.URL.RawQuery != "" || r.Header.Get("Authorization") != "Bearer secret" {
			t.Fatal("unrecognized parameter influenced request")
		}
		if calls == 1 {
			return &http.Response{StatusCode: 103, Body: http.NoBody}, nil
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(brokenReader{})}, nil
	})
	for _, id := range []string{"", ".", "..", "a/b", "a\\b"} {
		if _, err := c.Call(t.Context(), op, map[string]any{"id": id}); err == nil {
			t.Error(id)
		}
	}
	if calls != 0 {
		t.Fatal("invalid id reached API")
	}
	if err := c.request(t.Context(), "not valid", "/", nil, false, nil); err == nil {
		t.Fatal("invalid method")
	}
	for _, reason := range []string{"HTTP 103", "unable to read bounded"} {
		if _, err := c.Call(t.Context(), op, map[string]any{"id": "item", "ignored": "test"}); err == nil || !strings.Contains(err.Error(), reason) {
			t.Fatal(err)
		}
	}
}

type brokenReader struct{}

func (brokenReader) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }
