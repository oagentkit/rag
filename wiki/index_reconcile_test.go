package wiki

import (
	"context"
	"errors"
	"testing"
)

// flakyWikiIndexer 可注入 N 次索引写入失败 / 删除失败的内存 Indexer。
type flakyWikiIndexer struct {
	indexed     map[string]string
	deleted     map[string]bool
	indexFail   int // 前 N 次 Index 失败
	deleteFail  int // 前 N 次 DeleteFile 失败
	indexCalls  int
	deleteCalls int
}

func newFlakyWikiIndexer() *flakyWikiIndexer {
	return &flakyWikiIndexer{indexed: map[string]string{}, deleted: map[string]bool{}}
}

func (f *flakyWikiIndexer) Index(_ context.Context, file, content string) error {
	f.indexCalls++
	if f.indexFail > 0 {
		f.indexFail--
		return errors.New("injected: index backend unavailable")
	}
	f.indexed[file] = content
	return nil
}

func (f *flakyWikiIndexer) DeleteFile(_ context.Context, file string) error {
	f.deleteCalls++
	if f.deleteFail > 0 {
		f.deleteFail--
		return errors.New("injected: delete backend unavailable")
	}
	delete(f.indexed, file)
	f.deleted[file] = true
	return nil
}

func singlePageCompiler(slug, body string) Compiler {
	return func(_ context.Context, _ Source, _ []*Page) ([]*Page, error) {
		return []*Page{{Slug: slug, Title: "T", Body: body}}, nil
	}
}

// TestIngestRetryReindexesAfterIndexFailure 回归 rag#262：IndexedStore.Put 索引
// 失败后重试 Ingest 命中 unchanged 短路，旧实现重试返回成功却不补索引——页面
// 在库中可读、检索侧永久缺失。重试必须把索引补齐（或再次失败并报错）。
func TestIngestRetryReindexesAfterIndexFailure(t *testing.T) {
	ctx := context.Background()
	idx := newFlakyWikiIndexer()
	idx.indexFail = 1
	st := NewIndexedStore(NewMemoryStore(), idx)

	if _, err := Ingest(ctx, st, singlePageCompiler("alpha", "body v1"), Source{ID: "s1"}); err == nil {
		t.Fatal("首次 Ingest 应因索引失败报错")
	}
	if pg, err := st.Get(ctx, "alpha"); err != nil || pg == nil || pg.Version != 1 {
		t.Fatalf("首次 Ingest 失败后页面应已落库 v1，实得 %+v, %v", pg, err)
	}

	res, err := Ingest(ctx, st, singlePageCompiler("alpha", "body v1"), Source{ID: "s1"})
	if err != nil {
		t.Fatalf("重试 Ingest 不应失败: %v", err)
	}
	if len(res.Unchanged) != 1 || res.Unchanged[0] != "alpha" {
		t.Fatalf("重试应走 unchanged，实得 %+v", res)
	}
	if got := idx.indexed[PageFileName("alpha")]; got != "body v1" {
		t.Fatalf("重试成功后索引仍缺失/陈旧: %v", idx.indexed)
	}
}

// TestIngestRetryFailsWhileIndexStillDown 重试时索引仍不可用必须上抛错误，
// 不得返回「成功但索引缺失」（#262 的静默不一致正是假成功造成）。
func TestIngestRetryFailsWhileIndexStillDown(t *testing.T) {
	ctx := context.Background()
	idx := newFlakyWikiIndexer()
	idx.indexFail = 2
	st := NewIndexedStore(NewMemoryStore(), idx)

	if _, err := Ingest(ctx, st, singlePageCompiler("alpha", "body v1"), Source{ID: "s1"}); err == nil {
		t.Fatal("首次 Ingest 应报错")
	}
	if _, err := Ingest(ctx, st, singlePageCompiler("alpha", "body v1"), Source{ID: "s1"}); err == nil {
		t.Fatal("索引仍不可用时重试 Ingest 不得返回成功（索引缺失）")
	}
	if len(idx.indexed) != 0 {
		t.Fatalf("索引不该有内容: %v", idx.indexed)
	}
	// 索引恢复后再次重试应补齐。
	if _, err := Ingest(ctx, st, singlePageCompiler("alpha", "body v1"), Source{ID: "s1"}); err != nil {
		t.Fatalf("索引恢复后重试应成功: %v", err)
	}
	if got := idx.indexed[PageFileName("alpha")]; got != "body v1" {
		t.Fatalf("索引未补齐: %v", idx.indexed)
	}
}

