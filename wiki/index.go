package wiki

import (
	"context"
	"reflect"
	"slices"
	"sync"

	"github.com/oekit/pkg/errors"
)

// Indexer 是 wiki 与 rag 读侧索引的写入接缝。wiki 不做检索：页面写入后由
// 宿主通过 Indexer 同步给既有索引后端，保证「写入返回即可检索」。
//
// *milvus.Store（向量后端子包）的方法集天然满足本接口（Index/DeleteFile）；文件后端与
// rag.Local 共目录时，可用调用 Local.Rescan 的适配器实现。
type Indexer interface {
	// Index 写入/覆盖一个页面的索引。file 使用 PageFileName(slug)；返回 nil
	// 后该页面必须已可检索（同步可见，不得依赖后台重扫）。
	Index(ctx context.Context, file string, content string) error
	// DeleteFile 删除该 file 的全部索引数据。
	DeleteFile(ctx context.Context, file string) error
}

// indexPendingKind 单页在索引侧待补的工作类型（rag#262/#263）。
type indexPendingKind int

const (
	// pendingIndexSync Put 落库成功而索引失败：待按库中正文重推该页索引。
	pendingIndexSync indexPendingKind = iota + 1
	// pendingIndexDelete Delete 落库成功而索引清理失败：待补删该页的索引行。
	pendingIndexDelete
)

// IndexedStore 在 Store 写成功后同步索引。Get/List 直接委托内层；
// Put/Delete 先落库、后索引。
//
// 失败语义：存储写成功而索引失败时返回 error，但**存储已提交**（页面版本
// 已递增）。失败的那份索引工作记入内部的待补集合（rag#262/#263）：
//   - Put 索引失败：该页记为待同步。重试 Ingest 命中 unchanged 时会先把索引
//     补齐再报成功（仍失败则报错）；也可调用 FlushIndex 显式补推；
//   - Delete 索引清理失败：该页记为待删除。重试 Delete 命中 ErrNotFound 时先
//     补删索引，成功即返回 nil（删除幂等）；FlushIndex / SyncAll 也会补删。
//
// 待补集合只保存在本进程内存中：进程重启后需用 SyncAll（全量重推）+ 后端
// 清理能力（如 Milvus 的 Sweep）对账。索引实现应尽量幂等。方法可并发调用。
type IndexedStore struct {
	inner Store
	idx   Indexer

	mu      sync.Mutex
	pending map[string]indexPendingKind // slug → 待补的索引工作
}

// NewIndexedStore 用 Indexer 装饰 Store。
//
// inner 为 nil 返回 nil；idx 为 nil 时退化为 inner（不索引）。
func NewIndexedStore(inner Store, idx Indexer) Store {
	if isNilValue(inner) {
		return nil
	}
	if isNilValue(idx) {
		return inner
	}
	return &IndexedStore{inner: inner, idx: idx, pending: map[string]indexPendingKind{}}
}

var _ Store = (*IndexedStore)(nil)

// isNilValue 接口值的 nil 判定（含包装在接口里的 typed-nil 指针）：只判
// inner == nil / idx == nil 会放行 typed-nil，随后在其方法上 nil 解引用 panic；
// typed-nil 与 nil 同口径（NewIndexedStore 退化/返回 nil，SyncAll 报错）。
func isNilValue(v any) bool {
	if v == nil {
		return true
	}
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Pointer, reflect.Map, reflect.Slice, reflect.Interface, reflect.Func:
		return rv.IsNil()
	}
	return false
}

// Get 实现 Store（委托）。
func (s *IndexedStore) Get(ctx context.Context, slug string) (*Page, error) {
	return s.inner.Get(ctx, slug)
}

// List 实现 Store（委托）。
func (s *IndexedStore) List(ctx context.Context) ([]*Page, error) {
	return s.inner.List(ctx)
}

// Put 实现 Store：内层写成功后按 PageFileName(slug)/Body 同步索引。
//
// 索引失败时存储已提交（不回滚），该页记入待同步集合（rag#262）并返回
// error；后续 Ingest 重试或 FlushIndex 会把索引补齐。索引成功即清除该页
// 的待同步/待删除标记（覆盖「删除失败后重建同名页」的情形）。
func (s *IndexedStore) Put(ctx context.Context, page *Page) error {
	if err := s.inner.Put(ctx, page); err != nil {
		return err
	}
	if err := s.idx.Index(ctx, PageFileName(page.Slug), page.Body); err != nil {
		s.markPending(page.Slug, pendingIndexSync)
		return errors.Wrapf(err, "wiki: 页面 %q 已写入但索引失败", page.Slug)
	}
	s.clearPending(page.Slug, pendingIndexSync, pendingIndexDelete)
	return nil
}

// Delete 实现 Store：内层删除成功后清理索引。
//
// 索引清理失败时存储删除已生效，该页记入待删除集合并返回 error（rag#263）。
// 重试 Delete 时内层返回 ErrNotFound：若该页有待补索引工作则先补完（补删
// 成功返回 nil——页面已不存在且索引已清理，删除幂等；补删仍失败返回错误并
// 保留待删除标记）；无待补工作时 ErrNotFound 原样返回。
func (s *IndexedStore) Delete(ctx context.Context, slug string, expectedVersion uint64) error {
	if err := s.inner.Delete(ctx, slug, expectedVersion); err != nil {
		if errors.Is(err, ErrNotFound) {
			if _, ok := s.pendingKind(slug); ok {
				return s.reconcileSlug(ctx, slug)
			}
		}
		return err
	}
	if err := s.idx.DeleteFile(ctx, PageFileName(slug)); err != nil {
		s.markPending(slug, pendingIndexDelete)
		return errors.Wrapf(err, "wiki: 页面 %q 已删除但索引清理失败", slug)
	}
	s.clearPending(slug, pendingIndexSync, pendingIndexDelete)
	return nil
}

