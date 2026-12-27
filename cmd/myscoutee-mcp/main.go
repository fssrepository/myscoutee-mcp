package main

import (
	"context"
	"github.com/fssrepository/myscoutee-mcp/internal/api"
	"github.com/fssrepository/myscoutee-mcp/internal/server"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
)

var exitProcess = os.Exit

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], (*mcp.Server).Run, (*http.Server).ListenAndServe)
	cancel()
	exitProcess(code)
}

func run(ctx context.Context, args []string, stdio func(*mcp.Server, context.Context, mcp.Transport) error, listen func(*http.Server) error) int {
	if len(args) == 1 && args[0] == "healthcheck" {
		probe := &http.Client{Timeout: 2 * time.Second}
		response, err := probe.Get("http://127.0.0.1:8080/healthz")
		if err != nil {
			return 1
		}
		defer response.Body.Close()
		if response.StatusCode != http.StatusOK {
			return 1
		}
		return 0
	}
	config, err := server.LoadConfig(os.Getenv("MCP_CONFIG_DIR"))
	if err != nil {
		log.Print(err)
		return 1
	}
	client, err := api.NewClient(os.Getenv("MYSCOUTEE_API_BASE_URL"), os.Getenv("MYSCOUTEE_API_TOKEN"), os.Getenv("MYSCOUTEE_CLIENT_ID"))
	if err != nil {
		log.Print(err)
		return 1
	}
	if publicBase := os.Getenv("MYSCOUTEE_PUBLIC_API_BASE_URL"); publicBase != "" {
		public, err := api.NewClient(publicBase, "", "")
		if err != nil {
			log.Print(err)
			return 1
		}
		client.PublicBase = public.Base
	}
	switch os.Getenv("MYSCOUTEE_MCP_TRANSPORT") {
	case "", "stdio":
		if err = stdio(server.New(client, client.Token != "", config), ctx, &mcp.StdioTransport{}); err != nil && ctx.Err() == nil {
			log.Print("MCP transport failed")
			return 1
		}
	case "http":
		handler, err := server.PublicHandler(client, config)
		if err != nil {
			log.Print(err)
			return 1
		}
		addr := os.Getenv("MYSCOUTEE_MCP_LISTEN")
		if addr == "" {
			addr = "127.0.0.1:8080"
		}
		httpServer := &http.Server{Addr: addr, Handler: handler, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 25 * time.Second, WriteTimeout: 30 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 16 * 1024}
		go func() {
			<-ctx.Done()
			shutdown, stop := context.WithTimeout(context.Background(), 5*time.Second)
			defer stop()
			_ = httpServer.Shutdown(shutdown)
		}()
		if err = listen(httpServer); err != nil && err != http.ErrServerClosed {
			log.Print("MCP HTTP transport failed")
			return 1
		}
	default:
		log.Print("MYSCOUTEE_MCP_TRANSPORT must be stdio or http")
		return 1
	}
	return 0
}
