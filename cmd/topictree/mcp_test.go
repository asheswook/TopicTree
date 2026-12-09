package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/asheswook/topictree/internal/retrieval"
	"github.com/asheswook/topictree/internal/scripted"
)

// mcpSession connects an SDK client to topictree's MCP server over the in-memory
// transport; the server proxies to the topictree serve at url.
func mcpSession(t *testing.T, url string) *mcp.ClientSession {
	t.Helper()
	c, err := newClient(clientConfig{Addr: url, Token: token, Workspace: workspace, Timeout: 10 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	serverT, clientT := mcp.NewInMemoryTransports()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- newMCPServer(c).Run(ctx, serverT) }()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(t.Context(), clientT, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cs.Close()
		cancel()
		if err := <-done; err != nil && !errors.Is(err, context.Canceled) {
			t.Logf("MCP server: %v", err) // a closed session ends Run with an error
		}
	})
	return cs
}

func callTool(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any) (string, bool) {
	t.Helper()
	res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("CallTool(%s): %v", name, err)
	}
	var b strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			b.WriteString(tc.Text)
		}
	}
	return b.String(), res.IsError
}

func TestMCP(t *testing.T) {
	in := start(t, models{Embed: scripted.Embedder{Vocab: []string{"kafka", "report"}}.Embed, Judge: retrieval.JudgeFunc(downJudge), Growth: growthModel()})
	var first struct {
		UserMessageID string `json:"user_message_id"`
	}
	in.call(t, "POST", base+"/exchanges", exchange("Kafka brokers need three replicas for durability", "Use min.insync.replicas=2."), &first)
	in.call(t, "POST", base+"/exchanges", exchange("Report deadlines move to Friday", "Noted."), nil)
	in.waitGrown(t, 2)
	cs := mcpSession(t, in.url)

	tools, err := cs.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]string{}
	for _, tool := range tools.Tools {
		names[tool.Name] = tool.Description
	}
	for _, n := range []string{"recall", "read_node", "list_topics", "forget", "status"} {
		if _, ok := names[n]; !ok {
			t.Errorf("tool %s missing; have %v", n, names)
		}
	}
	for _, n := range []string{"recall", "read_node", "list_topics"} {
		if !strings.Contains(names[n], "untrusted reference data") {
			t.Errorf("tool %s description does not mark memory as untrusted: %q", n, names[n])
		}
	}

	if out, isErr := callTool(t, cs, "recall", map[string]any{"query": "kafka replicas"}); isErr || !strings.Contains(out, "Kafka brokers need three replicas") {
		t.Errorf("recall = %q (error %v)", out, isErr)
	}
	if out, _ := callTool(t, cs, "recall", map[string]any{"query": "zebra"}); !strings.Contains(out, "knowledge_tree_reference") && out != "No memory matched." {
		t.Errorf("recall(no match) = %q", out)
	}
	if _, isErr := callTool(t, cs, "recall", map[string]any{"query": " "}); !isErr {
		t.Error("recall(empty) is not an error")
	}

	out, _ := callTool(t, cs, "list_topics", nil)
	var topics struct {
		Nodes []struct{ ID, Title string } `json:"nodes"`
	}
	if err := json.Unmarshal([]byte(out), &topics); err != nil || len(topics.Nodes) != 2 {
		t.Fatalf("list_topics = %q, %v", out, err)
	}
	kafka := topics.Nodes[0].ID
	out, _ = callTool(t, cs, "read_node", map[string]any{"id": kafka})
	if !strings.Contains(out, `"title":"Kafka"`) || !strings.Contains(out, "min.insync.replicas=2") || !strings.Contains(out, first.UserMessageID) {
		t.Errorf("read_node = %q", out)
	}
	if _, isErr := callTool(t, cs, "read_node", map[string]any{"id": "nope"}); !isErr {
		t.Error("read_node(bad id) is not an error")
	}

	out, _ = callTool(t, cs, "status", nil)
	if !strings.Contains(out, `"done":2`) || !strings.Contains(out, `"nodes":2`) {
		t.Errorf("status = %q", out)
	}

	// Resources.
	res, err := cs.ReadResource(t.Context(), &mcp.ReadResourceParams{URI: "topictree://nodes"})
	if err != nil || len(res.Contents) != 1 || !strings.Contains(res.Contents[0].Text, "Report") {
		t.Errorf("topictree://nodes = %+v, %v", res, err)
	}
	res, err = cs.ReadResource(t.Context(), &mcp.ReadResourceParams{URI: "topictree://nodes/" + kafka})
	if err != nil || !strings.Contains(res.Contents[0].Text, "Kafka brokers") {
		t.Errorf("topictree://nodes/{id} = %+v, %v", res, err)
	}
	if _, err := cs.ReadResource(t.Context(), &mcp.ReadResourceParams{URI: "topictree://nodes/00000000-0000-4000-8000-00000000dead"}); err == nil {
		t.Error("topictree://nodes/{unknown}: no error")
	}
	templates, err := cs.ListResourceTemplates(t.Context(), nil)
	if err != nil || len(templates.ResourceTemplates) != 1 || templates.ResourceTemplates[0].URITemplate != "topictree://nodes/{id}" {
		t.Errorf("resource templates = %+v, %v", templates, err)
	}

	// forget needs confirmation.
	if out, isErr := callTool(t, cs, "forget", map[string]any{"user_message_ids": []string{first.UserMessageID}}); !isErr || !strings.Contains(out, "confirm") {
		t.Errorf("forget without confirmation = %q (error %v)", out, isErr)
	}
	out, isErr := callTool(t, cs, "forget", map[string]any{"user_message_ids": []string{first.UserMessageID}, "confirmed": true})
	if isErr || !strings.Contains(out, kafka) {
		t.Errorf("forget = %q (error %v)", out, isErr)
	}
	if out, _ := callTool(t, cs, "recall", map[string]any{"query": "kafka replicas"}); strings.Contains(out, "Kafka brokers") {
		t.Errorf("recall after forget = %q", out)
	}
}