// indexReconciler 由维护「索引待补」集合的 Store 实现（*IndexedStore）。
// 未导出方法 ⇒ 只有本包类型（及其嵌入类型）能实现：Ingest 借此把重试真正
// 打到索引侧（rag#262），第三方 Store 实现不感知该机制。
type indexReconciler interface {
	reconcileSlug(ctx context.Context, slug string) error
}

// pendingKind 读取某页当前的待补索引工作类型。
func (s *IndexedStore) pendingKind(slug string) (indexPendingKind, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	kind, ok := s.pending[slug]
	return kind, ok
}

// markPending 记录（或覆盖）某页的待补索引工作类型。
func (s *IndexedStore) markPending(slug string, kind indexPendingKind) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pending == nil {
		s.pending = map[string]indexPendingKind{}
	}
	s.pending[slug] = kind
}

// clearPending 仅当该页当前标记属于 kinds 之一时清除，避免并发下误删更新的标记。
func (s *IndexedStore) clearPending(slug string, kinds ...indexPendingKind) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, ok := s.pending[slug]
	if !ok {
		return
	}
	for _, k := range kinds {
		if cur == k {
			delete(s.pending, slug)
			return
		}
	}
}

// reconcileSlug 补完某页在索引侧的待补工作（rag#262/#263）并返回结果：
//   - 待同步：从内层重读页面正文再推索引（不缓存旧正文）；页面已不在库中则
//     转为待删除，不把已删页面的内容重新推回索引；
//   - 待删除：补删该页索引行（DeleteFile）。
//
// 成功清除标记返回 nil；索引仍失败返回 error 并保留标记以便下次重试；没有
// 待补工作返回 nil。
func (s *IndexedStore) reconcileSlug(ctx context.Context, slug string) error {
	for {
		kind, ok := s.pendingKind(slug)
		if !ok {
			return nil
		}
		switch kind {
		case pendingIndexSync:
			page, err := s.inner.Get(ctx, slug)
			if err != nil {
				if !errors.Is(err, ErrNotFound) {
					return errors.Wrapf(err, "wiki: 补推页面 %q 索引时读取失败", slug)
				}
				s.markPending(slug, pendingIndexDelete) // 页面已删：改为补删索引
				continue
			}
			if err := s.idx.Index(ctx, PageFileName(slug), page.Body); err != nil {
				return errors.Wrapf(err, "wiki: 补推页面 %q 索引失败", slug)
			}
			s.clearPending(slug, pendingIndexSync)
			return nil
		case pendingIndexDelete:
			if err := s.idx.DeleteFile(ctx, PageFileName(slug)); err != nil {
				return errors.Wrapf(err, "wiki: 补删页面 %q 索引失败", slug)
			}
			s.clearPending(slug, pendingIndexDelete)
			return nil
		default:
			return nil
		}
	}
}

// flushPending 按 slug 升序补完全部待补索引工作；返回首个错误（失败项保留
// 标记，可再次调用重试）。单个失败不阻断其余项的尝试。
func (s *IndexedStore) flushPending(ctx context.Context) error {
	s.mu.Lock()
	slugs := make([]string, 0, len(s.pending))
	for slug := range s.pending {
		slugs = append(slugs, slug)
	}
	s.mu.Unlock()
	slices.Sort(slugs)
	var firstErr error
	for _, slug := range slugs {
		if err := ctx.Err(); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			break
		}
		if err := s.reconcileSlug(ctx, slug); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// FlushIndex 补完 *IndexedStore 记录的待同步/待删除索引工作（rag#262/#263），
// 返回首个错误（失败项保留标记，可再次调用重试）。
//
// st 必须是 NewIndexedStore 返回的 *IndexedStore；退化为内层 Store（nil
// Indexer）或宿主自实现的装饰器没有待补状态，返回错误。待补集合只在进程内
// 保存，进程重启后的全量对账仍用 SyncAll。
func FlushIndex(ctx context.Context, st Store) error {
	if isNilValue(st) {
		return errors.New("wiki: FlushIndex 需要非 nil Store")
	}
	s, ok := st.(*IndexedStore)
	if !ok {
		return errors.New("wiki: FlushIndex 需要 *IndexedStore")
	}
	return s.flushPending(ctx)
}

// SyncAll 把存储中的全部页面按 slug 升序重新推给索引，用于首次接入或索引
// 失败后的对账/重放；st 是 *IndexedStore 时顺带补完其待同步/待删除标记
// （rag#262/#263——全量重推已覆盖待同步项，补删覆盖「库里已不存在但索引仍
// 残留」的幽灵行）。后端里不存在于本存储的遗留索引行（如进程重启前的删除
// 失败）仍不在此列：调用方应结合后端能力（如 Milvus 的 Sweep）清理。
func SyncAll(ctx context.Context, st Store, idx Indexer) error {
	if isNilValue(st) {
		return errors.New("wiki: SyncAll 需要非 nil Store")
	}
	if isNilValue(idx) {
		return errors.New("wiki: SyncAll 需要非 nil Indexer")
	}
	pages, err := st.List(ctx)
	if err != nil {
		return errors.Wrapf(err, "wiki: SyncAll 读取页面失败")
	}
	for _, p := range pages {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := idx.Index(ctx, PageFileName(p.Slug), p.Body); err != nil {
			return errors.Wrapf(err, "wiki: SyncAll 同步页面 %q 失败", p.Slug)
		}
	}
	if s, ok := st.(*IndexedStore); ok {
		if err := s.flushPending(ctx); err != nil {
			return errors.Wrapf(err, "wiki: SyncAll 补完待补索引失败")
		}
	}
	return nil
}
