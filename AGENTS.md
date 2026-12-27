# AGENTS.md — oagentkit/rag

> 知识检索——向量化/混合召回/重排，向量后端可插拔
> module：`github.com/oagentkit/rag` · org：[oagentkit = Open Agent Kit](https://github.com/oagentkit)
> 矩阵分层：**tier 2**（集成层，依赖 tier0/tier1 + 重第三方地板）

## 本仓包含

```
`/`（module 根，包名 rag → import `github.com/oagentkit/rag`）：检索契约 + 本地索引（TF-IDF）
`/milvus`（包名 milvus → import `github.com/oagentkit/rag/milvus`）：Milvus 向量后端
`/wiki`（包名 wiki → import `github.com/oagentkit/rag/wiki`）：持久 wiki 写侧
`/wiki/fsstore`（包名 fsstore → import `github.com/oagentkit/rag/wiki/fsstore`）：文件系统参考实现
`/ontology`（包名 ontology → import `github.com/oagentkit/rag/ontology`）：实体/关系本体层的契约与判据（Schema/Triple/Validate/Store）
```

> **包为什么住在 module 根（不要再挪回子目录）**
>
> 矩阵的 import 路径规则是 **`github.com/{org}/{仓名}/{包名末段}`**，中间层目录由**仓**承担、
> 一律丢弃。唯一的例外是**包名末段 == 仓名**：此时包直接落在 module 根，路径不重复末段。
>
> 本仓正是这一例——包名 `rag` 恰好等于仓名 `rag`，所以 import 是 `github.com/oagentkit/rag`
> 而不是 `github.com/oagentkit/rag/rag`。Go 的惯例本就是包名不重复 import 路径末段。
>
> 改布局前先跑 `python3 matrix-tools/scripts/rewrite_imports.py --print-rules` 对权威映射表。

## 硬规则

### 分层与依赖

- 依赖严格自底向上，**禁止反向依赖**。本仓是 tier 2，只允许依赖 tier ≤ 2 的仓。
- 本仓依赖的矩阵内仓：`textx`、`guardx`。
- 改 module 路径必须同步：全部 import、go.mod、README 安装行。

### 错误处理

- 错误哨兵一律 Err 前缀 + stdlib 同型 errors（oekit/pkg/errors 与 stdlib 在 New/Is/As/Unwrap 上同型透传，`errors.Is` 跨包判定成立）；本 org 是纯库层、无 HTTP 业务面，**不使用 BizError**（那是 oekit 有 HTTP 出口宿主的错误载体）——需要结构化错误分类时用各包既有分类学（guardx/toolfail.Class、mcpkit ErrorKind），宿主侧 HTTP 层自行对接 oekit/pkg/errors BizError。
- 所有 error 禁止 `_` 忽略。

### 并发安全

- 禁止裸 `go func`：用 `github.com/oekit/concurrency/async` 的 GoSafe 系列（panic 被 recover）。
- 共享状态用 mutex / atomic 保护；包级全局可变状态用 `atomic.Pointer[T]`。

### API 设计

- 函数选项模式命名 `XxxOption`（禁止裸 `Option`，多包 co-import 会冲突）。
- 导出符号 PascalCase + godoc 注释；包文档放 `doc.go`。

### 日志

- **本仓不引入日志依赖。** tier0 加日志等于给所有下游抬地板；需要观测输出时返回 error 或交给调用方。

### 发版顺序

本仓的 `CHANGELOG.md` 由 `matrix-tools/scripts/gen_changelogs.py` 从 git 历史生成，
**不要手改**。发版顺序的**单一副本**见 org 规则仓
[CONTRIBUTING §发版](https://github.com/oagentkit/.github/blob/main/CONTRIBUTING.md#发版)：
**预写待发版段 → 提交 CHANGELOG.md → 在那个提交上打 annotated tag**。
tag 必须落在 CHANGELOG 提交**之后** —— 下游 `go get` 拿到的是 tag 快照，
快照里的 CHANGELOG.md 若缺自己那一段，发布说明就是残缺的。

⚠️ 无参重生成 CHANGELOG 会**吞掉待发版段**：生成器只按已存在的 tag 切段，
`--next-version` 是唯一能产出待发版段的开关。**预写之后、打 tag 之前，
不要跑无参重生成。**

打 tag 前自检依赖地板：内部 `require` 要钉在**打 tag 那一刻**各依赖仓的最新 tag
（`matrix-tools/scripts/verify_tag_floor.py`）。本仓已有 1 个 CHANGELOG-at-tag 欠账
（`rag@v0.8.1`）—— **反面例子，不是范例**。

## 仓特有纪律

- **单路召回失败不得降级为 `(nil, nil)`。** 混合召回中任一路 panic 或失败
  要作为该路失败参与裁决；全部路失败时**返回 panic 错误而非静默空结果**。
- 向量后端可插拔，新增后端不得改 `Embedder`/`KnowledgeService` 接口形状 —— 那会让所有后端同时 breaking。
- **向量 sdk 只许住在 `rag/milvus` 子包**（oagentkit/rag#156）：根包 import 任何
  符号都不许把 sdk 及其传递依赖拖进下游二进制。判据由 `make dep-guard`
  （`go list -deps` 依赖闭包）守着，把 sdk 拉回根包会当场红。向量后端与本地索引
  共用的身份键/切块/过滤契约在**根包**导出（`ChunkID`/`FileStored`/
  `TruncateUTF8`/`ChunkMarkdown`/`ValidateFilter`），子包 import 根包，方向不可反。
- **本体层只做契约与判据**：不做抽取（提示词留宿主）、不建图数据库（`Store` 是接口 + 内存参考实现，PG/Neo4j 由宿主接）、不引入 wiki 依赖（wiki = 叙事，ontology = 结构）。判据体（`Validate`）必须是**纯函数**（不碰 IO、不读全局状态、不改入参），取数面靠 `Store` 注入。
- 本体层的**实体名规范化不在包内**（大小写折叠/别名归一属领域资产，留在宿主）；**不假设实体登记完备**——未登记的节点跳过依赖类型的检查，其余判据照做。

## 明确不属于本仓的

| 能力 | 归属 |
|---|---|
| 文本/差异/会话/报告 | `github.com/oagentkit/textx` |
| 事件总线/流控/子进程/热插拔/钩子 | `github.com/oagentkit/runtime` |
| 脱敏/出口围栏/权限/沙箱解析/审计 | `github.com/oagentkit/guardx` |
| DB 队列与选主 | `github.com/oagentkit/queue` |
| 通用 errors/stringx/encoding/mathx | `github.com/oekit/pkg` |
| goroutine 池/单飞/重试/令牌桶 | `github.com/oekit/concurrency` |
