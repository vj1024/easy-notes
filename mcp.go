package main

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	mcpScopeRead     = "notes:read"
	mcpScopeWrite    = "notes:write"
	mcpMinTokenLen   = 32
	mcpMaxReadBytes  = maxSearchFileBytes // 单篇笔记返回给 Agent 的上限，避免撑爆上下文
	mcpMaxListItems  = 2000
	mcpMaxSearchHits = 100
	mcpSnippetRunes  = 160
)

// shortcut: 只串行化 MCP 自身的写入；Web 编辑器的保存不经过这把锁，
// 两者在"校验版本→写入"之间仍有极小的竞争窗口。需要严格保证时改为按路径加锁并让 REST 写入也走它。
var mcpWriteMu sync.Mutex

// newMCPHandler 返回挂在 /mcp 的 Streamable HTTP 处理器。
// 读写 token 能看到全部工具，只读 token 只能看到查询类工具。
func newMCPHandler(writeToken, readToken string) http.Handler {
	readServer := newMCPServer(false)
	writeServer := newMCPServer(true)

	handler := mcp.NewStreamableHTTPHandler(func(r *http.Request) *mcp.Server {
		if info := auth.TokenInfoFromContext(r.Context()); info != nil && slices.Contains(info.Scopes, mcpScopeWrite) {
			return writeServer
		}
		return readServer
	}, &mcp.StreamableHTTPOptions{Stateless: true, MaxRequestBodyBytes: maxUploadSize})

	verify := func(_ context.Context, token string, _ *http.Request) (*auth.TokenInfo, error) {
		switch {
		case tokenMatches(token, writeToken):
			return &auth.TokenInfo{Scopes: []string{mcpScopeRead, mcpScopeWrite}, UserID: "mcp-write"}, nil
		case tokenMatches(token, readToken):
			return &auth.TokenInfo{Scopes: []string{mcpScopeRead}, UserID: "mcp-read"}, nil
		}
		return nil, auth.ErrInvalidToken
	}
	return auth.RequireBearerToken(verify, &auth.RequireBearerTokenOptions{AllowMissingExpiration: true})(handler)
}

func tokenMatches(got, want string) bool {
	return want != "" && subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1
}

func validateMCPToken(name, token string) error {
	if token != "" && len(token) < mcpMinTokenLen {
		return fmt.Errorf("%s must be at least %d characters (try: openssl rand -hex 32)", name, mcpMinTokenLen)
	}
	return nil
}

func newMCPServer(writable bool) *mcp.Server {
	server := mcp.NewServer(&mcp.Implementation{Name: "easy-notes", Version: "v1"}, &mcp.ServerOptions{
		Instructions: "个人知识库。路径均相对于知识库根目录，使用 / 分隔。" +
			"修改笔记前先用 read_note 取得 version，再把它作为 base_version 传给 update_note。",
	})
	closedWorld := new(bool)

	mcp.AddTool(server, &mcp.Tool{
		Name: "search_notes",
		Description: "按关键字搜索笔记，不区分大小写；空格分隔的多个关键字须全部出现在路径或正文中。" +
			"结果按相关度排序（文件名 > Markdown 首行标题 > 目录名 > 正文出现次数，同分时较新的在前），返回路径、命中行号和片段。",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: closedWorld},
	}, mcpSearchNotes)

	mcp.AddTool(server, &mcp.Tool{
		Name:        "list_notes",
		Description: "递归列出目录下的文件和子目录（目录以 / 结尾），不传 dir 则列出整个知识库。",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: closedWorld},
	}, mcpListNotes)

	mcp.AddTool(server, &mcp.Tool{
		Name:        "read_note",
		Description: "读取一篇文本笔记的完整内容，并返回其 version（修改时需要）。",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: closedWorld},
	}, mcpReadNote)

	if !writable {
		return server
	}

	mcp.AddTool(server, &mcp.Tool{
		Name:        "create_note",
		Description: "新建一篇文本笔记，父目录不存在时自动创建。文件已存在时失败，不会覆盖。",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: new(bool), OpenWorldHint: closedWorld},
	}, mcpCreateNote)

	mcp.AddTool(server, &mcp.Tool{
		Name:        "update_note",
		Description: "用新内容整体替换一篇已有笔记。base_version 必须等于最近一次 read_note 返回的 version，否则说明笔记已被别处修改，需重新读取后再改。",
		Annotations: &mcp.ToolAnnotations{IdempotentHint: true, OpenWorldHint: closedWorld},
	}, mcpUpdateNote)

	return server
}

