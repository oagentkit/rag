package rag

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestLocalScanSkipsFileOverDefaultLimit 回归（oagentkit/rag#248）：默认扫描
// 对单个 *.md 有 8 MiB 字节上限——stat 守卫在 os.ReadFile 前 fail-closed
// 跳过超大文件（对齐 textx/codeintel），不读入内存、不产块。
// 只用旧实现已有符号（scanOutcome.index/readOK），可在旧实现上行为判红：
// 旧实现无上限整读 8 MiB+1 文件并切出大量块。
func TestLocalScanSkipsFileOverDefaultLimit(t *testing.T) {
	dir := t.TempDir()
	huge := filepath.Join(dir, "huge.md")
	f, err := os.Create(huge)
	if err != nil {
		t.Fatal(err)
	}
	// 稀疏文件：stat 大小 8 MiB+1，不真占磁盘/不真分配测试内存。
	if err := f.Truncate(8<<20 + 1); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	l, err := NewLocal(dir)
	if err != nil {
		t.Fatal(err)
	}
	out := l.scanMarkdown(context.Background())
	if out.readOK != 0 {
		t.Fatalf("超过默认 8 MiB 上限的文件不应被读入: readOK=%d", out.readOK)
	}
	if len(out.index) != 0 {
		t.Fatalf("超过默认 8 MiB 上限的文件不应入索引: chunks=%d", len(out.index))
	}
}

// TestLocalScanLimits 回归（oagentkit/rag#248）：单文件字节 / 语料总量 /
// 文件数三类上限用小 cap 选项构造——旧实现无任何上限，超限文件全部入索引
// （本用例使用新选项，旧实现编译即 FAIL）；新实现 fail-closed 跳过超限文件、
// 计数进 scanOutcome，且不中止其余合法文件的索引。
func TestLocalScanLimits(t *testing.T) {
	const small = "# A\n\nalphatoken\n"                          // 16 B
	bigContent := "# B\n\nbetatoken " + strings.Repeat("x", 200) // > 128 B（单文件超限形态）

	cases := []struct {
		name          string
		files         map[string]string
		opts          []LocalOption
		wantIndexed   []string
		wantSkipped   []string
		wantFileLarge int
		wantOverTotal int
		wantOverFiles int
	}{
		{
			name: "file_bytes_cap",
			files: map[string]string{
				"a.md": small,
				"b.md": bigContent,
			},
			opts:          []LocalOption{WithMaxFileBytes(128)},
			wantIndexed:   []string{"a.md"},
			wantSkipped:   []string{"b.md"},
			wantFileLarge: 1,
		},
		{
			name: "total_bytes_cap",
			files: map[string]string{
				"a.md": "# A\n\nalphatoken\n", // 16 B
				"b.md": "# B\n\nbetatoken\n",  // 16 B
				"c.md": "# C\n\ngammatoken\n", // 16 B
			},
			opts:          []LocalOption{WithMaxTotalBytes(40)},
			wantIndexed:   []string{"a.md", "b.md"},
			wantSkipped:   []string{"c.md"},
			wantOverTotal: 1,
		},
		{
			name: "file_count_cap",
			files: map[string]string{
				"a.md": small,
				"b.md": "# B\n\nbetatoken\n",
			},
			opts:          []LocalOption{WithMaxFiles(1)},
			wantIndexed:   []string{"a.md"},
			wantSkipped:   []string{"b.md"},
			wantOverFiles: 1,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			for name, content := range tc.files {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			l, err := NewLocal(dir, tc.opts...)
			if err != nil {
				t.Fatal(err)
			}
			out := l.scanMarkdown(context.Background())
			if out.skippedFileTooLarge != tc.wantFileLarge ||
				out.skippedOverTotal != tc.wantOverTotal ||
				out.skippedOverFiles != tc.wantOverFiles {
				t.Fatalf("skip 计数=%d/%d/%d want %d/%d/%d（单文件/总量/文件数）",
					out.skippedFileTooLarge, out.skippedOverTotal, out.skippedOverFiles,
					tc.wantFileLarge, tc.wantOverTotal, tc.wantOverFiles)
			}

			tokens := map[string]string{
				"a.md": "alphatoken",
				"b.md": "betatoken",
				"c.md": "gammatoken",
			}
			fileSet := func(name string) bool {
				for _, c := range out.index {
					if c.chunk.Metadata["file"] == name {
						return true
					}
				}
				return false
			}
			for _, name := range tc.wantIndexed {
				if !fileSet(name) {
					t.Fatalf("%s 应入索引", name)
				}
				tok := tokens[name]
				chunks, rerr := l.Retrieve(context.Background(), tok, 5, Filter{"file": name})
				if rerr != nil || len(chunks) == 0 {
					t.Fatalf("%s 应可检索（token=%s）: err=%v chunks=%d", name, tok, rerr, len(chunks))
				}
			}
			for _, name := range tc.wantSkipped {
				if fileSet(name) {
					t.Fatalf("%s 超限应被跳过，实际入索引", name)
				}
				tok := tokens[name]
				chunks, rerr := l.Retrieve(context.Background(), tok, 5, nil)
				if rerr != nil {
					t.Fatalf("Retrieve: %v", rerr)
				}
				for _, c := range chunks {
					if c.Metadata["file"] == name {
						t.Fatalf("%s 超限不应可检索: %+v", name, c)
					}
				}
			}
		})
	}
}

// TestLocalScanLimitDefaultsAndOptions 钉住默认上限与 option 归一化：
// 不传选项用默认值；非正 option 视为未设置（沿用默认值，不关闭上限）；
// 有效 option 覆盖对应上限。
func TestLocalScanLimitDefaultsAndOptions(t *testing.T) {
	l, err := NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if l.maxFileBytes != DefaultLocalMaxFileBytes ||
		l.maxTotalBytes != DefaultLocalMaxTotalBytes ||
		l.maxFiles != DefaultLocalMaxFiles {
		t.Fatalf("默认上限=%d/%d/%d want %d/%d/%d",
			l.maxFileBytes, l.maxTotalBytes, l.maxFiles,
			DefaultLocalMaxFileBytes, DefaultLocalMaxTotalBytes, DefaultLocalMaxFiles)
	}

	zero, err := NewLocal(t.TempDir(),
		nil, WithMaxFileBytes(0), WithMaxTotalBytes(-1), WithMaxFiles(0))
	if err != nil {
		t.Fatal(err)
	}
	if zero.maxFileBytes != DefaultLocalMaxFileBytes ||
		zero.maxTotalBytes != DefaultLocalMaxTotalBytes ||
		zero.maxFiles != DefaultLocalMaxFiles {
		t.Fatalf("非正 option 应沿用默认值: %d/%d/%d",
			zero.maxFileBytes, zero.maxTotalBytes, zero.maxFiles)
	}

	custom, err := NewLocal(t.TempDir(),
		WithMaxFileBytes(123), WithMaxTotalBytes(456), WithMaxFiles(7))
	if err != nil {
		t.Fatal(err)
	}
	if custom.maxFileBytes != 123 || custom.maxTotalBytes != 456 || custom.maxFiles != 7 {
		t.Fatalf("option 未生效: %d/%d/%d", custom.maxFileBytes, custom.maxTotalBytes, custom.maxFiles)
	}
}
