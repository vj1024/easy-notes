package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestSearchDefaultsToFileNamesAndSlashEnablesContent(t *testing.T) {
	gin.SetMode(gin.TestMode)
	root := t.TempDir()
	files := map[string]string{
		"mysql-guide.md": "database notes",
		"notes.txt":      "connect to mysql here",
		"unrelated.txt":  "nothing to see",
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(root, name), []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}

	tests := []struct {
		name      string
		term      string
		wantFiles []string
	}{
		{name: "file name only", term: "mysql", wantFiles: []string{"mysql-guide.md"}},
		{name: "file name and content", term: "/mysql", wantFiles: []string{"mysql-guide.md", "notes.txt"}},
		{name: "empty content term", term: "/", wantFiles: nil},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			response := httptest.NewRecorder()
			context, _ := gin.CreateTestContext(response)
			performSearch(context, root, test.term)

			if response.Code != http.StatusOK {
				t.Fatalf("status = %d, want %d", response.Code, http.StatusOK)
			}
			var result DirectoryResponse
			if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
				t.Fatal(err)
			}
			gotFiles := collectSearchFileNames(result.Results)
			sort.Strings(gotFiles)
			sort.Strings(test.wantFiles)
			if len(gotFiles) != len(test.wantFiles) {
				t.Fatalf("files = %v, want %v", gotFiles, test.wantFiles)
			}
			for i := range gotFiles {
				if gotFiles[i] != test.wantFiles[i] {
					t.Fatalf("files = %v, want %v", gotFiles, test.wantFiles)
				}
			}
		})
	}
}

func collectSearchFileNames(results []*SearchResult) []string {
	var names []string
	for _, result := range results {
		if result.Type == typeFile {
			names = append(names, result.Text)
		} else {
			names = append(names, collectSearchFileNames(result.Children)...)
		}
	}
	return names
}

func writeNotes(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for name, content := range files {
		p := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}
}

func hitPaths(hits []noteHit) []string {
	var paths []string
	for _, h := range hits {
		paths = append(paths, h.Path)
	}
	return paths
}

func TestSearchNoteFilesRanking(t *testing.T) {
	root := t.TempDir()
	writeNotes(t, root, map[string]string{
		"redis.md":              "cache notes",                   // 文件名命中
		"db/redis/setup.md":     "install steps",                 // 目录名命中
		"title.md":              "# Redis 入门\nbody",              // 标题命中
		"many.md":               "redis redis redis redis redis", // 正文多次
		"once.md":               "mention redis once",            // 正文一次
		"unrelated.md":          "nothing",
		".git/redis-config.md":  "hidden dir",
		"assets/redis-logo.png": "binary",
	})

	hits, err := searchNoteFiles(root, []string{"redis"}, true)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"redis.md", "assets/redis-logo.png", "title.md", "db/redis/setup.md", "many.md", "once.md"}
	got := hitPaths(hits)
	// 文件名同分的两条按修改时间排序，不固定先后，只比较集合和其余顺序。
	if len(got) != len(want) || !slices.Contains(got[:2], "redis.md") || !slices.Equal(got[2:], want[2:]) {
		t.Fatalf("ranking = %v, want %v", got, want)
	}
}

func TestSearchNoteFilesSeesChangesAndDeletes(t *testing.T) {
	root := t.TempDir()
	writeNotes(t, root, map[string]string{"a.md": "old text", "b.md": "needle"})
	if hits, _ := searchNoteFiles(root, []string{"needle"}, true); !slices.Equal(hitPaths(hits), []string{"b.md"}) {
		t.Fatalf("first search = %v", hitPaths(hits))
	}

	// 修改后（大小改变）缓存必须失效
	writeNotes(t, root, map[string]string{"a.md": "now has the needle"})
	if err := os.Remove(filepath.Join(root, "b.md")); err != nil {
		t.Fatal(err)
	}
	if hits, _ := searchNoteFiles(root, []string{"needle"}, true); !slices.Equal(hitPaths(hits), []string{"a.md"}) {
		t.Fatalf("after change = %v", hitPaths(hits))
	}
	noteContentCache.mu.Lock()
	_, stale := noteContentCache.docs[filepath.Join(root, "b.md")]
	noteContentCache.mu.Unlock()
	if stale {
		t.Fatal("deleted file still cached")
	}
}

func TestCenterSnippet(t *testing.T) {
	line := strings.Repeat("前文", 100) + "KEYWORD" + strings.Repeat("后文", 100)
	snippet := centerSnippet(line, strings.Index(line, "KEYWORD"), 60)
	if !strings.Contains(snippet, "KEYWORD") || !strings.HasPrefix(snippet, "…") || !strings.HasSuffix(snippet, "…") {
		t.Fatalf("snippet = %q", snippet)
	}
	if n := len([]rune(snippet)); n > 62 {
		t.Fatalf("snippet has %d runes, want ≤ 62", n)
	}
	if got := centerSnippet("short line", 6, 60); got != "short line" {
		t.Fatalf("short snippet = %q", got)
	}
}

func TestWebSearchSkipsHiddenDirs(t *testing.T) {
	gin.SetMode(gin.TestMode)
	root := t.TempDir()
	writeNotes(t, root, map[string]string{".git/mysql.md": "mysql", "work/mysql.md": "mysql"})
	response := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(response)
	performSearch(c, root, "/mysql")
	var result DirectoryResponse
	if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if got := collectSearchFileNames(result.Results); !slices.Equal(got, []string{"mysql.md"}) || result.Results[0].Text != "work" {
		t.Fatalf("results = %s", response.Body.String())
	}
}
