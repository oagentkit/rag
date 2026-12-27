package milvus

// 回归：NewStore 只判 embedder == nil——typed-nil Embedder 绕过拒绝，随后
// embedder.Dim() 在 nil 接收者上 panic（rag#34 承诺 embedder 为 nil 返回 error）。

import (
	"context"
	"testing"

	"github.com/oagentkit/rag"
)

type typedNilEmbedder struct{ rag.Embedder }

func TestNewStoreTypedNilEmbedderRejected(t *testing.T) {
	var emb *typedNilEmbedder
	if _, err := NewStore(context.Background(), Config{}, emb); err == nil {
		t.Fatal("typed-nil embedder 应返回 error，不应 panic")
	}
}
