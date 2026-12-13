package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	testWriteToken = "write-token-0123456789abcdef0123456789"
	testReadToken  = "read-token-0123456789abcdef01234567890"
)

type bearerTransport struct{ token string }

func (b bearerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.token)
	return http.DefaultTransport.RoundTrip(r)
}

// setupMCP 用临时目录作为知识库，返回 MCP 服务地址。
func setupMCP(t *testing.T, files map[string]string) string {
	t.Helper()
	oldBase := baseDir
	baseDir = t.TempDir()
	t.Cleanup(func() { baseDir = oldBase })
	for name, content := range files {
		path := filepath.Join(baseDir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}
	srv := httptest.NewServer(newMCPHandler(testWriteToken, testReadToken))
	t.Cleanup(srv.Close)
	return srv.URL
}

func connectMCP(t *testing.T, url, token string) *mcp.ClientSession {
	t.Helper()
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "v1"}, nil)
	session, err := client.Connect(t.Context(), &mcp.StreamableClientTransport{
		Endpoint:   url,
		HTTPClient: &http.Client{Transport: bearerTransport{token}},
	}, nil)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { session.Close() })
	return session
}

// callTool 调用工具并把结构化结果解到 out；返回工具是否报错及错误文本。
func callTool(t *testing.T, s *mcp.ClientSession, name string, args map[string]any, out any) (bool, string) {
	t.Helper()
	res, err := s.CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	if res.IsError {
		var text string
		for _, c := range res.Content {
			if tc, ok := c.(*mcp.TextContent); ok {
				text += tc.Text
			}
		}
		return true, text
	}
	if out != nil {
		raw, _ := json.Marshal(res.StructuredContent)
		if err := json.Unmarshal(raw, out); err != nil {
			t.Fatalf("%s: decode %s: %v", name, raw, err)
		}
	}
	return false, ""
}

