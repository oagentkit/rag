package wiki

// 回归：Ingest 只判 st == nil——typed-nil Store 绕过拒绝，st.List 在 nil
// 接收者上 panic（同包 isNilValue 已用于 NewIndexedStore/SyncAll）。

import (
	"context"
	"testing"
)

type typedNilStore struct{ Store }

func TestIngestTypedNilStoreRejected(t *testing.T) {
	var st *typedNilStore
	compiler := Compiler(func(ctx context.Context, source Source, existing []*Page) ([]*Page, error) {
		return nil, nil
	})
	_, err := Ingest(context.Background(), st, compiler, Source{ID: "s1"})
	if err == nil {
		t.Fatal("typed-nil Store 应返回 error，不应 panic")
	}
}
