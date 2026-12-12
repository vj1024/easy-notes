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
	mcpMaxReadBytes  = 1 << 20 // 单篇笔记返回给 Agent 的上限，避免撑爆上下文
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
		Name:        "search_notes",
		Description: "按关键字搜索笔记，同时匹配文件名和正文（不区分大小写，空格分隔的多个关键字需全部命中）。返回路径和命中行片段。",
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
	Snippet string `json:"snippet,omitempty" jsonschema:"正文中第一处命中的行；仅文件名命中时为空"`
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

	out := searchNotesOutput{Results: []noteMatch{}}
	err := walkNotes(baseDir, func(rel string, d fs.DirEntry) error {
		if d.IsDir() {
			return nil
		}
		match, ok := matchNote(filepath.Join(baseDir, rel), rel, keywords)
		if !ok {
			return nil
		}
		if len(out.Results) == limit {
			out.Truncated = true
			return fs.SkipAll
		}
		out.Results = append(out.Results, match)
		return nil
	})
	return nil, out, err
}

// matchNote 要求每个关键字出现在路径或正文中；路径已全部命中时不读取正文。
func matchNote(fullPath, rel string, keywords []string) (noteMatch, bool) {
	lowerRel := strings.ToLower(rel)
	rest := slices.DeleteFunc(slices.Clone(keywords), func(kw string) bool { return strings.Contains(lowerRel, kw) })
	if len(rest) == 0 {
		return noteMatch{Path: rel}, true
	}
	if !isSupportedTextFile(rel) {
		return noteMatch{}, false
	}
	info, err := os.Stat(fullPath)
	if err != nil || info.Size() > mcpMaxReadBytes {
		return noteMatch{}, false
	}
	content, err := os.ReadFile(fullPath)
	if err != nil {
		return noteMatch{}, false
	}
	lowerContent := strings.ToLower(string(content))
	for _, kw := range rest {
		if !strings.Contains(lowerContent, kw) {
			return noteMatch{}, false
		}
	}
	match := noteMatch{Path: rel}
	for line := range strings.Lines(string(content)) {
		if strings.Contains(strings.ToLower(line), rest[0]) {
			match.Snippet = truncateRunes(strings.TrimSpace(line), mcpSnippetRunes)
			break
		}
	}
	return match, true
}

func truncateRunes(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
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

// walkNotes 遍历 root 下的条目，跳过隐藏文件/目录和符号链接；fn 收到相对 root 的路径。
func walkNotes(root string, fn func(rel string, d fs.DirEntry) error) error {
	return filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path == root {
			return nil
		}
		if strings.HasPrefix(d.Name(), ".") || d.Type()&fs.ModeSymlink != 0 {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		return fn(filepath.ToSlash(rel), d)
	})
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