type searchNotesInput struct {
	Query string `json:"query" jsonschema:"搜索关键字，多个关键字用空格分隔"`
	Limit int    `json:"limit,omitzero" jsonschema:"最多返回条数，默认 20，上限 100"`
}

type noteMatch struct {
	Path    string `json:"path"`
	Line    int    `json:"line,omitzero" jsonschema:"片段所在行号（从 1 开始）；仅路径命中时省略"`
	Snippet string `json:"snippet,omitempty" jsonschema:"正文中第一处命中附近的内容；仅路径命中时为空"`
}

type searchNotesOutput struct {
	Results   []noteMatch `json:"results"`
	Truncated bool        `json:"truncated,omitzero" jsonschema:"为 true 表示还有更多结果，可增加关键字缩小范围"`
}

func mcpSearchNotes(_ context.Context, _ *mcp.CallToolRequest, in searchNotesInput) (*mcp.CallToolResult, searchNotesOutput, error) {
	keywords := strings.Fields(strings.ToLower(in.Query))
	if len(keywords) == 0 {
		return nil, searchNotesOutput{}, errors.New("query 不能为空")
	}
	limit := in.Limit
	if limit <= 0 {
		limit = 20
	}
	limit = min(limit, mcpMaxSearchHits)

	hits, err := searchNoteFiles(baseDir, keywords, true)
	if err != nil {
		return nil, searchNotesOutput{}, err
	}
	out := searchNotesOutput{Results: []noteMatch{}, Truncated: len(hits) > limit}
	for _, hit := range hits[:min(limit, len(hits))] {
		match := noteMatch{Path: hit.Path}
		if hit.contentKeyword != "" {
			match.Line, match.Snippet = snippetFor(filepath.Join(baseDir, hit.Path), hit.contentKeyword, mcpSnippetRunes)
		}
		out.Results = append(out.Results, match)
	}
	return nil, out, nil
}

type listNotesInput struct {
	Dir string `json:"dir,omitempty" jsonschema:"要列出的目录，默认为根目录"`
}

type listNotesOutput struct {
	Entries   []string `json:"entries"`
	Truncated bool     `json:"truncated,omitzero"`
}

func mcpListNotes(_ context.Context, _ *mcp.CallToolRequest, in listNotesInput) (*mcp.CallToolResult, listNotesOutput, error) {
	dir, err := safePath(in.Dir)
	if err != nil {
		return nil, listNotesOutput{}, err
	}
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		return nil, listNotesOutput{}, fmt.Errorf("目录不存在: %s", in.Dir)
	}

	out := listNotesOutput{Entries: []string{}}
	err = walkNotes(dir, func(rel string, d fs.DirEntry) error {
		if len(out.Entries) == mcpMaxListItems {
			out.Truncated = true
			return fs.SkipAll
		}
		rel = notePath(filepath.Join(dir, rel))
		if d.IsDir() {
			rel += "/"
		}
		out.Entries = append(out.Entries, rel)
		return nil
	})
	return nil, out, err
}

// notePath 把绝对路径转换为相对知识库根目录、以 / 分隔的路径。
func notePath(fullPath string) string {
	absRoot, err := filepath.Abs(baseDir)
	if err != nil {
		return filepath.ToSlash(fullPath)
	}
	rel, err := filepath.Rel(absRoot, fullPath)
	if err != nil {
		return filepath.ToSlash(fullPath)
	}
	return filepath.ToSlash(rel)
}

type readNoteInput struct {
	Path string `json:"path" jsonschema:"笔记路径，如 notes/today.md"`
}

