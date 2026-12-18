package main

import (
	"bufio"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	agent2 "agent/agent"
	"agent/internal/bootstrap"
	"agent/internal/eval"
)

func main() {
	fileFlag := flag.String("file", "", "JSONL 评测集路径（每行一个 EvalCase JSON）")
	timeoutSec := flag.Int("timeout", 120, "整体评测超时秒数")
	flag.Parse()

	var cases []eval.EvalCase
	if strings.TrimSpace(*fileFlag) != "" {
		f, err := os.Open(*fileFlag)
		if err != nil {
			fmt.Fprintf(os.Stderr, "打开评测集失败: %v\n", err)
			os.Exit(1)
		}
		defer f.Close()
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			line := strings.TrimSpace(sc.Text())
			if line == "" {
				continue
			}
			var c eval.EvalCase
			if err := json.Unmarshal([]byte(line), &c); err != nil {
				fmt.Fprintf(os.Stderr, "解析用例失败: %v\n", err)
				os.Exit(1)
			}
			cases = append(cases, c)
		}
	} else {
		cases = []eval.EvalCase{
			{Name: "smoke-ping", Prompt: "请只回复 OK", ExpectSubstring: "OK"},
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(*timeoutSec)*time.Second)
	defer cancel()

	report := eval.RunSuite(ctx, cases, func(_ eval.EvalCase) *agent2.Agent {
		ag, err := bootstrap.NewAgent(ctx, bootstrap.CLIOptions())
		if err != nil {
			return agent2.NewAgent()
		}
		return ag
	})

	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	_ = enc.Encode(report)
	if report.Passed < report.Total {
		os.Exit(1)
	}
}
