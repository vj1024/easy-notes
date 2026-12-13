package main

import (
	"container/list"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"slices"
	"strings"
	"sync"

	"github.com/epiclabs-io/diff3"
)

const (
	noteVersionHeader = "X-Note-Version" // 响应头：笔记当前内容的版本
	baseVersionHeader = "X-Base-Version" // 请求头：客户端的修改基于哪个版本

	conflictMineLabel   = "我的修改"
	conflictTheirsLabel = "其他端的修改"

	maxMergeBytes     = maxSearchFileBytes // 超过此大小不做三方合并，直接按冲突处理
	versionCacheBytes = 64 << 20
)

// noteWriteMu 串行化"读取当前内容 → 合并 → 写入"，避免两次保存在校验与写入之间互相覆盖。
// shortcut: 全局一把锁，合并期间会阻塞其他笔记的保存（常见修改约 10ms；两边都整篇重写 1MB 笔记时约 4.5s）；
// 不带基准版本的旧式保存（PUT、未携带 X-Base-Version 的 POST）也不经过这把锁。
// 多人高频编辑大笔记时改为按路径加锁、锁外合并后再校验。
var noteWriteMu sync.Mutex

// noteVersions 缓存最近读写过的笔记内容，作为三方合并的共同祖先（基准版本）。
var noteVersions = newVersionCache(versionCacheBytes)

// contentVersion 返回内容的版本号（sha256 前 8 字节），相同内容版本相同。
func contentVersion(content []byte) string {
	sum := sha256.Sum256(content)
	return hex.EncodeToString(sum[:8])
}

// mergeConflictError 表示笔记已被别处修改且无法自动合并，本次内容没有写入。
type mergeConflictError struct {
	Current        string // 磁盘上的当前内容
	CurrentVersion string
	Marked         string // 带 git 风格冲突标记的内容，供手动解决
	BaseMissing    bool   // 找不到基准版本（如服务重启），只能整篇对比
}

func (e *mergeConflictError) Error() string {
	if e.BaseMissing {
		return "笔记已被别处修改，且找不到修改前的基准版本，无法自动合并"
	}
	return "笔记已被别处修改，且与本次修改重叠，无法自动合并"
}

// saveOutcome 描述一次带基准版本的保存结果。
type saveOutcome struct {
	Version string // 写入后的版本
	Merged  bool   // 是否合并进了别处的修改（写入内容 ≠ 本次提交内容）
	Content string // 实际写入的完整内容
}

// saveNoteMerging 以 baseVersion 为基准保存 mine：
//   - 磁盘内容仍是基准版本（或文件已不存在）时直接写入；
//   - 否则以基准版本为共同祖先做按行三方合并，无冲突则写入合并结果；
//   - 有冲突时不写入，返回 *mergeConflictError。
func saveNoteMerging(fullPath, baseVersion, mine string) (saveOutcome, error) {
	noteWriteMu.Lock()
	defer noteWriteMu.Unlock()

	content := mine
	data, err := os.ReadFile(fullPath)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		// 文件已在别处删除：沿用旧行为，按新文件写入
	case err != nil:
		return saveOutcome{}, err
	default:
		current := string(data)
		if currentVersion := contentVersion(data); currentVersion != baseVersion && current != mine {
			base, ok := noteVersions.get(baseVersion)
			conflict := &mergeConflictError{Current: current, CurrentVersion: currentVersion, BaseMissing: !ok}
			if !ok || max(len(base), len(current), len(mine)) > maxMergeBytes {
				conflict.Marked = conflictBlock(mine, current)
				return saveOutcome{}, conflict
			}
			merged, clean := mergeText(base, mine, current)
			if !clean {
				conflict.Marked = merged
				return saveOutcome{}, conflict
			}
			content = merged
		}
	}

	if err := atomicWrite(fullPath, strings.NewReader(content), 0644); err != nil {
		return saveOutcome{}, err
	}
	merged := content != mine
	if merged {
		noteVersions.put(mine) // 客户端保存期间若继续输入，下次保存以本次提交的内容为基准再合并
	}
	return saveOutcome{Version: noteVersions.put(content), Merged: merged, Content: content}, nil
}

// mergeText 以 base 为共同祖先，按行合并 mine（本次提交）与 theirs（磁盘当前内容）。
// 行尾（\r\n、末行无换行）原样保留；clean 为 false 时返回内容中带有冲突标记。
func mergeText(base, mine, theirs string) (merged string, clean bool) {
	blocks := diff3.Diff3MergeWithOptions(splitLines(mine), splitLines(base), splitLines(theirs),
		diff3.MergeOptions{Algorithm: diff3.DiffAlgorithmMyers, ExcludeFalseConflicts: true})

	var b strings.Builder
	clean = true
	for _, block := range blocks {
		if block.Conflict == nil {
			b.WriteString(strings.Join(block.Ok, ""))
			continue
		}
		clean = false
		writeConflict(&b, strings.Join(block.Conflict.A, ""), strings.Join(block.Conflict.B, ""))
	}
	return b.String(), clean
}

func splitLines(s string) []string {
	return slices.Collect(strings.Lines(s))
}

// conflictBlock 把两个版本整篇放进一个冲突块，用于无法逐行合并的情况。
func conflictBlock(mine, theirs string) string {
	var b strings.Builder
	writeConflict(&b, mine, theirs)
	return b.String()
}

func writeConflict(b *strings.Builder, mine, theirs string) {
	b.WriteString("<<<<<<< " + conflictMineLabel + "\n")
	b.WriteString(withTrailingNewline(mine))
	b.WriteString("=======\n")
	b.WriteString(withTrailingNewline(theirs))
	b.WriteString(">>>>>>> " + conflictTheirsLabel + "\n")
}

func withTrailingNewline(s string) string {
	if s == "" || strings.HasSuffix(s, "\n") {
		return s
	}
	return s + "\n"
}

// versionCache 以版本号为键缓存笔记内容，按总字节数做 LRU 淘汰。
// shortcut: 只在内存中，服务重启后旧基准丢失，此时保存退化为冲突提示；需要跨重启合并时改为落盘。
type versionCache struct {
	mu    sync.Mutex
	limit int
	used  int
	order *list.List // 最近使用的在前，元素为 *versionEntry
	items map[string]*list.Element
}

type versionEntry struct {
	version string
	content string
}

func newVersionCache(limit int) *versionCache {
	return &versionCache{limit: limit, order: list.New(), items: make(map[string]*list.Element)}
}

// put 缓存内容并返回其版本号；超过合并上限的内容只计算版本号，不缓存。
func (c *versionCache) put(content string) string {
	version := contentVersion([]byte(content))
	if len(content) > maxMergeBytes {
		return version
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.items[version]; ok {
		c.order.MoveToFront(el)
		return version
	}
	c.items[version] = c.order.PushFront(&versionEntry{version: version, content: content})
	c.used += len(content)
	for c.used > c.limit {
		oldest := c.order.Back()
		entry := oldest.Value.(*versionEntry)
		c.order.Remove(oldest)
		delete(c.items, entry.version)
		c.used -= len(entry.content)
	}
	return version
}

func (c *versionCache) get(version string) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.items[version]
	if !ok {
		return "", false
	}
	c.order.MoveToFront(el)
	return el.Value.(*versionEntry).content, true
}