func TestMCPRejectsMissingOrWrongToken(t *testing.T) {
	url := setupMCP(t, nil)
	for _, header := range []string{"", "Bearer wrong-token"} {
		req, _ := http.NewRequest(http.MethodPost, url, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		if header != "" {
			req.Header.Set("Authorization", header)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("Authorization %q: status = %d, want 401", header, resp.StatusCode)
		}
	}
}

func toolNames(t *testing.T, s *mcp.ClientSession) []string {
	t.Helper()
	res, err := s.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range res.Tools {
		names = append(names, tool.Name)
	}
	slices.Sort(names)
	return names
}

func TestMCPToolsDependOnTokenScope(t *testing.T) {
	url := setupMCP(t, nil)
	read := []string{"list_notes", "read_note", "search_notes"}
	write := []string{"create_note", "list_notes", "read_note", "search_notes", "update_note"}

	if got := toolNames(t, connectMCP(t, url, testReadToken)); !slices.Equal(got, read) {
		t.Fatalf("read-only tools = %v, want %v", got, read)
	}
	if got := toolNames(t, connectMCP(t, url, testWriteToken)); !slices.Equal(got, write) {
		t.Fatalf("read-write tools = %v, want %v", got, write)
	}
	// 只读 token 即使知道工具名也不能写入
	res, err := connectMCP(t, url, testReadToken).CallTool(t.Context(), &mcp.CallToolParams{
		Name: "create_note", Arguments: map[string]any{"path": "x.md", "content": "x"},
	})
	if err == nil && !res.IsError {
		t.Fatal("read-only token created a note")
	}
	if _, err := os.Stat(filepath.Join(baseDir, "x.md")); err == nil {
		t.Fatal("read-only token wrote x.md")
	}
}

func TestMCPSearchAndList(t *testing.T) {
	url := setupMCP(t, map[string]string{
		"mysql-guide.md":       "database notes",
		"work/notes.txt":       "line one\nConnect to MySQL here\n",
		"work/unrelated.txt":   "nothing",
		".secret/mysql.md":     "hidden mysql",
		"images/mysql.png":     "binary",
		"work/.draft-mysql.md": "hidden file",
	})
	s := connectMCP(t, url, testReadToken)

	var search searchNotesOutput
	if isErr, msg := callTool(t, s, "search_notes", map[string]any{"query": "MYSQL"}, &search); isErr {
		t.Fatal(msg)
	}
	got := map[string]string{}
	for _, r := range search.Results {
		got[r.Path] = r.Snippet
	}
	want := map[string]string{
		"mysql-guide.md":   "",
		"work/notes.txt":   "Connect to MySQL here",
		"images/mysql.png": "",
	}
	if len(got) != len(want) {
		t.Fatalf("search results = %v, want %v", got, want)
	}
	for path, snippet := range want {
		if s, ok := got[path]; !ok || s != snippet {
			t.Fatalf("search results = %v, want %v", got, want)
		}
	}

	if isErr, msg := callTool(t, s, "search_notes", map[string]any{"query": "work connect"}, &search); isErr ||
		len(search.Results) != 1 || search.Results[0].Path != "work/notes.txt" {
		t.Fatalf("multi-keyword search = %+v %s", search, msg)
	}

	if isErr, msg := callTool(t, s, "search_notes", map[string]any{"query": "mysql", "limit": 1}, &search); isErr ||
		len(search.Results) != 1 || !search.Truncated {
		t.Fatalf("limited search = %+v %s", search, msg)
	}

	var list listNotesOutput
	if isErr, msg := callTool(t, s, "list_notes", map[string]any{"dir": "work"}, &list); isErr {
		t.Fatal(msg)
	}
	if !slices.Equal(list.Entries, []string{"work/notes.txt", "work/unrelated.txt"}) {
		t.Fatalf("list work = %v", list.Entries)
	}
	if isErr, _ := callTool(t, s, "list_notes", map[string]any{"dir": "../"}, nil); !isErr {
		t.Fatal("list outside root was accepted")
	}
}

func TestMCPCreateReadUpdate(t *testing.T) {
	url := setupMCP(t, map[string]string{"existing.md": "old"})
	s := connectMCP(t, url, testWriteToken)

	var created noteOutput
	if isErr, msg := callTool(t, s, "create_note", map[string]any{"path": "new/dir/idea.md", "content": "v1"}, &created); isErr {
		t.Fatal(msg)
	}
	if created.Path != "new/dir/idea.md" || created.Version == "" {
		t.Fatalf("created = %+v", created)
	}

	for name, args := range map[string]map[string]any{
		"overwrite existing": {"path": "existing.md", "content": "clobber"},
		"path traversal":     {"path": "../escape.md", "content": "x"},
		"binary extension":   {"path": "evil.exe", "content": "x"},
	} {
		if isErr, _ := callTool(t, s, "create_note", args, nil); !isErr {
			t.Fatalf("create_note %s was accepted", name)
		}
	}
	if b, _ := os.ReadFile(filepath.Join(baseDir, "existing.md")); string(b) != "old" {
		t.Fatalf("existing.md = %q, want old", b)
	}

	var note noteOutput
	if isErr, msg := callTool(t, s, "read_note", map[string]any{"path": "new/dir/idea.md"}, &note); isErr {
		t.Fatal(msg)
	}
	if note.Content != "v1" || note.Version != created.Version {
		t.Fatalf("read = %+v, want content v1 version %s", note, created.Version)
	}

	// 模拟 Web 编辑器在 Agent 读取后修改了笔记
	if err := os.WriteFile(filepath.Join(baseDir, "new/dir/idea.md"), []byte("edited in web"), 0644); err != nil {
		t.Fatal(err)
	}
	isErr, msg := callTool(t, s, "update_note", map[string]any{"path": "new/dir/idea.md", "content": "v2", "base_version": note.Version}, nil)
	if !isErr || !strings.Contains(msg, "冲突") {
		t.Fatalf("stale update: isErr=%v msg=%q", isErr, msg)
	}
	if b, _ := os.ReadFile(filepath.Join(baseDir, "new/dir/idea.md")); string(b) != "edited in web" {
		t.Fatalf("stale update overwrote content: %q", b)
	}

	if isErr, msg := callTool(t, s, "read_note", map[string]any{"path": "new/dir/idea.md"}, &note); isErr {
		t.Fatal(msg)
	}
	var updated noteOutput
	if isErr, msg := callTool(t, s, "update_note", map[string]any{"path": "new/dir/idea.md", "content": "v2", "base_version": note.Version}, &updated); isErr {
		t.Fatal(msg)
	}
	if b, _ := os.ReadFile(filepath.Join(baseDir, "new/dir/idea.md")); string(b) != "v2" || updated.Version == note.Version {
		t.Fatalf("update result %+v, file %q", updated, b)
	}

	if isErr, _ := callTool(t, s, "update_note", map[string]any{"path": "missing.md", "content": "x", "base_version": "x"}, nil); !isErr {
		t.Fatal("update of missing note was accepted")
	}
}

func TestMCPUpdateMergesConcurrentEdit(t *testing.T) {
	url := setupMCP(t, map[string]string{"doc.md": "# 标题\n\n第一段\n\n第二段\n"})
	s := connectMCP(t, url, testWriteToken)

	var note noteOutput
	if isErr, msg := callTool(t, s, "read_note", map[string]any{"path": "doc.md"}, &note); isErr {
		t.Fatal(msg)
	}
	// Agent 读取后，Web 端改了第二段
	if err := os.WriteFile(filepath.Join(baseDir, "doc.md"), []byte("# 标题\n\n第一段\n\n第二段（网页修改）\n"), 0644); err != nil {
		t.Fatal(err)
	}
	var updated noteOutput
	args := map[string]any{"path": "doc.md", "content": "# 新标题\n\n第一段\n\n第二段\n", "base_version": note.Version}
	if isErr, msg := callTool(t, s, "update_note", args, &updated); isErr {
		t.Fatal(msg)
	}
	const want = "# 新标题\n\n第一段\n\n第二段（网页修改）\n"
	if b, _ := os.ReadFile(filepath.Join(baseDir, "doc.md")); string(b) != want || !updated.Merged {
		t.Fatalf("update result %+v, file %q", updated, b)
	}
}

func TestMCPSkipsSymlinks(t *testing.T) {
	url := setupMCP(t, map[string]string{"real.md": "target"})
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "leak.md"), []byte("secret mysql"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(baseDir, "link")); err != nil {
		t.Skipf("symlinks are unavailable: %v", err)
	}
	s := connectMCP(t, url, testReadToken)

	var search searchNotesOutput
	callTool(t, s, "search_notes", map[string]any{"query": "secret"}, &search)
	if len(search.Results) != 0 {
		t.Fatalf("search followed symlink: %+v", search.Results)
	}
	if isErr, _ := callTool(t, s, "read_note", map[string]any{"path": "link/leak.md"}, nil); !isErr {
		t.Fatal("read_note followed symlink")
	}
}

func TestValidateMCPToken(t *testing.T) {
	if validateMCPToken("MCP_TOKEN", "") != nil {
		t.Fatal("empty token (disabled) rejected")
	}
	if validateMCPToken("MCP_TOKEN", "short") == nil {
		t.Fatal("short token accepted")
	}
	if validateMCPToken("MCP_TOKEN", testWriteToken) != nil {
		t.Fatal("long token rejected")
	}
}
