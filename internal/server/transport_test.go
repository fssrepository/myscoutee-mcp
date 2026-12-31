package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/fssrepository/myscoutee-mcp/internal/api"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestEventDiscoveryRequiresCapabilities(t *testing.T) {
	for _, payload := range []string{"{", "[]", `{"capabilities":null}`, `{"capabilities":{"tools":{}}}`} {
		handler := eventDiscovery(func(context.Context, string, mcp.Request) (mcp.Result, error) {
			return &eventResult{payload: json.RawMessage(payload)}, nil
		})
		result, err := handler(t.Context(), "server/discover", nil)
		if strings.Contains(payload, "tools") {
			raw, encodeErr := json.Marshal(result)
			if err != nil || encodeErr != nil || !strings.Contains(string(raw), `"events":{}`) || !strings.Contains(string(raw), `"tools":{}`) {
				t.Fatal("capability merge", err)
			}
		} else if err == nil {
			t.Errorf("accepted discovery %s", payload)
		}
	}
}
func TestEventCatalogPaginationAndBackendFailure(t *testing.T) {
	client := mockAPI(t, "", "", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.URL.Path != "/integrations/v1/mcp/events" {
			t.Error("wrong catalog request")
		}
		fmt.Fprint(w, `{"result":{"events":[]}}`)
	})
	list := handleEvent(client, "list")
	for _, params := range []*eventParams{nil, {Cursor: new(string)}} {
		if result, err := list(t.Context(), nil, params); err != nil || string(result.payload) != `{"events":[]}` {
			t.Fatal("initial page", err)
		}
	}
	cursor := "page2"
	if _, err := list(t.Context(), nil, &eventParams{Cursor: &cursor}); err == nil || !strings.Contains(err.Error(), "no additional pages") {
		t.Fatal("unexpected cursor", err)
	}
	client.HTTP.Transport = handlerTransport{}
	if _, err := list(t.Context(), nil, nil); err == nil || !strings.Contains(err.Error(), "unavailable") {
		t.Fatal("catalog outage", err)
	}
}
func TestPublicHandlerRejectsInvalidMetadataAndProtectsPrivateErrors(t *testing.T) {
	config := testConfig(t)
	for _, base := range []string{"%", "/relative"} {
		if _, err := PublicHandler(&api.Client{Base: base}, config); err == nil {
			t.Fatal("accepted invalid public base")
		}
	}
	for _, status := range []int{401, 403, 503, 200} {
		client := mockAPI(t, "", "", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(status); fmt.Fprint(w, "private details") })
		handler, err := PublicHandler(client, config)
		if err != nil {
			t.Fatal(err)
		}
		w := httptest.NewRecorder()
		r := httptest.NewRequest("POST", "/mcp/private", nil)
		r.Header.Set("Authorization", "Bearer mca_"+strings.Repeat("a", 43))
		handler.ServeHTTP(w, r)
		challenge := status == 401 || status == 403
		if challenge && w.Code != 401 || !challenge && w.Code != 503 || challenge != (w.Header().Get("WWW-Authenticate") != "") || strings.Contains(w.Body.String(), "private details") {
			t.Fatalf("status %d got %d", status, w.Code)
		}
	}
	rec := httptest.NewRecorder()
	protected := privateResponse{rec}
	protected.Header().Set("Cache-Control", "public")
	protected.WriteHeader(http.StatusAccepted)
	if protected.Unwrap() != rec || rec.Code != 202 || rec.Result().Header.Get("Cache-Control") != "private, no-store, no-transform" {
		t.Fatal("private response headers")
	}
}
func TestApprovedGroupInviteReachesConfiguredOperation(t *testing.T) {
	client := mockAPI(t, "token", "client", func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/integrations/v1/connect":
			fmt.Fprint(w, `{"connected":true,"profileId":"owner","accessMode":"full","operations":["inviteGroupParticipants"],"inviteGroups":[{"id":"g1","name":"First"},{"id":"g2","name":"Second"}]}`)
		case "/integrations/v1/groups/g2/invites":
			var request struct {
				ParticipantIDs []string `json:"participantIds"`
			}
			if r.Method != "POST" || r.URL.RawQuery != "" || json.NewDecoder(r.Body).Decode(&request) != nil || len(request.ParticipantIDs) != 1 || request.ParticipantIDs[0] != "p" {
				t.Error("wrong invitation scope", r.URL)
			}
			fmt.Fprint(w, `{"invited":1}`)
		default:
			t.Error(r.URL.Path)
			w.WriteHeader(404)
		}
	})
	ctx := t.Context()
	a, b := mcp.NewInMemoryTransports()
	ss, err := New(client, true, testConfig(t)).Connect(ctx, a, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ss.Close()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(ctx, b, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	result, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "inviteGroupParticipants", Arguments: map[string]any{"groupId": "g2", "request": map[string]any{"participantIds": []string{"p"}}}})
	if err != nil || result.IsError {
		t.Fatal("authorized invite", err, result)
	}
}

type interruptedHelp struct{}

func (interruptedHelp) Read([]byte) (int, error) { return 0, fmt.Errorf("read failed") }

func TestHelpResourcesDiscardIncompleteContent(t *testing.T) {
	c, _ := fixture(t)
	result, err := ReadHelp(t.Context(), c, "en", "groups", "", false)
	if err != nil || len(result.Sections) != 1 || !strings.Contains(result.Sections[0].Text, "Keep permissions") {
		t.Fatal("missing selected topic text", err)
	}
	if plainText(interruptedHelp{}) != "" {
		t.Fatal("partial text returned")
	}
	if data, err := jsonResource("test://help/en", json.RawMessage("bad json")); err == nil || data != nil {
		t.Fatal("invalid resource returned")
	}
}
func TestDiscoveryMiddlewarePreservesOtherSDKResponses(t *testing.T) {
	unchanged := &mcp.ListResourcesResult{}
	next := func(context.Context, string, mcp.Request) (mcp.Result, error) { return unchanged, nil }
	result, err := connectionTools(nil)(next)(t.Context(), "tools/list", nil)
	if err != nil || result != unchanged {
		t.Fatal("middleware rewrote a different result type", err)
	}
}
func TestEventRegistrationRejectsReservedMethods(t *testing.T) {
	s := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	defer func() {
		if failure := recover(); failure == nil || !strings.Contains(fmt.Sprint(failure), "tools/list") {
			t.Fatal("missing method conflict", failure)
		}
	}()
	registerEventMethod(s, "tools/list", handleEvent(nil, "list"))
}

// Route the real API client through a controlled handler without opening a socket.
type handlerTransport struct{ handler http.Handler }

func (h handlerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Body != nil {
		defer req.Body.Close()
	}
	if h.handler == nil {
		return nil, fmt.Errorf("upstream unavailable")
	}
	recorder := httptest.NewRecorder()
	h.handler.ServeHTTP(recorder, req)
	return recorder.Result(), nil
}

func mockAPI(t *testing.T, token, clientID string, handler http.HandlerFunc) *api.Client {
	t.Helper()
	client, err := api.NewClient("https://api.example", token, clientID)
	if err != nil {
		t.Fatal(err)
	}
	client.HTTP.Transport = handlerTransport{handler}
	return client
}
