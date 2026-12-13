package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestMergeText(t *testing.T) {
	tests := []struct {
		name               string
		base, mine, theirs string
		want               string
		clean              bool
	}{
		{
			name: "不同行的修改自动合并",
			base: "a\nb\nc\nd\ne\n", mine: "A\nb\nc\nd\ne\n", theirs: "a\nb\nc\nd\nE\n",
			want: "A\nb\nc\nd\nE\n", clean: true,
		},
		{
			name: "两边做了相同修改",
			base: "a\nb\n", mine: "a\nB\n", theirs: "a\nB\n",
			want: "a\nB\n", clean: true,
		},
		{
			name: "一边追加、一边改开头",
			base: "# t\n\nbody\n", mine: "# title\n\nbody\n", theirs: "# t\n\nbody\nmore\n",
			want: "# title\n\nbody\nmore\n", clean: true,
		},
		{
			name: "保留 CRLF 和末行无换行",
			base: "a\r\nb\r\nc\r\nd", mine: "A\r\nb\r\nc\r\nd", theirs: "a\r\nb\r\nc\r\nD",
			want: "A\r\nb\r\nc\r\nD", clean: true,
		},
		{
			name: "同一行冲突",
			base: "x\nsame\ny\n", mine: "x\nmine\ny\n", theirs: "x\ntheirs\ny\n",
			want:  "x\n<<<<<<< 我的修改\nmine\n=======\ntheirs\n>>>>>>> 其他端的修改\ny\n",
			clean: false,
		},
		{
			name: "空基准两边都新增",
			base: "", mine: "m\n", theirs: "t\n",
			want:  "<<<<<<< 我的修改\nm\n=======\nt\n>>>>>>> 其他端的修改\n",
			clean: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, clean := mergeText(tt.base, tt.mine, tt.theirs)
			if got != tt.want || clean != tt.clean {
				t.Fatalf("mergeText = %q, %v; want %q, %v", got, clean, tt.want, tt.clean)
			}
		})
	}
}

func TestVersionCacheEvictsLeastRecentlyUsed(t *testing.T) {
	c := newVersionCache(10)
	a := c.put("aaaa")
	b := c.put("bbbb")
	c.get(a) // a 变为最近使用
	c.put("cccc")
	if _, ok := c.get(b); ok {
		t.Fatal("least recently used entry was not evicted")
	}
	if got, ok := c.get(a); !ok || got != "aaaa" {
		t.Fatalf("get(a) = %q, %v", got, ok)
	}
}

func useTempBaseDir(t *testing.T) {
	t.Helper()
	old := baseDir
	baseDir = t.TempDir()
	t.Cleanup(func() { baseDir = old })
}

func writeNote(t *testing.T, name, content string) string {
	t.Helper()
	path := filepath.Join(baseDir, name)
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
	return path
}

