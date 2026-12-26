//go:build unix

package rag

import (
	"context"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// TestLocalScanSkipsFIFO 回归（oagentkit/rag#214）：知识库目录里的 FIFO 命名
// *.md 不得让扫描阻塞——此前 WalkDir 只跳过目录/非 .md，FIFO 交给 os.ReadFile
// 按 POSIX 阻塞到出现写者且不感知 ctx，NewLocal 构造期即永久挂起（自动重扫
// 路径同理，rag#133 的 ctx 取消承诺失效）。
func TestLocalScanSkipsFIFO(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "ok.md"), []byte("# 正常\n\nalpha 内容\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(dir, "pipe.md"), 0o644); err != nil {
		t.Skipf("mkfifo 不可用: %v", err)
	}
	// 指向 FIFO 的符号链接同样必须跳过（解引用后不是常规文件）。
	if err := os.Symlink("pipe.md", filepath.Join(dir, "pipe-link.md")); err != nil {
		t.Fatal(err)
	}

	type result struct {
		l   *Local
		err error
	}
	done := make(chan result, 1)
	go func() {
		l, err := NewLocal(dir)
		done <- result{l, err}
	}()
	select {
	case res := <-done:
		if res.err != nil {
			t.Fatalf("NewLocal: %v", res.err)
		}
		chunks, err := res.l.Retrieve(context.Background(), "alpha", 5, nil)
		if err != nil {
			t.Fatalf("Retrieve: %v", err)
		}
		if len(chunks) != 1 || chunks[0].Metadata["file"] != "ok.md" {
			t.Fatalf("应只索引 ok.md（FIFO 与指向 FIFO 的软链接均跳过），得到 %+v", chunks)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("NewLocal 在含 FIFO 的目录上挂起（扫描未跳过非常规文件）")
	}
}

// TestLocalScanFollowsSymlinkToRegularMarkdown 回归（oagentkit/rag#214 兼容面）：
// 指向常规 .md 文件的符号链接仍照常索引。
func TestLocalScanFollowsSymlinkToRegularMarkdown(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "real.md"), []byte("# 正常\n\nalpha 内容\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("real.md", filepath.Join(dir, "link.md")); err != nil {
		t.Fatal(err)
	}
	l, err := NewLocal(dir)
	if err != nil {
		t.Fatal(err)
	}
	chunks, err := l.Retrieve(context.Background(), "alpha", 5, Filter{"file": "link.md"})
	if err != nil {
		t.Fatal(err)
	}
	if len(chunks) != 1 {
		t.Fatalf("指向常规 md 的软链接应照常索引，得到 %d 条", len(chunks))
	}
}
