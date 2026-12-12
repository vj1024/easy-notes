package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeBenchCorpus 生成约 3000 篇、每篇约 6 KB 的中英文混合笔记。
func writeBenchCorpus(b *testing.B) string {
	b.Helper()
	root := b.TempDir()
	para := strings.Repeat("今天整理了数据库索引的笔记，记录 MySQL 和 PostgreSQL 的差异。Some English text about caching and queues. ", 40)
	for i := range 3000 {
		dir := filepath.Join(root, fmt.Sprintf("area-%02d", i%30), fmt.Sprintf("topic-%02d", i%7))
		if err := os.MkdirAll(dir, 0755); err != nil {
			b.Fatal(err)
		}
		body := fmt.Sprintf("# 笔记 %d\n\n%s\n", i, para)
		if i%500 == 0 {
			body += "唯一关键词 kubernetes-needle 出现在这里\n"
		}
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("note-%04d.md", i)), []byte(body), 0644); err != nil {
			b.Fatal(err)
		}
	}
	return root
}

func BenchmarkSearchContent(b *testing.B) {
	oldBase := baseDir
	baseDir = writeBenchCorpus(b)
	b.Cleanup(func() { baseDir = oldBase })

	b.ResetTimer()
	for b.Loop() {
		_, out, err := mcpSearchNotes(b.Context(), nil, searchNotesInput{Query: "kubernetes-needle", Limit: 100})
		if err != nil || len(out.Results) != 6 {
			b.Fatalf("results = %d, err = %v", len(out.Results), err)
		}
	}
}
