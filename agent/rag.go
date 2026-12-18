// Package 级说明：本文件实现轻量级 RAG（检索增强生成）。
// 设计要点：
//  1. chunk 按段落 + 字节上限切分，避免把整篇文档塞进上下文。
//  2. EmbeddingService 接口解耦：默认走 OpenAI 兼容 /v1/embeddings，
//     拿不到向量时自动退化为 TF-IDF 余弦检索，保证离线可用。
//  3. 检索结果以 system 消息注入，保证模型能引用来源。
package agent

import (
	"agent/tool"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/charmbracelet/log"
)

// DocumentChunk 文档切分后的最小单元
type DocumentChunk struct {
	ID        string    `json:"id"`
	Source    string    `json:"source"` // 来源文件路径
	Text      string    `json:"text"`
	Embedding []float32 `json:"embedding,omitempty"`
	Index     int       `json:"index"` // 在源文件中的段落序号
}

// EmbeddingService 向量服务接口
type EmbeddingService interface {
	Embed(ctx context.Context, texts []string) ([][]float32, error)
}

// OpenAIEmbeddingService OpenAI 兼容的 embedding 服务（复用 Agent 的 BaseURL/APIKey）
type OpenAIEmbeddingService struct {
	BaseURL string
	APIKey  string
	Model   string
	Client  *http.Client
}

// NewOpenAIEmbeddingService 从环境变量构造 Embedding 服务。
// 支持 EMBEDDING_BASE_URL、EMBEDDING_API_KEY 与 EMBEDDING_MODEL（默认 text-embedding-3-small）；
// 当指定 EMBEDDING_BASE_URL 时，仅使用 EMBEDDING_API_KEY，不回退主模型 apiKey 以避免凭据泄露。
func NewOpenAIEmbeddingService(baseURL, apiKey string) *OpenAIEmbeddingService {
	embBaseURL := strings.TrimSpace(os.Getenv("EMBEDDING_BASE_URL"))
	embAPIKey := strings.TrimSpace(os.Getenv("EMBEDDING_API_KEY"))
	model := strings.TrimSpace(os.Getenv("EMBEDDING_MODEL"))
	if model == "" {
		model = "text-embedding-3-small"
	}

	resolvedBaseURL := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	resolvedAPIKey := apiKey
	if embBaseURL != "" {
		resolvedBaseURL = strings.TrimRight(embBaseURL, "/")
		resolvedAPIKey = embAPIKey
	} else if embAPIKey != "" {
		resolvedAPIKey = embAPIKey
	}

	return &OpenAIEmbeddingService{
		BaseURL: resolvedBaseURL,
		APIKey:  resolvedAPIKey,
		Model:   model,
		Client:  &http.Client{Timeout: 30 * time.Second},
	}
}

type embeddingRequest struct {
	Model string   `json:"model"`
	Input []string `json:"input"`
}

