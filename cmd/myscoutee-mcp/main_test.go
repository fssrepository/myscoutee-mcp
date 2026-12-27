package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type probeTransport int

func (p probeTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method != "GET" || r.URL.String() != "http://127.0.0.1:8080/healthz" || r.Header.Get("Authorization") != "" {
		return nil, errors.New("unexpected health probe")
	}
	if p == 0 {
		return nil, errors.New("offline")
	}
	return &http.Response{StatusCode: int(p), Body: http.NoBody}, nil
}

func TestHealthcheckExitsWithoutConfiguration(t *testing.T) {
	oldArgs, oldExit, previous := os.Args, exitProcess, http.DefaultTransport
	t.Cleanup(func() { os.Args, exitProcess, http.DefaultTransport = oldArgs, oldExit, previous })
	os.Args = []string{"mcp", "healthcheck"}
	t.Setenv("MCP_CONFIG_DIR", "")
	for status, want := range map[int]int{0: 1, 503: 1, 200: 0} {
		got := -1
		http.DefaultTransport = probeTransport(status)
		exitProcess = func(code int) { got = code }
		main()
		if got != want {
			t.Fatalf("health %d returned %d", status, got)
		}
	}
}
func commandEnv(t *testing.T) {
	t.Helper()
	t.Setenv("MCP_CONFIG_DIR", "../../internal/server/testdata")
	t.Setenv("MYSCOUTEE_API_BASE_URL", "https://api.example.org")
	for _, name := range []string{"MYSCOUTEE_API_TOKEN", "MYSCOUTEE_CLIENT_ID", "MYSCOUTEE_PUBLIC_API_BASE_URL", "MYSCOUTEE_MCP_LISTEN", "MYSCOUTEE_MCP_TRANSPORT"} {
		t.Setenv(name, "")
	}
}
func TestInvalidCommandConfigurationStopsBeforeTransport(t *testing.T) {
	for _, tc := range []struct{ name, value string }{
		{"MCP_CONFIG_DIR", ""}, {"MYSCOUTEE_API_BASE_URL", "relative"}, {"MYSCOUTEE_PUBLIC_API_BASE_URL", "ftp://invalid.test"}, {"MYSCOUTEE_MCP_TRANSPORT", "unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			commandEnv(t)
			t.Setenv(tc.name, tc.value)
			if run(t.Context(), []string{"start"}, nil, nil) != 1 {
				t.Fatal("invalid configuration accepted")
			}
		})
	}
	commandEnv(t)
	t.Setenv("MYSCOUTEE_MCP_TRANSPORT", "http")
	t.Setenv("MYSCOUTEE_API_TOKEN", "user")
	t.Setenv("MYSCOUTEE_CLIENT_ID", "client")
	if run(t.Context(), nil, nil, nil) != 1 {
		t.Fatal("personal key accepted by HTTP")
	}
}
func TestStdioShutdownAndFailure(t *testing.T) {
	commandEnv(t)
	for _, tc := range []struct {
		transport    string
		cancel, fail bool
		want         int
	}{{"", false, false, 0}, {"stdio", true, true, 0}, {"stdio", false, true, 1}} {
		t.Setenv("MYSCOUTEE_MCP_TRANSPORT", tc.transport)
		ctx, cancel := context.WithCancel(t.Context())
		calls := 0
		code := run(ctx, nil, func(server *mcp.Server, c context.Context, transport mcp.Transport) error {
			calls++
			if _, ok := transport.(*mcp.StdioTransport); !ok || c != ctx || server == nil {
				t.Fatal("unexpected transport")
			}
			if tc.cancel {
				cancel()
			}
			if tc.fail {
				return errors.New("connection ended")
			}
			return nil
		}, nil)
		cancel()
		if calls != 1 || code != tc.want {
			t.Fatal(tc, calls, code)
		}
	}
}
func TestHTTPCommandAddressTimeoutsAndShutdown(t *testing.T) {
	commandEnv(t)
	t.Setenv("MYSCOUTEE_MCP_TRANSPORT", "http")
	t.Setenv("MYSCOUTEE_PUBLIC_API_BASE_URL", "https://public.example.org/api")
	for _, tc := range []struct {
		addr string
		err  error
		want int
	}{{"", http.ErrServerClosed, 0}, {"127.0.0.1:0", errors.New("bind failed"), 1}, {"127.0.0.1:0", nil, 0}} {
		t.Setenv("MYSCOUTEE_MCP_LISTEN", tc.addr)
		ctx, cancel := context.WithCancel(t.Context())
		stopped := make(chan struct{})
		code := run(ctx, nil, nil, func(s *http.Server) error {
			want := tc.addr
			if want == "" {
				want = "127.0.0.1:8080"
			}
			if s.Addr != want || s.ReadHeaderTimeout != 5*time.Second || s.MaxHeaderBytes != 16384 {
				t.Fatal("unexpected HTTP limits or binding")
			}
			w := httptest.NewRecorder()
			s.Handler.ServeHTTP(w, httptest.NewRequest("GET", "/healthz", nil))
			if w.Code != 200 {
				t.Fatal(w.Code)
			}
			s.RegisterOnShutdown(func() { close(stopped) })
			return tc.err
		})
		cancel()
		if code != tc.want {
			t.Fatal(tc, code)
		}
		select {
		case <-stopped:
		case <-time.After(2 * time.Second):
			t.Fatal("server did not stop")
		}
	}
}