// TestDeleteRetryRemovesGhostIndex 回归 rag#263：DeleteFile 失败后页面已从库中
// 删除，重试 Delete 旧实现恒返回 ErrNotFound 且永远走不到索引清理——幽灵索引
// 行残留、已删页面仍可检索。重试必须补删幽灵行。
func TestDeleteRetryRemovesGhostIndex(t *testing.T) {
	ctx := context.Background()
	idx := newFlakyWikiIndexer()
	st := NewIndexedStore(NewMemoryStore(), idx)
	if _, err := Ingest(ctx, st, singlePageCompiler("alpha", "body v1"), Source{ID: "s1"}); err != nil {
		t.Fatalf("seed Ingest: %v", err)
	}
	pg, err := st.Get(ctx, "alpha")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if idx.indexed[PageFileName("alpha")] != "body v1" {
		t.Fatalf("seed 索引缺失: %v", idx.indexed)
	}

	idx.deleteFail = 1
	if err := st.Delete(ctx, "alpha", pg.Version); err == nil {
		t.Fatal("首次 Delete 应因索引清理失败报错")
	}
	if _, err := st.Get(ctx, "alpha"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("页面应已从库中删除: %v", err)
	}

	derr := st.Delete(ctx, "alpha", pg.Version)
	if derr != nil {
		t.Fatalf("重试 Delete 应补删索引并返回 nil（幂等），实得 %v", derr)
	}
	if len(idx.indexed) != 0 || !idx.deleted[PageFileName("alpha")] {
		t.Fatalf("幽灵索引行未补删: indexed=%v deleted=%v", idx.indexed, idx.deleted)
	}
}

// TestFlushIndexReconcilesPendingSyncAndDelete FlushIndex 补完待同步与待删除
// 两类标记（#262/#263 的统一对账入口），无待补项时为 no-op。
func TestFlushIndexReconcilesPendingSyncAndDelete(t *testing.T) {
	ctx := context.Background()
	idx := newFlakyWikiIndexer()
	st := NewIndexedStore(NewMemoryStore(), idx)

	idx.indexFail = 1
	if err := st.Put(ctx, &Page{Slug: "alpha", Body: "body v1"}); err == nil {
		t.Fatal("Put 索引失败应报错")
	}
	if err := FlushIndex(ctx, st); err != nil {
		t.Fatalf("FlushIndex 补推: %v", err)
	}
	if got := idx.indexed[PageFileName("alpha")]; got != "body v1" {
		t.Fatalf("补推后索引 = %v", idx.indexed)
	}

	idx.deleteFail = 1
	if err := st.Delete(ctx, "alpha", 0); err == nil {
		t.Fatal("Delete 索引清理失败应报错")
	}
	if err := FlushIndex(ctx, st); err != nil {
		t.Fatalf("FlushIndex 补删: %v", err)
	}
	if len(idx.indexed) != 0 || !idx.deleted[PageFileName("alpha")] {
		t.Fatalf("补删后索引仍残留: indexed=%v deleted=%v", idx.indexed, idx.deleted)
	}

	calls := idx.indexCalls + idx.deleteCalls
	if err := FlushIndex(ctx, st); err != nil {
		t.Fatalf("无待补项 FlushIndex: %v", err)
	}
	if idx.indexCalls+idx.deleteCalls != calls {
		t.Fatal("无待补项不应再调索引")
	}
}

// TestFlushIndexKeepsPendingOnFailure 补推仍失败时保留标记并返回错误，索引恢复
// 后再调用即可补齐。
func TestFlushIndexKeepsPendingOnFailure(t *testing.T) {
	ctx := context.Background()
	idx := newFlakyWikiIndexer()
	idx.indexFail = 2
	st := NewIndexedStore(NewMemoryStore(), idx)

	if err := st.Put(ctx, &Page{Slug: "alpha", Body: "body v1"}); err == nil {
		t.Fatal("Put 索引失败应报错")
	}
	if err := FlushIndex(ctx, st); err == nil {
		t.Fatal("索引仍不可用时 FlushIndex 应报错")
	}
	if err := FlushIndex(ctx, st); err != nil {
		t.Fatalf("索引恢复后 FlushIndex 应成功: %v", err)
	}
	if got := idx.indexed[PageFileName("alpha")]; got != "body v1" {
		t.Fatalf("恢复后索引未补齐: %v", idx.indexed)
	}
}

