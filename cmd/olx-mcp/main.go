// Command olx-mcp is an MCP server (stdio) for OLX.ua.
//
// stdout is the protocol channel: nothing else may ever be written to it.
// Diagnostics go to stderr.
package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"sync"
	"syscall"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"olx-mcp/internal/olx"
	"olx-mcp/internal/server"
	"olx-mcp/internal/store"
)

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "version", "--version", "-version":
			fmt.Println("olx-mcp", olx.Version)
			return
		case "help", "--help", "-h":
			fmt.Fprint(os.Stderr, usage)
			return
		default:
			fmt.Fprintf(os.Stderr, "unknown argument %q\n\n%s", os.Args[1], usage)
			os.Exit(2)
		}
	}

	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Opened on first use. A failure is returned to that call only and is NOT
	// remembered: the next watch tool call tries again (a full disk or a missing
	// directory is often transient). Success is cached for the process lifetime.
	var (
		mu sync.Mutex
		st *store.Store
	)
	openStore := func() (*store.Store, error) {
		mu.Lock()
		defer mu.Unlock()
		if st != nil {
			return st, nil
		}
		path := store.DefaultPath()
		s, err := store.Open(path)
		if err != nil {
			err = fmt.Errorf("opening watch database %s: %w", path, err)
			log.Error("store", "err", err)
			return nil, err
		}
		st = s
		return st, nil
	}
	defer func() {
		mu.Lock()
		defer mu.Unlock()
		if st != nil {
			st.Close()
		}
	}()

	srv := server.New(olx.New(olx.ConfigFromEnv()), openStore, olx.Version)
	if err := srv.Run(ctx, &mcp.StdioTransport{}); err != nil && ctx.Err() == nil {
		log.Error("server stopped", "err", err)
		os.Exit(1)
	}
}

const usage = `olx-mcp - OLX.ua MCP server (speaks MCP over stdio)

usage: olx-mcp [version|help]

environment:
  OLX_MCP_DB           watch database (default $XDG_DATA_HOME/olx-mcp/state.sqlite3)
  OLX_RATE_INTERVAL    minimum gap between any two OLX requests (default 1.2s)
  OLX_COOLDOWN         how long to stop all requests after HTTP 403 (default 10m)
  OLX_CACHE_TTL        how long search/ad results stay fresh (default 10m)
  OLX_BASE_URL, OLX_USER_AGENT, OLX_API_VERSION, OLX_SITECODE, OLX_LANG
`
