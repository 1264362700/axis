package eval

import (
	"context"
	"strings"
	"time"

	agent2 "agent/agent"
)

// EvalCase 定义单个自动化回归评测用例。
type EvalCase struct {
	Name            string `json:"name"`
	Prompt          string `json:"prompt"`
	ExpectSubstring string `json:"expect_substring,omitempty"`
	ExpectError     bool   `json:"expect_error,omitempty"`
}

// EvalCaseResult 记录单个用例的执行结果与指标。
type EvalCaseResult struct {
	Name       string `json:"name"`
	Passed     bool   `json:"passed"`
	DurationMs int64  `json:"duration_ms"`
	Tokens     int64  `json:"tokens"`
	Output     string `json:"output,omitempty"`
	Error      string `json:"error,omitempty"`
	Reason     string `json:"reason,omitempty"`
}

// EvalReport 汇总一组评测用例的整体通过率与资源开销。
type EvalReport struct {
	Total        int              `json:"total"`
	Passed       int              `json:"passed"`
	PassRate     float64          `json:"pass_rate"`
	AvgLatencyMs int64            `json:"avg_latency_ms"`
	TotalTokens  int64            `json:"total_tokens"`
	Results      []EvalCaseResult `json:"results"`
}

// RunSuite 执行批量评测并生成汇总报告。
func RunSuite(ctx context.Context, cases []EvalCase, newAgent func(EvalCase) *agent2.Agent) EvalReport {
	report := EvalReport{
		Total:   len(cases),
		Results: make([]EvalCaseResult, 0, len(cases)),
	}
	var sumLatency int64

	for _, c := range cases {
		ag := newAgent(c)
		start := time.Now()
		out, err := ag.Run(ctx, c.Prompt)
		durMs := time.Since(start).Milliseconds()
		sumLatency += durMs

		snap := ag.GetMetrics()
		res := EvalCaseResult{
			Name:       c.Name,
			DurationMs: durMs,
			Tokens:     snap.TotalTokens,
			Output:     out,
		}
		report.TotalTokens += snap.TotalTokens

		if err != nil {
			res.Error = err.Error()
			if c.ExpectError {
				res.Passed = true
			} else {
				res.Reason = "unexpected error: " + err.Error()
			}
		} else if c.ExpectError {
			res.Reason = "expected error, got success"
		} else if c.ExpectSubstring != "" && !strings.Contains(out, c.ExpectSubstring) {
			res.Reason = "output missing expected substring: " + c.ExpectSubstring
		} else {
			res.Passed = true
		}

		if res.Passed {
			report.Passed++
		}
		report.Results = append(report.Results, res)
	}

	if report.Total > 0 {
		report.PassRate = float64(report.Passed) / float64(report.Total)
		report.AvgLatencyMs = sumLatency / int64(report.Total)
	}
	return report
}
