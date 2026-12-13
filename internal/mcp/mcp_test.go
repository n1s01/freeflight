package mcp

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

// The test binary doubles as a tiny stdio MCP server.
func TestMain(m *testing.M) {
	if os.Getenv("FAKE_MCP_SERVER") == "1" {
		serve()
		return
	}
	os.Exit(m.Run())
}

func serve() {
	in := bufio.NewScanner(os.Stdin)
	for in.Scan() {
		var msg map[string]any
		if json.Unmarshal(in.Bytes(), &msg) != nil || msg["id"] == nil {
			continue
		}
		var result any
		switch msg["method"] {
		case "initialize":
			result = map[string]any{"protocolVersion": Protocol, "capabilities": map[string]any{}}
		case "tools/list":
			result = map[string]any{"tools": []any{map[string]any{"name": "echo", "description": "Echo text",
				"inputSchema": map[string]any{"type": "object"}}}}
		case "tools/call":
			args := msg["params"].(map[string]any)["arguments"].(map[string]any)
			result = map[string]any{"content": []any{map[string]any{"type": "text", "text": "echo: " +
				fmt.Sprint(args["text"])}}}
		}
		out, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": msg["id"], "result": result})
		fmt.Println(string(out))
	}
}

func TestStdioServerListsAndCallsTools(t *testing.T) {
	exe, _ := os.Executable()
	spec := M{"command": exe, "args": []any{"-test.run=^$"}, "env": M{"FAKE_MCP_SERVER": "1"}}
	c, err := Open("fake", spec, 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	tools, err := c.Tools()
	if err != nil || len(tools) != 1 || tools[0]["name"] != "echo" {
		t.Fatalf("tools %v %v", tools, err)
	}
	res, err := c.Call("echo", M{"text": "hi"})
	if err != nil {
		t.Fatal(err)
	}
	if got := ResultText(res, t.TempDir()); !strings.Contains(got, "echo: hi") {
		t.Fatalf("result %q", got)
	}
}