// TestFlushIndexPendingSyncTurnsIntoDelete 待同步页面在内层已被删除时，补推
// 不得把已删页面的旧内容重新推回索引，而应转为补删该页索引行。
func TestFlushIndexPendingSyncTurnsIntoDelete(t *testing.T) {
	ctx := context.Background()
	inner := NewMemoryStore()
	idx := newFlakyWikiIndexer()
	idx.indexFail = 1
	st := NewIndexedStore(inner, idx)

	if err := st.Put(ctx, &Page{Slug: "alpha", Body: "body v1"}); err == nil {
		t.Fatal("Put 索引失败应报错")
	}
	if err := inner.Delete(ctx, "alpha", 0); err != nil {
		t.Fatalf("inner.Delete: %v", err)
	}
	if err := FlushIndex(ctx, st); err != nil {
		t.Fatalf("FlushIndex: %v", err)
	}
	if len(idx.indexed) != 0 || !idx.deleted[PageFileName("alpha")] {
		t.Fatalf("已删页面不该被重推索引: indexed=%v deleted=%v", idx.indexed, idx.deleted)
	}
}

// TestPutAfterFailedDeleteClearsPendingDelete 删除索引失败（幽灵行）后重建
// 同名页并成功索引：待删除标记必须被清除，后续补账不得把新索引删掉。
func TestPutAfterFailedDeleteClearsPendingDelete(t *testing.T) {
	ctx := context.Background()
	idx := newFlakyWikiIndexer()
	st := NewIndexedStore(NewMemoryStore(), idx)
	if err := st.Put(ctx, &Page{Slug: "alpha", Body: "body v1"}); err != nil {
		t.Fatalf("seed Put: %v", err)
	}
	idx.deleteFail = 1
	if err := st.Delete(ctx, "alpha", 0); err == nil {
		t.Fatal("Delete 索引清理失败应报错")
	}
	if err := st.Put(ctx, &Page{Slug: "alpha", Body: "body v2"}); err != nil {
		t.Fatalf("重建 Put: %v", err)
	}
	if err := FlushIndex(ctx, st); err != nil {
		t.Fatalf("FlushIndex: %v", err)
	}
	if got := idx.indexed[PageFileName("alpha")]; got != "body v2" {
		t.Fatalf("待删除标记未清除，新索引被误删: indexed=%v deleted=%v", idx.indexed, idx.deleted)
	}
}

// TestSyncAllFlushesPendingIndexWork SyncAll 在 *IndexedStore 上顺带补完待同步
// 与待删除标记（全量重推 + 补删幽灵行）。
func TestSyncAllFlushesPendingIndexWork(t *testing.T) {
	ctx := context.Background()
	idx := newFlakyWikiIndexer()
	st := NewIndexedStore(NewMemoryStore(), idx)

	idx.indexFail = 1
	if err := st.Put(ctx, &Page{Slug: "alpha", Body: "body v1"}); err == nil {
		t.Fatal("Put 索引失败应报错")
	}
	if err := SyncAll(ctx, st, idx); err != nil {
		t.Fatalf("SyncAll: %v", err)
	}
	if got := idx.indexed[PageFileName("alpha")]; got != "body v1" {
		t.Fatalf("SyncAll 后索引 = %v", idx.indexed)
	}

	idx.deleteFail = 1
	if err := st.Delete(ctx, "alpha", 0); err == nil {
		t.Fatal("Delete 索引清理失败应报错")
	}
	if err := SyncAll(ctx, st, idx); err != nil {
		t.Fatalf("SyncAll 补删: %v", err)
	}
	if len(idx.indexed) != 0 {
		t.Fatalf("SyncAll 后幽灵索引行未补删: %v", idx.indexed)
	}
}

// TestFlushIndexRequiresIndexedStore 非 *IndexedStore 或 nil 没有待补状态，
// FlushIndex 明确报错而不是静默 no-op。
func TestFlushIndexRequiresIndexedStore(t *testing.T) {
	ctx := context.Background()
	if err := FlushIndex(ctx, NewMemoryStore()); err == nil {
		t.Fatal("非 *IndexedStore 应报错")
	}
	if err := FlushIndex(ctx, nil); err == nil {
		t.Fatal("nil Store 应报错")
	}
}