func readNote(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestSaveNoteMerging(t *testing.T) {
	useTempBaseDir(t)
	const base = "one\ntwo\nthree\nfour\n"

	t.Run("基准未变直接写入", func(t *testing.T) {
		path := writeNote(t, "plain.md", base)
		got, err := saveNoteMerging(path, noteVersions.put(base), "ONE\ntwo\nthree\nfour\n")
		if err != nil || got.Merged || readNote(t, path) != "ONE\ntwo\nthree\nfour\n" {
			t.Fatalf("got %+v, %v, file %q", got, err, readNote(t, path))
		}
	})

	t.Run("别处修改了其他行则合并", func(t *testing.T) {
		path := writeNote(t, "merge.md", base)
		baseVersion := noteVersions.put(base)
		writeNote(t, "merge.md", "one\ntwo\nthree\nFOUR\n")
		got, err := saveNoteMerging(path, baseVersion, "ONE\ntwo\nthree\nfour\n")
		const want = "ONE\ntwo\nthree\nFOUR\n"
		if err != nil || !got.Merged || got.Content != want || readNote(t, path) != want {
			t.Fatalf("got %+v, %v, file %q", got, err, readNote(t, path))
		}
		if got.Version != contentVersion([]byte(want)) {
			t.Fatalf("version = %s", got.Version)
		}
		// 保存期间继续输入的客户端会以本次提交内容为基准再次保存
		if _, ok := noteVersions.get(contentVersion([]byte("ONE\ntwo\nthree\nfour\n"))); !ok {
			t.Fatal("submitted content not cached as next base")
		}
	})

	t.Run("同一行冲突不写入", func(t *testing.T) {
		path := writeNote(t, "conflict.md", base)
		baseVersion := noteVersions.put(base)
		writeNote(t, "conflict.md", "theirs\ntwo\nthree\nfour\n")
		_, err := saveNoteMerging(path, baseVersion, "mine\ntwo\nthree\nfour\n")
		var conflict *mergeConflictError
		if !errors.As(err, &conflict) || conflict.BaseMissing || !strings.Contains(conflict.Marked, "<<<<<<< ") {
			t.Fatalf("err = %v", err)
		}
		if readNote(t, path) != "theirs\ntwo\nthree\nfour\n" {
			t.Fatal("conflicting save overwrote the note")
		}
	})

	t.Run("找不到基准版本按冲突处理", func(t *testing.T) {
		path := writeNote(t, "nobase.md", "server\n")
		_, err := saveNoteMerging(path, "0000000000000000", "client\n")
		var conflict *mergeConflictError
		if !errors.As(err, &conflict) || !conflict.BaseMissing || conflict.Current != "server\n" {
			t.Fatalf("err = %v", err)
		}
	})

	t.Run("文件已删除则新建", func(t *testing.T) {
		path := filepath.Join(baseDir, "gone.md")
		if _, err := saveNoteMerging(path, "0000000000000000", "back\n"); err != nil || readNote(t, path) != "back\n" {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestWebGetAndSaveWithBaseVersion(t *testing.T) {
	gin.SetMode(gin.TestMode)
	useTempBaseDir(t)
	path := writeNote(t, "web.md", "title\n\nbody\n")

	router := gin.New()
	router.GET("/api/files/*path", handleFileGet)
	router.POST("/api/files/*path", handleFileUpload)
	do := func(method, body, baseVersion string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "/api/files/web.md", strings.NewReader(body))
		req.Header.Set("Content-Type", "text/plain")
		if baseVersion != "" {
			req.Header.Set(baseVersionHeader, baseVersion)
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}

	get := do(http.MethodGet, "", "")
	version := get.Header().Get(noteVersionHeader)
	if get.Code != http.StatusOK || get.Body.String() != "title\n\nbody\n" || version != contentVersion([]byte("title\n\nbody\n")) {
		t.Fatalf("GET = %d %q version %q", get.Code, get.Body.String(), version)
	}
	if get.Header().Get("Cache-Control") != "no-cache" {
		t.Fatal("note GET must revalidate")
	}

	// 别处在末尾追加，本端改标题：应合并
	writeNote(t, "web.md", "title\n\nbody\nappended\n")
	save := do(http.MethodPost, "TITLE\n\nbody\n", version)
	var saved saveResponse
	if err := json.Unmarshal(save.Body.Bytes(), &saved); err != nil || save.Code != http.StatusOK {
		t.Fatalf("save = %d %s", save.Code, save.Body.String())
	}
	const want = "TITLE\n\nbody\nappended\n"
	if !saved.Merged || saved.Content != want || readNote(t, path) != want || saved.OwnVersion != contentVersion([]byte("TITLE\n\nbody\n")) {
		t.Fatalf("saved = %+v, file %q", saved, readNote(t, path))
	}

	// 基于过期版本修改同一行：409 且不写入
	conflict := do(http.MethodPost, "other title\n\nbody\nappended\n", version)
	var resp conflictResponse
	if err := json.Unmarshal(conflict.Body.Bytes(), &resp); err != nil || conflict.Code != http.StatusConflict {
		t.Fatalf("conflict = %d %s", conflict.Code, conflict.Body.String())
	}
	if resp.Current != want || resp.Version != saved.Version || !strings.Contains(resp.Marked, "other title") || readNote(t, path) != want {
		t.Fatalf("conflict resp = %+v", resp)
	}

	// 不带基准版本保持旧行为：直接覆盖
	if legacy := do(http.MethodPost, "legacy\n", ""); legacy.Code != http.StatusOK || readNote(t, path) != "legacy\n" {
		t.Fatalf("legacy save = %d, file %q", legacy.Code, readNote(t, path))
	}
}
