package builtin

import (
	"agent/tool"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// Search 联网搜索：关键词 → 搜索引擎结果页 → 提取前 N 条结果（标题/链接/摘要）。
type Search struct{}

type SearchArgs struct {
	Query string `json:"query"`
	Limit int    `json:"limit,omitempty"`
}

type searchResult struct {
	Title   string `json:"title"`
	URL     string `json:"url"`
	Snippet string `json:"snippet"`
}

func (s *Search) Execute(ctx context.Context, argument string) (string, error) {
	var args SearchArgs
	if err := json.Unmarshal([]byte(argument), &args); err != nil {
		return "", fmt.Errorf("参数解析失败: %w", err)
	}
	if strings.TrimSpace(args.Query) == "" {
		return "", fmt.Errorf("query 不能为空")
	}
	limit := args.Limit
	if limit <= 0 || limit > 10 {
		limit = 5
	}

	results, err := s.bingSearch(ctx, args.Query, limit)
	if err != nil || len(results) == 0 {
		// 必应失败则退化到百度
		results, err = s.baiduSearch(ctx, args.Query, limit)
		if err != nil || len(results) == 0 {
			if err != nil {
				return "", fmt.Errorf("搜索失败: %v", err)
			}
			return "未搜索到相关结果", nil
		}
	}

	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("搜索关键词：%s（共 %d 条结果）：\n\n", args.Query, len(results)))
	for i, r := range results {
		sb.WriteString(fmt.Sprintf("%d. %s\n   链接：%s\n   摘要：%s\n\n", i+1, r.Title, r.URL, r.Snippet))
	}
	return sb.String(), nil
}

func (s *Search) Definition() tool.ToolDefinition {
	return tool.ToolDefinition{
		Name:        "search",
		Description: "联网搜索：输入关键词，返回搜索引擎前 N 条结果（标题/链接/摘要），用于查资料、对比方案、收集事实依据。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"query": map[string]any{
					"type":        "string",
					"description": "搜索关键词，如 'Go 语言 context 超时控制'",
				},
				"limit": map[string]any{
					"type":        "integer",
					"description": "返回结果条数，默认 5，最大 10",
				},
			},
			"required": []string{"query"},
		},
	}
}

// bingSearch 抓必应搜索结果。
func (s *Search) bingSearch(ctx context.Context, query string, limit int) ([]searchResult, error) {
	u := "https://cn.bing.com/search?q=" + url.QueryEscape(query) + "&count=" + fmt.Sprintf("%d", limit)
	return s.fetchSearchResults(ctx, u, `b_algo`, limit)
}

// baiduSearch 抓百度搜索结果。
func (s *Search) baiduSearch(ctx context.Context, query string, limit int) ([]searchResult, error) {
	u := "https://www.baidu.com/s?wd=" + url.QueryEscape(query) + "&rn=" + fmt.Sprintf("%d", limit)
	return s.fetchSearchResults(ctx, u, `result`, limit)
}

func (s *Search) fetchSearchResults(ctx context.Context, searchURL, resultClass string, limit int) ([]searchResult, error) {
	client := &http.Client{Timeout: 15 * time.Second}
	req, err := http.NewRequestWithContext(ctx, "GET", searchURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0 Safari/537.36")
	req.Header.Set("Accept-Language", "zh-CN,zh;q=0.9")

	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, resp.Status)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	html := string(body)

	// 提取每个结果块
	blockRe := regexp.MustCompile(`(?s)<li[^>]*class="[^"]*` + resultClass + `[^"]*"[^>]*>.*?</li>`)
	blocks := blockRe.FindAllString(html, -1)
	if len(blocks) == 0 {
		// 百度用 div 而不是 li
		blockRe = regexp.MustCompile(`(?s)<div[^>]*class="[^"]*result[^"]*"[^>]*>.*?</div>`)
		blocks = blockRe.FindAllString(html, -1)
	}

	var results []searchResult
	titleRe := regexp.MustCompile(`(?s)<h2[^>]*>.*?<a[^>]*href="([^"]+)"[^>]*>(.*?)</a>.*?</h2>`)
	snippetRe := regexp.MustCompile(`(?s)<p[^>]*>(.*?)</p>`)
	cleanRe := regexp.MustCompile(`(?s)<[^>]+>`)

	for _, block := range blocks {
		if len(results) >= limit {
			break
		}
		m := titleRe.FindStringSubmatch(block)
		if len(m) < 3 {
			continue
		}
		rawURL := m[1]
		rawTitle := m[2]

		// 解码必应的重定向链接（u=a1...&R=...）
		realURL := decodeBingURL(rawURL)
		if realURL == "" {
			realURL = rawURL
		}

		title := cleanRe.ReplaceAllString(rawTitle, "")
		title = strings.TrimSpace(title)

		snippet := cleanRe.ReplaceAllString(snippetRe.FindString(block), "")
		snippet = strings.TrimSpace(snippet)
		if len(snippet) > 200 {
			snippet = snippet[:200] + "..."
		}

		if title != "" && realURL != "" {
			results = append(results, searchResult{Title: title, URL: realURL, Snippet: snippet})
		}
	}
	return results, nil
}

// decodeBingURL 尝试把必应的 ck/a 跳转链接还原为真实 URL。
func decodeBingURL(raw string) string {
	if !strings.Contains(raw, "bing.com/aclick") && !strings.Contains(raw, "c.bing.com") {
		return raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	q := u.Query()
	if v := q.Get("u"); v != "" {
		return v
	}
	if v := q.Get("u1"); v != "" {
		return v
	}
	return raw
}
