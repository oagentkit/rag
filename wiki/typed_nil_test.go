package wiki

import (
	"context"
	"testing"
)

// NewIndexedStore 与 SyncAll 的 Store/Indexer 参数为 typed-nil（接口非 nil、
// 持有 nil 指针）时与 nil 同口径：NewIndexedStore 返回 nil / 退化为 inner；
// SyncAll 返回错误，不得在 nil 接收者方法上 panic。
func TestWikiTypedNilStoreAndIndexer(t *testing.T) {
	var nilStore *MemoryStore
	if got := NewIndexedStore(nilStore, &fakeIndexer{}); got != nil {
		t.Fatalf("typed-nil inner 应返回 nil，实得 %T", got)
	}
	inner := NewMemoryStore()
	var nilIdx *fakeIndexer
	if got := NewIndexedStore(inner, nilIdx); got != inner {
		t.Fatalf("typed-nil Indexer 应退化为 inner，实得 %T", got)
	}
	idx := &fakeIndexer{}
	if err := SyncAll(context.Background(), nilStore, idx); err == nil {
		t.Fatal("SyncAll typed-nil Store 应报错")
	}
	if err := SyncAll(context.Background(), inner, nilIdx); err == nil {
		t.Fatal("SyncAll typed-nil Indexer 应报错")
	}
}
