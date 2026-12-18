package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// The test binary doubles as the server: with OLX_MCP_TEST_MAIN=1 it runs main()
// exactly as the real executable would, with real stdio. No separate build is needed
// and nothing can reach the network (see session()).
func TestMain(m *testing.M) {
	if os.Getenv("OLX_MCP_TEST_MAIN") == "1" {
		main()
		return
	}
	os.Exit(m.Run())
}

// session starts the server as a subprocess and completes the MCP handshake over
// its real stdin/stdout. A byte on stdout that is not protocol would make Connect fail.
func session(t *testing.T, db string) *mcp.ClientSession {
	t.Helper()
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(),
		"OLX_MCP_TEST_MAIN=1",
		"OLX_MCP_DB="+db,
		// belt and braces: any request that did escape would hit a dead proxy, not OLX
		"HTTPS_PROXY=http://127.0.0.1:1", "HTTP_PROXY=http://127.0.0.1:1", "NO_PROXY=",
	)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "e2e"}, nil).Connect(ctx, &mcp.CommandTransport{Command: cmd}, nil)
	if err != nil {
		t.Fatalf("handshake over stdio failed (is something else writing to stdout?): %v", err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	return cs
}

func call(t *testing.T, cs *mcp.ClientSession, tool string, args map[string]any) (string, bool) {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		t.Fatalf("%s: protocol error: %v", tool, err)
	}
	var b strings.Builder
	for _, c := range res.Content {
		b.WriteString(c.(*mcp.TextContent).Text)
	}
	return b.String(), res.IsError
}

func TestStdioHandshakeListsToolsAndTouchesNoDatabase(t *testing.T) {
	db := filepath.Join(t.TempDir(), "never", "state.sqlite3")
	cs := session(t, db)

	list, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(list.Tools) != 7 {
		t.Fatalf("%d tools listed, want 7", len(list.Tools))
	}
	out, isErr := call(t, cs, "olx_categories", nil)
	if isErr || !strings.Contains(out, "1532 | Авто") {
		t.Fatalf("categories: %v %q", isErr, out)
	}
	if _, err := os.Stat(filepath.Dir(db)); !os.IsNotExist(err) {
		t.Fatalf("the database (or its directory) was created without any watch tool being used: %v", err)
	}
}

// A failed database open must not poison the process: the next call tries again.
func TestStoreOpenFailureIsNotCachedForever(t *testing.T) {
	root := t.TempDir()
	blocker := filepath.Join(root, "blocked")
	if err := os.WriteFile(blocker, []byte("a file where a directory must go"), 0o600); err != nil {
		t.Fatal(err)
	}
	cs := session(t, filepath.Join(blocker, "sub", "state.sqlite3"))

	out, isErr := call(t, cs, "olx_watch_list", nil)
	if !isErr || !strings.Contains(out, "opening watch database") {
		t.Fatalf("with an impossible path the call must fail clearly: %v %q", isErr, out)
	}

	if err := os.Remove(blocker); err != nil { // the problem goes away
		t.Fatal(err)
	}
	out, isErr = call(t, cs, "olx_watch_list", nil)
	if isErr {
		t.Fatalf("the first failure was cached for the life of the process: %q", out)
	}
	if out, isErr = call(t, cs, "olx_watch_add", map[string]any{"name": "w", "query": "x"}); isErr {
		t.Fatalf("add after recovery: %q", out)
	}
	if _, err := os.Stat(filepath.Join(blocker, "sub", "state.sqlite3")); err != nil {
		t.Fatalf("database not created once the path became valid: %v", err)
	}
}
