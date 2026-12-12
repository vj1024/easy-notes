package main

import (
	"cmp"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// 单个文件超过该大小时不参与正文搜索，也不会通过 MCP 读取。
const maxSearchFileBytes = 1 << 20

// noteHit 是一条搜索命中。
type noteHit struct {
	Path    string // 相对搜索根目录、以 / 分隔
	ModTime time.Time
	Score   int
	// contentKeyword 是需要靠正文命中的第一个关键字，用于截取片段；为空表示只靠路径命中。
	contentKeyword string
}

// searchNoteFiles 在 root 下搜索笔记，keywords 须已转小写。
// withContent 为 false 时只要求文件名包含全部关键字；为 true 时每个关键字出现在路径或正文中即可。
// 结果按相关度降序，同分时较新的在前。
func searchNoteFiles(root string, keywords []string, withContent bool) ([]noteHit, error) {
	var hits []noteHit
	seen := make(map[string]struct{})
	err := walkNotes(root, func(rel string, d fs.DirEntry) error {
		if d.IsDir() {
			return nil
		}
		fullPath := filepath.Join(root, rel)
		seen[fullPath] = struct{}{}

		hit, ok := scoreNote(fullPath, rel, d, keywords, withContent)
		if ok {
			hits = append(hits, hit)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	noteContentCache.prune(seen)

	slices.SortFunc(hits, func(a, b noteHit) int {
		return cmp.Or(
			cmp.Compare(b.Score, a.Score),
			b.ModTime.Compare(a.ModTime),
			cmp.Compare(a.Path, b.Path),
		)
	})
	return hits, nil
}

func scoreNote(fullPath, rel string, d fs.DirEntry, keywords []string, withContent bool) (noteHit, bool) {
	lowerName := strings.ToLower(d.Name())
	if !withContent {
		for _, kw := range keywords {
			if !strings.Contains(lowerName, kw) {
				return noteHit{}, false
			}
		}
		return noteHit{Path: rel, Score: 10 * len(keywords)}, true
	}

	info, err := d.Info()
	if err != nil {
		return noteHit{}, false
	}
	hit := noteHit{Path: rel, ModTime: info.ModTime()}
	lowerDir := strings.ToLower(path.Dir(rel))

	var content string // 懒加载：只有路径没命中的关键字才需要正文
	contentLoaded := false
	for _, kw := range keywords {
		switch {
		case strings.Contains(lowerName, kw):
			hit.Score += 10
		case strings.Contains(lowerDir, kw):
			hit.Score += 5
		default:
			if !contentLoaded {
				contentLoaded = true
				if c, ok := noteContentCache.lower(fullPath, rel, info); ok {
					content = c
				}
			}
			n := strings.Count(content, kw)
			if n == 0 {
				return noteHit{}, false
			}
			// 权重：文件名 10 > 标题（以 # 开头的首行）8 > 目录名 5 > 正文 2~4（出现次数封顶，避免靠重复刷分）
			if title, _, _ := strings.Cut(content, "\n"); strings.HasPrefix(title, "#") && strings.Contains(title, kw) {
				hit.Score += 8
			} else {
				hit.Score += 1 + min(n, 3)
			}
			if hit.contentKeyword == "" {
				hit.contentKeyword = kw
			}
		}
	}
	return hit, true
}

// contentCache 缓存文本笔记的小写正文，按大小和修改时间判断是否失效。
// shortcut: 缓存不设总量上限，占用约等于知识库文本总量（单文件 ≤ 1 MB）；知识库远超内存时改为 LRU。
type contentCache struct {
	mu   sync.Mutex
	docs map[string]cachedDoc
}

type cachedDoc struct {
	size    int64
	modTime time.Time
	lower   string
}

var noteContentCache = &contentCache{docs: make(map[string]cachedDoc)}

func (c *contentCache) lower(fullPath, rel string, info fs.FileInfo) (string, bool) {
	if !info.Mode().IsRegular() || info.Size() > maxSearchFileBytes || !isSupportedTextFile(rel) {
		return "", false
	}
	c.mu.Lock()
	doc, ok := c.docs[fullPath]
	c.mu.Unlock()
	if ok && doc.size == info.Size() && doc.modTime.Equal(info.ModTime()) {
		return doc.lower, true
	}

	data, err := os.ReadFile(fullPath)
	if err != nil {
		return "", false
	}
	doc = cachedDoc{size: info.Size(), modTime: info.ModTime(), lower: strings.ToLower(string(data))}
	c.mu.Lock()
	c.docs[fullPath] = doc
	c.mu.Unlock()
	return doc.lower, true
}

// prune 删除本次遍历中不存在的文件（已删除或重命名）的缓存。
func (c *contentCache) prune(seen map[string]struct{}) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for p := range c.docs {
		if _, ok := seen[p]; !ok {
			delete(c.docs, p)
		}
	}
}

// walkNotes 遍历 root 下的条目，跳过隐藏文件/目录和符号链接；fn 收到相对 root 的路径。
func walkNotes(root string, fn func(rel string, d fs.DirEntry) error) error {
	return filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p == root {
			return nil
		}
		if strings.HasPrefix(d.Name(), ".") || d.Type()&fs.ModeSymlink != 0 {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		return fn(filepath.ToSlash(rel), d)
	})
}

// snippetFor 返回正文中第一处包含 kw 的行号和以命中处为中心的片段。
func snippetFor(fullPath, kw string, width int) (int, string) {
	data, err := os.ReadFile(fullPath)
	if err != nil {
		return 0, ""
	}
	lineNo := 0
	for line := range strings.Lines(string(data)) {
		lineNo++
		line = strings.TrimRight(line, "\r\n")
		lower := strings.ToLower(line)
		idx := strings.Index(lower, kw)
		if idx < 0 {
			continue
		}
		if len(lower) != len(line) {
			idx = 0 // 小写转换改变了字节长度，偏移无法对齐，从行首截取
		}
		return lineNo, centerSnippet(line, idx, width)
	}
	return 0, ""
}

// centerSnippet 截取 line 中以字节偏移 idx 为中心、约 width 个字符的片段。
func centerSnippet(line string, idx, width int) string {
	idx = min(idx, len(line))
	before := []rune(line[:idx])
	after := []rune(line[idx:])
	start := max(0, len(before)-width/3)
	end := min(len(after), width-(len(before)-start))
	snippet := strings.TrimSpace(string(before[start:]) + string(after[:end]))
	if start > 0 {
		snippet = "…" + snippet
	}
	if end < len(after) {
		snippet += "…"
	}
	return snippet
}