type noteOutput struct {
	Path    string `json:"path"`
	Content string `json:"content,omitempty"`
	Version string `json:"version" jsonschema:"内容版本号，update_note 时作为 base_version 传回"`
}

func mcpReadNote(_ context.Context, _ *mcp.CallToolRequest, in readNoteInput) (*mcp.CallToolResult, noteOutput, error) {
	fullPath, content, err := readTextNote(in.Path)
	if err != nil {
		return nil, noteOutput{}, err
	}
	return nil, noteOutput{Path: notePath(fullPath), Content: string(content), Version: contentVersion(content)}, nil
}

func readTextNote(path string) (string, []byte, error) {
	fullPath, err := textNotePath(path)
	if err != nil {
		return "", nil, err
	}
	info, err := os.Stat(fullPath)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil, fmt.Errorf("笔记不存在: %s", path)
	}
	if err != nil {
		return "", nil, err
	}
	if !info.Mode().IsRegular() {
		return "", nil, fmt.Errorf("不是文件: %s", path)
	}
	if info.Size() > mcpMaxReadBytes {
		return "", nil, fmt.Errorf("笔记超过 %d KB，无法通过 MCP 读取", mcpMaxReadBytes>>10)
	}
	content, err := os.ReadFile(fullPath)
	return fullPath, content, err
}

// textNotePath 校验路径安全，并限制只能操作编辑器支持的文本文件。
func textNotePath(path string) (string, error) {
	if strings.Trim(path, "/ ") == "" {
		return "", errors.New("path 不能为空")
	}
	if !isSupportedTextFile(path) {
		return "", fmt.Errorf("不支持的文件类型: %s", path)
	}
	return safePath(path)
}

func contentVersion(content []byte) string {
	sum := sha256.Sum256(content)
	return hex.EncodeToString(sum[:8])
}

type createNoteInput struct {
	Path    string `json:"path" jsonschema:"新笔记路径，如 notes/idea.md"`
	Content string `json:"content"`
}

func mcpCreateNote(_ context.Context, _ *mcp.CallToolRequest, in createNoteInput) (*mcp.CallToolResult, noteOutput, error) {
	fullPath, err := textNotePath(in.Path)
	if err != nil {
		return nil, noteOutput{}, err
	}

	mcpWriteMu.Lock()
	defer mcpWriteMu.Unlock()

	if _, err := os.Lstat(fullPath); err == nil {
		return nil, noteOutput{}, fmt.Errorf("笔记已存在: %s，修改请用 update_note", in.Path)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, noteOutput{}, err
	}
	if err := os.MkdirAll(filepath.Dir(fullPath), 0755); err != nil {
		return nil, noteOutput{}, fmt.Errorf("创建父目录失败: %w", err)
	}
	if err := atomicWrite(fullPath, strings.NewReader(in.Content), 0644); err != nil {
		return nil, noteOutput{}, err
	}
	return nil, noteOutput{Path: notePath(fullPath), Version: contentVersion([]byte(in.Content))}, nil
}

type updateNoteInput struct {
	Path        string `json:"path"`
	Content     string `json:"content" jsonschema:"笔记的完整新内容"`
	BaseVersion string `json:"base_version" jsonschema:"read_note 返回的 version"`
}

func mcpUpdateNote(_ context.Context, _ *mcp.CallToolRequest, in updateNoteInput) (*mcp.CallToolResult, noteOutput, error) {
	mcpWriteMu.Lock()
	defer mcpWriteMu.Unlock()

	fullPath, current, err := readTextNote(in.Path)
	if err != nil {
		return nil, noteOutput{}, err
	}
	if v := contentVersion(current); v != in.BaseVersion {
		return nil, noteOutput{}, fmt.Errorf("版本冲突: 笔记当前版本为 %s，已被别处修改，请重新 read_note 后基于最新内容修改", v)
	}
	if err := atomicWrite(fullPath, strings.NewReader(in.Content), 0644); err != nil {
		return nil, noteOutput{}, err
	}
	return nil, noteOutput{Path: notePath(fullPath), Version: contentVersion([]byte(in.Content))}, nil
}