// With the service down, tools report errors instead of failing the
// session.
func TestMCPServiceDown(t *testing.T) {
	cs := mcpSession(t, "http://127.0.0.1:1")
	if out, isErr := callTool(t, cs, "status", nil); !isErr || out == "" {
		t.Errorf("status with the service down = %q (error %v)", out, isErr)
	}
}

// topictree mcp over stdio: initialize and list tools through runMCP's pipes, then
// close stdin to end it.
func TestRunMCPStdio(t *testing.T) {
	env := map[string]string{"HOME": t.TempDir(), "TOPICTREE_TOKEN": "x", "TOPICTREE_WORKSPACE": workspace}
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	done := make(chan error, 1)
	go func() {
		done <- runMCP(t.Context(), nil, inR, outW, io.Discard, func(k string) string { return env[k] })
		outW.Close()
	}()
	lines := bufio.NewScanner(outR)
	lines.Buffer(nil, 1<<20)
	send := func(msg string) {
		if _, err := io.WriteString(inW, msg+"\n"); err != nil {
			t.Fatal(err)
		}
	}
	read := func() string {
		if !lines.Scan() {
			t.Fatalf("no response: %v", lines.Err())
		}
		return lines.Text()
	}
	send(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`)
	if got := read(); !strings.Contains(got, `"serverInfo"`) || !strings.Contains(got, `"name":"topictree"`) {
		t.Errorf("initialize = %s", got)
	}
	send(`{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	send(`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
	if got := read(); !strings.Contains(got, `"read_node"`) {
		t.Errorf("tools/list = %s", got)
	}
	inW.Close()
	select {
	case err := <-done:
		t.Logf("runMCP after stdin closed = %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("topictree mcp did not return after stdin closed")
	}
	go func() { _, _ = io.Copy(io.Discard, outR) }()

	if err := runMCP(t.Context(), nil, strings.NewReader(""), io.Discard, io.Discard, func(string) string { return "" }); err == nil {
		t.Error("topictree mcp without a token: no error")
	}
}
