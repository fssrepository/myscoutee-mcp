package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fssrepository/myscoutee-mcp/internal/api"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func testConfig(t testing.TB) Config {
	t.Helper()
	config, err := LoadConfig("testdata")
	if err != nil {
		t.Fatal(err)
	}
	return config
}

func TestConfiguredProductsKeepIdentityAndCatalogsIndependent(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/integrations/v1/connect" {
			t.Error("discovery probed a data operation")
		}
		fmt.Fprint(w, `{"connected":true,"profileId":"owner","operations":["alpha","beta"],"inviteGroups":[]}`)
	}))
	defer upstream.Close()
	client, _ := api.NewClient(upstream.URL, "token", "client")
	for _, name := range []string{"alpha", "beta", "alpha"} {
		config := testConfig(t)
		config.Name, config.Title, config.Instructions = name, name, name+" instructions"
		config.HelpResourcePrefix = name + "://help/"
		config.Operations = []api.Operation{{Name: name, Method: "GET", Path: "/" + name, Schema: map[string]any{"type": "object"}}}
		a, b := mcp.NewInMemoryTransports()
		server, err := New(client, true, config).Connect(context.Background(), a, nil)
		if err != nil {
			t.Fatal(err)
		}
		session, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(context.Background(), b, nil)
		if err != nil {
			t.Fatal(err)
		}
		initialized := session.InitializeResult()
		if initialized.ServerInfo.Name != name || initialized.Instructions != config.Instructions {
			t.Fatal("product identity or instructions crossed configuration boundaries")
		}
		tools, err := session.ListTools(context.Background(), nil)
		if err != nil || len(tools.Tools) != 4 {
			t.Fatalf("configured catalog: %+v %v", tools, err)
		}
		for _, tool := range tools.Tools {
			if tool.Name != name && tool.Name != "list_help_topics" && tool.Name != "read_help_topic" && tool.Name != "search_help" {
				t.Fatal("another product's operation was registered")
			}
		}
		resources, err := session.ListResources(context.Background(), nil)
		if err != nil || len(resources.Resources) != 2 {
			t.Fatal(resources, err)
		}
		for _, resource := range resources.Resources {
			if !strings.HasPrefix(resource.URI, config.HelpResourcePrefix) {
				t.Fatal("another product's help URI was registered")
			}
		}
		session.Close()
		server.Close()
	}
}

func TestConfigRejectsMissingMalformedAndAmbiguousInputs(t *testing.T) {
	if _, err := LoadConfig(""); err == nil {
		t.Fatal("missing product selection was accepted")
	}
	for _, test := range []struct{ name, product, contract string }{
		{"unknown product field", `{"unknown":true}`, `[]`},
		{"incomplete product", `{}`, `[]`},
		{"unsafe authorization scope", `{"name":"test","title":"Test","version":"1","helpResourcePrefix":"test://help/","instructions":"test","authorizationScope":"test\r"}`, `[]`},
		{"missing catalog", "", `null`},
		{"trailing JSON", "", `[] {}`},
		{"reserved tool", "", `[{"name":"search_help"}]`},
		{"invalid operation name", "", `[{"name":"7invalid","method":"GET"}]`},
		{"invalid method", "", `[{"name":"test","method":"CONNECT"}]`},
		{"external path", "", `[{"name":"test","method":"GET","path":"https://other.example","schema":{"type":"object"}}]`},
		{"unknown contract field", "", `[{"name":"test","extra":true}]`},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			product := []byte(test.product)
			if test.product == "" {
				var err error
				product, err = json.Marshal(testConfig(t))
				if err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(filepath.Join(dir, "product.json"), product, 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "contract.json"), []byte(test.contract), 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := LoadConfig(dir); err == nil {
				t.Fatal("invalid configuration was accepted")
			}
		})
	}
}
func TestConfigRequiresCompleteIdentityAndLocalContracts(t *testing.T) {
	dir := t.TempDir()
	write := func(name string, v any) {
		t.Helper()
		data, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(filepath.Join(dir, name+".json"), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	reject := func(reason string) {
		t.Helper()
		if _, err := LoadConfig(dir); err == nil || !strings.Contains(err.Error(), reason) {
			t.Fatalf("expected %q got %v", reason, err)
		}
	}
	reject("product.json")
	c := testConfig(t)
	write("product", c)
	reject("contract.json")
	write("contract", []api.Operation{})
	for _, field := range []*string{&c.Name, &c.Title, &c.Version, &c.Instructions, &c.AuthorizationScope} {
		keep := *field
		*field = ""
		write("product", c)
		reject("requires name")
		*field = keep
	}
	for _, prefix := range []string{"%", "relative/", "test://help/?lang=/", "test://help/#section/", "test://help"} {
		changed := c
		changed.HelpResourcePrefix = prefix
		write("product", changed)
		reject("helpResourcePrefix")
	}
	write("product", c)
	op := api.Operation{Name: "groups", Method: "GET", Path: "/groups", Schema: map[string]any{"type": "object"}}
	write("contract", []api.Operation{op, op})
	reject("duplicate")
	for _, path := range []string{"%", "relative", "//host/api", "/api?x=1", "/api#frag"} {
		invalid := op
		invalid.Path = path
		write("contract", []api.Operation{invalid})
		reject("relative API path")
	}
	op.Schema["type"] = "string"
	write("contract", []api.Operation{op})
	reject("object input schema")
	op.Schema["type"] = "object"
	op.AuthorizedGroupArgument = "groupId"
	write("contract", []api.Operation{op})
	reject("missing authorizedGroupArgument")
	op.Schema["properties"] = map[string]any{"other": map[string]any{}}
	write("contract", []api.Operation{op})
	reject("missing authorizedGroupArgument")
	if err := os.WriteFile(filepath.Join(dir, "contract.json"), make([]byte, 2<<20+1), 0600); err != nil {
		t.Fatal(err)
	}
	reject("bounded")
	if err := readConfig(dir, &c); err == nil || !strings.Contains(err.Error(), "bounded") {
		t.Fatal("directory read", err)
	}
}