type embeddingResponse struct {
	Data []struct {
		Index     int       `json:"index"`
		Embedding []float32 `json:"embedding"`
	} `json:"data"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

func (s *OpenAIEmbeddingService) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	if len(texts) == 0 {
		return nil, nil
	}
	if s.Model == "" || s.BaseURL == "" {
		return nil, fmt.Errorf("embedding 服务未配置（EMBEDDING_MODEL/BASE_URL 为空）")
	}
	body, err := json.Marshal(embeddingRequest{Model: s.Model, Input: texts})
	if err != nil {
		return nil, fmt.Errorf("序列化 embedding 请求失败: %w", err)
	}
	url := buildOpenAIEndpoint(s.BaseURL, "/v1/embeddings")
	req, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("创建 embedding 请求失败: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if s.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+s.APIKey)
	}
	resp, err := s.Client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("embedding 请求失败: %w", err)
	}
	defer resp.Body.Close()
	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("读取 embedding 响应失败: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("embedding 服务返回 %d: %s", resp.StatusCode, truncate(string(respBody), 200))
	}
	var er embeddingResponse
	if err := json.Unmarshal(respBody, &er); err != nil {
		return nil, fmt.Errorf("解析 embedding 响应失败: %w", err)
	}
	if er.Error != nil && er.Error.Message != "" {
		return nil, fmt.Errorf("embedding 服务报错: %s", er.Error.Message)
	}
	out := make([][]float32, len(texts))
	for _, d := range er.Data {
		if d.Index >= 0 && d.Index < len(out) {
			out[d.Index] = d.Embedding
		}
	}
	for i, v := range out {
		if len(v) == 0 {
			return nil, fmt.Errorf("embedding 响应缺少第 %d 条向量", i)
		}
	}
	return out, nil
}

// RAGStore 文档知识库：切分 + 向量/TF-IDF 检索（并发读写安全）
type RAGStore struct {
	mu       sync.RWMutex
	Chunks   []DocumentChunk
	Embedder EmbeddingService // 可为 nil，退化为 TF-IDF
	UseTFIDF bool             // true 时强制 TF-IDF（离线调试用）
	// TF-IDF 索引（懒构建）
	tfidfIndex map[string]map[int]float64 // term -> chunkIdx -> tfidf
	idf        map[string]float64
	vocab      []string
}

// ChunkCount 线程安全地返回当前已加载的文档切片数量。
func (r *RAGStore) ChunkCount() int {
	if r == nil {
		return 0
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.Chunks)
}

const (
	ragChunkMaxBytes     = 800  // 单块上限（字节），中文约 266 字
	ragTopK              = 3    // 默认返回条数
	ragMinVectorScore    = 0.25 // 向量检索最低余弦相似度阈值
	ragMinTFIDFScore     = 0.0  // TF-IDF 最低得分阈值（严格大于 0）
)

// NewRAGStore 构造知识库。embedder 可传 nil。
func NewRAGStore(embedder EmbeddingService) *RAGStore {
	return &RAGStore{Embedder: embedder}
}

// LoadDirectory 递归读取目录下 .txt/.md 文件并建索引
func (r *RAGStore) LoadDirectory(ctx context.Context, dir string) (int, error) {
	info, err := os.Stat(dir)
	if err != nil {
		return 0, fmt.Errorf("知识库目录不存在: %s", dir)
	}
	if !info.IsDir() {
		return 0, fmt.Errorf("知识库路径不是目录: %s", dir)
	}
	var files []string
	err = filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		ext := strings.ToLower(filepath.Ext(path))
		if ext == ".txt" || ext == ".md" {
			files = append(files, path)
		}
		return nil
	})
	if err != nil {
		return 0, fmt.Errorf("遍历知识库目录失败: %w", err)
	}
	sort.Strings(files)

	r.mu.RLock()
	embedder := r.Embedder
	useTFIDF := r.UseTFIDF
	r.mu.RUnlock()

	tmp := &RAGStore{
		Embedder: embedder,
		UseTFIDF: useTFIDF,
	}
	added := 0
	for _, f := range files {
		text, err := os.ReadFile(f)
		if err != nil {
			log.Warn("读取知识文档失败，已跳过", "file", f, "err", err)
			continue
		}
		chunks := chunkText(string(text), f)
		tmp.Chunks = append(tmp.Chunks, chunks...)
		added += len(chunks)
	}

	// 尝试向量化（失败则退化 TF-IDF，不阻断启动）
	if embedder != nil && !useTFIDF && len(tmp.Chunks) > 0 {
		texts := make([]string, len(tmp.Chunks))
		for i, c := range tmp.Chunks {
			texts[i] = c.Text
		}
		vecs, err := embedder.Embed(ctx, texts)
		if err != nil {
			log.Warn("embedding 向量化失败，退化为 TF-IDF 检索", "err", err)
			tmp.buildTFIDF()
		} else {
			for i, v := range vecs {
				tmp.Chunks[i].Embedding = v
			}
			log.Info("知识库向量化完成", "chunks", len(tmp.Chunks))
		}
	} else {
		tmp.buildTFIDF()
	}

	r.mu.Lock()
	r.Chunks = tmp.Chunks
	r.tfidfIndex = tmp.tfidfIndex
	r.idf = tmp.idf
	r.vocab = tmp.vocab
	r.mu.Unlock()
	return added, nil
}

// chunkText 按自然段切分，超长段落再按字节上限硬切
func chunkText(content, source string) []DocumentChunk {
	paras := strings.Split(content, "\n\n")
	var chunks []DocumentChunk
	idx := 0
	for _, p := range paras {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		for len(p) > ragChunkMaxBytes {
			cut := ragChunkMaxBytes
			// 避免在 UTF-8 多字节中间切断
			for cut > 0 && p[cut]&0xC0 == 0x80 {
				cut--
			}
			chunks = append(chunks, DocumentChunk{
				ID:     fmt.Sprintf("%s#%d", source, idx),
				Source: source,
				Text:   strings.TrimSpace(p[:cut]),
				Index:  idx,
			})
			idx++
			p = strings.TrimSpace(p[cut:])
		}
		if p != "" {
			chunks = append(chunks, DocumentChunk{
				ID:     fmt.Sprintf("%s#%d", source, idx),
				Source: source,
				Text:   p,
				Index:  idx,
			})
			idx++
		}
	}
	return chunks
}

// tokenize 简单分词：英文小写单词 + 中文单字。足够轻量 RAG demo。
func tokenize(text string) []string {
	text = strings.ToLower(text)
	var tokens []string
	var cur []rune
	flush := func() {
		if len(cur) > 0 {
			tokens = append(tokens, string(cur))
			cur = nil
		}
	}
	for _, r := range text {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			cur = append(cur, r)
		case r >= 0x4E00 && r <= 0x9FFF: // CJK
			flush()
			tokens = append(tokens, string(r))
		default:
			flush()
		}
	}
	flush()
	return tokens
}

func (r *RAGStore) buildTFIDF() {
	if len(r.Chunks) == 0 {
		return
	}
	df := make(map[string]int)
	for _, c := range r.Chunks {
		seen := make(map[string]bool)
		for _, t := range tokenize(c.Text) {
			if !seen[t] {
				df[t]++
				seen[t] = true
			}
		}
	}
	n := float64(len(r.Chunks))
	r.idf = make(map[string]float64, len(df))
	r.tfidfIndex = make(map[string]map[int]float64)
	for term, freq := range df {
		r.idf[term] = math.Log((n+1)/(float64(freq)+1)) + 1
	}
	for i, c := range r.Chunks {
		tf := make(map[string]int)
		for _, t := range tokenize(c.Text) {
			tf[t]++
		}
		total := float64(len(tokenize(c.Text)))
		if total == 0 {
			continue
		}
		for term, cnt := range tf {
			if r.tfidfIndex[term] == nil {
				r.tfidfIndex[term] = make(map[int]float64)
			}
			r.tfidfIndex[term][i] = (float64(cnt) / total) * r.idf[term]
		}
	}
	log.Info("TF-IDF 索引构建完成", "chunks", len(r.Chunks), "vocab", len(r.idf))
}

func cosine(a, b []float32) float64 {
	if len(a) == 0 || len(a) != len(b) {
		return 0
	}
	var dot, na, nb float64
	for i := range a {
		dot += float64(a[i]) * float64(b[i])
		na += float64(a[i]) * float64(a[i])
		nb += float64(b[i]) * float64(b[i])
	}
	if na == 0 || nb == 0 {
		return 0
	}
	return dot / (math.Sqrt(na) * math.Sqrt(nb))
}

// Search 检索最相关 chunk。向量可用时走余弦，否则 TF-IDF。
func (r *RAGStore) Search(ctx context.Context, query string, topK int) ([]DocumentChunk, []float64, error) {
	r.mu.RLock()
	chunks := r.Chunks
	embedder := r.Embedder
	useTFIDF := r.UseTFIDF
	r.mu.RUnlock()

	if len(chunks) == 0 {
		return nil, nil, fmt.Errorf("知识库为空，请先 LoadDirectory")
	}
	if topK <= 0 {
		topK = ragTopK
	}
	hasVec := len(chunks[0].Embedding) > 0

	if hasVec && !useTFIDF && embedder != nil {
		vecs, err := embedder.Embed(ctx, []string{query})
		if err == nil && len(vecs) == 1 {
			qv := vecs[0]
			type scored struct {
				chunk DocumentChunk
				score float64
			}
			var all []scored
			for _, c := range chunks {
				sc := cosine(qv, c.Embedding)
				if sc >= ragMinVectorScore {
					all = append(all, scored{c, sc})
				}
			}
			sort.Slice(all, func(i, j int) bool { return all[i].score > all[j].score })
			n := topK
			if n > len(all) {
				n = len(all)
			}
			out := make([]DocumentChunk, n)
			scores := make([]float64, n)
			for i := 0; i < n; i++ {
				out[i] = all[i].chunk
				scores[i] = all[i].score
			}
			return out, scores, nil
		}
		log.Warn("查询向量化失败，退化为 TF-IDF 检索", "err", err)
	}

	// TF-IDF 退化路径（懒构建时升级写锁）
	r.mu.RLock()
	needBuild := r.tfidfIndex == nil
	r.mu.RUnlock()
	if needBuild {
		r.mu.Lock()
		if r.tfidfIndex == nil {
			r.buildTFIDF()
		}
		r.mu.Unlock()
	}

	qTokens := tokenize(query)
	scores := make(map[int]float64)
	r.mu.RLock()
	curChunks := r.Chunks
	for _, t := range qTokens {
		idf, ok := r.idf[t]
		if !ok {
			continue
		}
		_ = idf
		for idx, w := range r.tfidfIndex[t] {
			scores[idx] += w
		}
	}
	r.mu.RUnlock()

	type scored struct {
		chunk DocumentChunk
		score float64
	}
	var all []scored
	for idx, s := range scores {
		if s > ragMinTFIDFScore && idx >= 0 && idx < len(curChunks) {
			all = append(all, scored{curChunks[idx], s})
		}
	}
	sort.Slice(all, func(i, j int) bool { return all[i].score > all[j].score })
	n := topK
	if n > len(all) {
		n = len(all)
	}
	out := make([]DocumentChunk, n)
	outScores := make([]float64, n)
	for i := 0; i < n; i++ {
		out[i] = all[i].chunk
		outScores[i] = all[i].score
	}
	return out, outScores, nil
}

// RetrieveAndInject 检索并把结果以 system 消息形式注入最合适的位置。
// 返回注入的 chunk 数（0 表示未注入）。
func (a *Agent) RetrieveAndInject(ctx context.Context, query string) int {
	if a.RAGStore == nil || len(a.RAGStore.Chunks) == 0 {
		return 0
	}
	chunks, scores, err := a.RAGStore.Search(ctx, query, ragTopK)
	if err != nil {
		log.Warn("RAG 检索失败，已跳过", "err", err)
		return 0
	}
	if len(chunks) == 0 {
		return 0
	}
	var b strings.Builder
	b.WriteString("【本地知识库检索结果，请优先参考以下内容回答，并标注来源】\n")
	for i, c := range chunks {
		fmt.Fprintf(&b, "\n--- 来源 %d：%s（相关度 %.3f）---\n%s\n", i+1, c.Source, scores[i], c.Text)
	}
	ragMsg := Message{Role: "system", Message: b.String()}

	// 找插入点：system 之后、第一条 user 之前；已有 RAG 消息则替换
	insertAt := 1
	existing := -1
	for i, m := range a.Messages {
		if strings.HasPrefix(m.Message, "【本地知识库检索结果") {
			existing = i
			break
		}
		if m.Role == "user" {
			insertAt = i
			break
		}
		insertAt = i + 1
	}
	if existing >= 0 {
		a.Messages[existing] = ragMsg
	} else {
		a.Messages = append(a.Messages, Message{})
		copy(a.Messages[insertAt+1:], a.Messages[insertAt:])
		a.Messages[insertAt] = ragMsg
	}
	log.Info("RAG 检索完成", "chunks", len(chunks))
	for i, c := range chunks {
		log.Info("  RAG 命中", "rank", i+1, "source", c.Source, "score", scores[i])
	}
	return len(chunks)
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

// SearchKnowledgeTool 把本地 RAG 知识库封装为按需调用的工具，避免每轮无脑硬塞上下文。
type SearchKnowledgeTool struct {
	agent *Agent
}

var _ tool.Tool = (*SearchKnowledgeTool)(nil)

func (s *SearchKnowledgeTool) Definition() tool.ToolDefinition {
	return tool.ToolDefinition{
		Name:        "search_knowledge",
		Description: "检索本地知识库（knowledge 目录下的 .md/.txt 文档）。当用户问题涉及本地项目规范、文档资料或需要依据知识库作答时调用。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"query": map[string]any{
					"type":        "string",
					"description": "检索关键词或自然语言问题",
				},
				"top_k": map[string]any{
					"type":        "integer",
					"description": "返回最相关的片段数，默认 3，最大 8",
				},
			},
			"required": []string{"query"},
		},
	}
}

func (s *SearchKnowledgeTool) Execute(ctx context.Context, argument string) (string, error) {
	var args struct {
		Query string `json:"query"`
		TopK  int    `json:"top_k,omitempty"`
	}
	if err := json.Unmarshal([]byte(argument), &args); err != nil {
		return "", fmt.Errorf("参数解析失败: %w", err)
	}
	args.Query = strings.TrimSpace(args.Query)
	if args.Query == "" {
		return "", fmt.Errorf("query 不能为空")
	}
	if s.agent == nil || s.agent.RAGStore == nil || len(s.agent.RAGStore.Chunks) == 0 {
		return "当前未加载任何本地知识库文档。", nil
	}
	topK := args.TopK
	if topK <= 0 {
		topK = ragTopK
	}
	if topK > 8 {
		topK = 8
	}
	chunks, scores, err := s.agent.RAGStore.Search(ctx, args.Query, topK)
	if err != nil {
		return "", err
	}
	if len(chunks) == 0 {
		return "知识库中未检索到与该问题足够相关的片段。", nil
	}
	var b strings.Builder
	fmt.Fprintf(&b, "检索到 %d 条本地知识库片段（请标注来源）：\n", len(chunks))
	for i, c := range chunks {
		fmt.Fprintf(&b, "\n--- 来源 %d：%s（相关度 %.3f）---\n%s\n", i+1, c.Source, scores[i], c.Text)
	}
	return b.String(), nil
}
