// eino 适配面（oagentkit/rag#206）：把本仓 KnowledgeService（Local/Hybrid/Milvus）
// 与自有 Embedder 接到 eino 编排生态的 retriever.Retriever / embedding.Embedder
// 接口上，可直接进 compose 图与 flow/retriever/* 组件，也可给 eino-ext 的
// indexer/retriever 复用同一 embedder 实例。
package rag

import (
	"context"
	"fmt"

	"github.com/cloudwego/eino/components/embedding"
	"github.com/cloudwego/eino/components/retriever"
	"github.com/cloudwego/eino/schema"
)

// EinoEmbedder 把自有 Embedder（float32 向量）适配为 eino embedding.Embedder
// （float64 向量）。只做类型桥接与 float32→float64 转换，不改变维度/批量语义；
// eino 侧 embedding.WithModel 对固定模型的 Embedder 无意义，透传忽略（模型由
// 内层实现决定，宿主换模型请换内层实例）。
type EinoEmbedder struct {
	inner Embedder
}

var _ embedding.Embedder = (*EinoEmbedder)(nil)

// NewEinoEmbedder 包装内层 Embedder（nil 时返回非 nil 适配器，调用期 fail-loud）。
func NewEinoEmbedder(inner Embedder) *EinoEmbedder {
	return &EinoEmbedder{inner: inner}
}

// EmbedStrings 实现 eino embedding.Embedder：逐条把 float32 向量转成 float64，
// 保持输入顺序与条数一一对应（eino 契约）。
func (e *EinoEmbedder) EmbedStrings(ctx context.Context, texts []string, _ ...embedding.Option) ([][]float64, error) {
	if e == nil || e.inner == nil {
		return nil, fmt.Errorf("rag: EinoEmbedder 未装配内层 Embedder")
	}
	vecs, err := e.inner.Embed(ctx, texts)
	if err != nil {
		return nil, err
	}
	out := make([][]float64, len(vecs))
	for i, v := range vecs {
		f := make([]float64, len(v))
		for j, x := range v {
			f[j] = float64(x)
		}
		out[i] = f
	}
	return out, nil
}

// EinoRetriever 把本仓 KnowledgeService 适配为 eino retriever.Retriever。
//
// 选项映射（eino v0.9.24 的 retriever.Options）：
//   - TopK：cap 返回条数（未给/非法时回落 DefaultTopK；服务侧自身还会按
//     <=0 归一到 DefaultTopK）；
//   - ScoreThreshold：过滤 Chunk.Score 低于阈值的条目（eino 语义是过滤不是排序）；
//   - DSLInfo：承载本仓 Filter（键→字符串值）；eino v0.9.24 的 retriever 无
//     WithFilters 选项，过滤条件走 DSLInfo 的 string 值。未知键/非 string 值
//     走 ValidateFilter/显式报错 fail-loud（不静默忽略，与 Local/Milvus 同口径）；
//   - Embedding：内层 KnowledgeService（Milvus/Local/Hybrid）自带向量化路径，
//     此选项不参与检索（保留签名兼容 compose 图传参）。
type EinoRetriever struct {
	svc KnowledgeService
}

var _ retriever.Retriever = (*EinoRetriever)(nil)

// NewEinoRetriever 包装 KnowledgeService（nil 时返回非 nil 适配器，调用期 fail-loud）。
func NewEinoRetriever(svc KnowledgeService) *EinoRetriever {
	return &EinoRetriever{svc: svc}
}

// Retrieve 实现 eino retriever.Retriever：Chunk → *schema.Document。
// 映射：ID/Content 透传；Metadata 逐键进 Document.MetaData（string 值）；
// Chunk.Score 经 WithScore 写入（eino 的 _score 槽，Score()/WithScoreThreshold 可读）。
func (r *EinoRetriever) Retrieve(ctx context.Context, query string, opts ...retriever.Option) ([]*schema.Document, error) {
	if r == nil || r.svc == nil {
		return nil, fmt.Errorf("rag: EinoRetriever 未装配 KnowledgeService")
	}
	o := retriever.GetCommonOptions(&retriever.Options{}, opts...)

	topK := DefaultTopK
	if o.TopK != nil {
		topK = *o.TopK
	}

	var filter Filter
	if len(o.DSLInfo) > 0 {
		filter = make(Filter, len(o.DSLInfo))
		for k, v := range o.DSLInfo {
			s, ok := v.(string)
			if !ok {
				return nil, fmt.Errorf("rag: DSLInfo 过滤值 %q 必须是 string（得到 %T）", k, v)
			}
			filter[k] = s
		}
		if err := ValidateFilter(filter); err != nil {
			return nil, err
		}
	}

	chunks, err := r.svc.Retrieve(ctx, query, topK, filter)
	if err != nil {
		return nil, err
	}

	docs := make([]*schema.Document, 0, len(chunks))
	for _, c := range chunks {
		if o.ScoreThreshold != nil && c.Score < *o.ScoreThreshold {
			continue
		}
		md := make(map[string]any, len(c.Metadata))
		for k, v := range c.Metadata {
			md[k] = v
		}
		doc := &schema.Document{ID: c.ID, Content: c.Content, MetaData: md}
		doc.WithScore(c.Score)
		docs = append(docs, doc)
	}
	return docs, nil
}
