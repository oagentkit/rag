package rag

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/cloudwego/eino/components/retriever"
	"github.com/cloudwego/eino/components/tool"
)

type stubEmbedder struct {
	vecs [][]float32
	err  error
	got  []string
}

func (s *stubEmbedder) Embed(_ context.Context, texts []string) ([][]float32, error) {
	s.got = append([]string(nil), texts...)
	return s.vecs, s.err
}

func (s *stubEmbedder) Dim() int { return 3 }

type stubService struct {
	chunks   []Chunk
	err      error
	gotTopK  int
	gotQuery string
	gotFltr  Filter
}

func (s *stubService) Retrieve(_ context.Context, query string, topK int, filter Filter) ([]Chunk, error) {
	s.gotQuery, s.gotTopK, s.gotFltr = query, topK, filter
	return s.chunks, s.err
}

func (s *stubService) AsTool() tool.BaseTool { return nil }

func TestEinoEmbedder_ConvertsFloat32ToFloat64(t *testing.T) {
	stub := &stubEmbedder{vecs: [][]float32{{1.5, -2}, {3, 4, 5}}}
	e := NewEinoEmbedder(stub)
	got, err := e.EmbedStrings(context.Background(), []string{"a", "b"})
	if err != nil {
		t.Fatalf("EmbedStrings: %v", err)
	}
	if len(got) != 2 || len(got[0]) != 2 || len(got[1]) != 3 {
		t.Fatalf("形状不符：%v", got)
	}
	if got[0][0] != 1.5 || got[1][2] != 5 {
		t.Fatalf("数值转换不符：%v", got)
	}
	if len(stub.got) != 2 || stub.got[0] != "a" {
		t.Fatalf("文本未透传：%v", stub.got)
	}
}

func TestEinoEmbedder_Errors(t *testing.T) {
	if _, err := NewEinoEmbedder(nil).EmbedStrings(context.Background(), []string{"x"}); err == nil {
		t.Fatal("nil 内层应报错")
	}
	boom := errors.New("embed boom")
	if _, err := NewEinoEmbedder(&stubEmbedder{err: boom}).EmbedStrings(context.Background(), []string{"x"}); !errors.Is(err, boom) {
		t.Fatalf("应透传内层错误，得到 %v", err)
	}
}

func TestEinoRetriever_MapsChunksAndOptions(t *testing.T) {
	stub := &stubService{chunks: []Chunk{
		{ID: "c1", Content: "one", Score: 0.9, Metadata: map[string]string{"file": "a.md"}},
		{ID: "c2", Content: "two", Score: 0.2, Metadata: map[string]string{"file": "b.md"}},
	}}
	r := NewEinoRetriever(stub)
	docs, err := r.Retrieve(context.Background(), "q", retriever.WithTopK(3), retriever.WithDSLInfo(map[string]any{"file": "a.md"}))
	if err != nil {
		t.Fatalf("Retrieve: %v", err)
	}
	if stub.gotQuery != "q" || stub.gotTopK != 3 {
		t.Fatalf("query/topK 未透传：%q/%d", stub.gotQuery, stub.gotTopK)
	}
	if stub.gotFltr["file"] != "a.md" {
		t.Fatalf("DSLInfo→Filter 未透传：%v", stub.gotFltr)
	}
	if len(docs) != 2 || docs[0].ID != "c1" || docs[0].Content != "one" {
		t.Fatalf("Chunk→Document 映射不符：%+v", docs)
	}
	if docs[0].Score() != 0.9 || docs[1].Score() != 0.2 {
		t.Fatalf("Score 未写入 eino _score 槽：%v/%v", docs[0].Score(), docs[1].Score())
	}
	if docs[0].MetaData["file"] != "a.md" {
		t.Fatalf("Metadata 未进 MetaData：%v", docs[0].MetaData)
	}

	docs, err = r.Retrieve(context.Background(), "q", retriever.WithScoreThreshold(0.5))
	if err != nil {
		t.Fatalf("阈值检索: %v", err)
	}
	if len(docs) != 1 || docs[0].ID != "c1" {
		t.Fatalf("ScoreThreshold 应过滤低分条目：%+v", docs)
	}
}

func TestEinoRetriever_OptionValidation(t *testing.T) {
	r := NewEinoRetriever(&stubService{})
	if _, err := r.Retrieve(context.Background(), "q", retriever.WithDSLInfo(map[string]any{"file": 123})); err == nil {
		t.Fatal("DSLInfo 非 string 值应报错")
	}
	if _, err := r.Retrieve(context.Background(), "q", retriever.WithDSLInfo(map[string]any{"unknown": "x"})); err == nil {
		t.Fatal("未知过滤键应走 ValidateFilter 报错")
	}
	if _, err := NewEinoRetriever(nil).Retrieve(context.Background(), "q"); err == nil || !strings.Contains(err.Error(), "未装配") {
		t.Fatalf("nil service 应报未装配，得到 %v", err)
	}
	boom := errors.New("retrieve boom")
	_, err := NewEinoRetriever(&stubService{err: boom}).Retrieve(context.Background(), "q")
	if !errors.Is(err, boom) {
		t.Fatalf("应透传服务错误，得到 %v", err)
	}
}
