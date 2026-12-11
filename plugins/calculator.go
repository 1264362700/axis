package plugins

import (
	"agent/tool"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
	"unicode"
)

const (
	ADD      = "add"
	SUBTRACT = "subtract"
	MULTIPLY = "multiply"
	DIVIDE   = "divide"
)

type Calculator struct{}

type CalculatorArgs struct {
	Expression string  `json:"expression,omitempty"`
	A          float64 `json:"a,omitempty"`
	B          float64 `json:"b,omitempty"`
	Operation  string  `json:"operation,omitempty"`
}

func (c *Calculator) Execute(ctx context.Context, arguments string) (string, error) {
	var args CalculatorArgs
	if err := json.Unmarshal([]byte(arguments), &args); err != nil {
		return "", fmt.Errorf("json 反序列化失败: %w", err)
	}
	if strings.TrimSpace(args.Expression) != "" {
		val, err := evalExpr(args.Expression)
		if err != nil {
			return "", err
		}
		return strconv.FormatFloat(val, 'g', 12, 64), nil
	}

	var result float64
	switch args.Operation {
	case ADD:
		result = args.A + args.B
	case SUBTRACT:
		result = args.A - args.B
	case MULTIPLY:
		result = args.A * args.B
	case DIVIDE:
		if args.B == 0 {
			return "", fmt.Errorf("除数不得为 0")
		}
		result = args.A / args.B
	default:
		return "", fmt.Errorf("请提供 expression 表达式，或合法的 operation (add/subtract/multiply/divide)")
	}
	return fmt.Sprintf("%v", result), nil
}

func (c *Calculator) Definition() tool.ToolDefinition {
	return tool.ToolDefinition{
		Name:        "Calculator",
		Description: "数学计算器。支持直接传入复合表达式 expression（如 '(12.5 + 3.5) * 2 / 4 - 1^2'），也兼容双数运算 a/b/operation。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"expression": map[string]any{
					"type":        "string",
					"description": "数学表达式，支持 + - * / % ^ 与括号，如 '(100 + 25) * 0.8'",
				},
				"a": map[string]any{
					"type":        "number",
					"description": "兼容字段：第一个数字",
				},
				"b": map[string]any{
					"type":        "number",
					"description": "兼容字段：第二个数字",
				},
				"operation": map[string]any{
					"type": "string",
					"enum": []string{"add", "subtract", "multiply", "divide"},
				},
			},
		},
	}
}

type exprParser struct {
	s   string
	pos int
}

func evalExpr(expr string) (float64, error) {
	p := &exprParser{s: expr}
	val, err := p.parseAddSub()
	if err != nil {
		return 0, err
	}
	p.skipSpaces()
	if p.pos < len(p.s) {
		return 0, fmt.Errorf("表达式存在多余字符: %q", p.s[p.pos:])
	}
	return val, nil
}

func (p *exprParser) skipSpaces() {
	for p.pos < len(p.s) && unicode.IsSpace(rune(p.s[p.pos])) {
		p.pos++
	}
}

func (p *exprParser) parseAddSub() (float64, error) {
	left, err := p.parseMulDiv()
	if err != nil {
		return 0, err
	}
	for {
		p.skipSpaces()
		if p.pos >= len(p.s) {
			break
		}
		op := p.s[p.pos]
		if op != '+' && op != '-' {
			break
		}
		p.pos++
		right, err := p.parseMulDiv()
		if err != nil {
			return 0, err
		}
		if op == '+' {
			left += right
		} else {
			left -= right
		}
	}
	return left, nil
}

func (p *exprParser) parseMulDiv() (float64, error) {
	left, err := p.parsePow()
	if err != nil {
		return 0, err
	}
	for {
		p.skipSpaces()
		if p.pos >= len(p.s) {
			break
		}
		op := p.s[p.pos]
		if op != '*' && op != '/' && op != '%' {
			break
		}
		p.pos++
		right, err := p.parsePow()
		if err != nil {
			return 0, err
		}
		switch op {
		case '*':
			left *= right
		case '/':
			if right == 0 {
				return 0, fmt.Errorf("除数不得为 0")
			}
			left /= right
		case '%':
			if right == 0 {
				return 0, fmt.Errorf("取模除数不得为 0")
			}
			left = math.Mod(left, right)
		}
	}
	return left, nil
}

func (p *exprParser) parsePow() (float64, error) {
	base, err := p.parseUnary()
	if err != nil {
		return 0, err
	}
	p.skipSpaces()
	if p.pos < len(p.s) && p.s[p.pos] == '^' {
		p.pos++
		exp, err := p.parsePow()
		if err != nil {
			return 0, err
		}
		return math.Pow(base, exp), nil
	}
	return base, nil
}

func (p *exprParser) parseUnary() (float64, error) {
	p.skipSpaces()
	if p.pos < len(p.s) {
		if p.s[p.pos] == '+' {
			p.pos++
			return p.parseUnary()
		}
		if p.s[p.pos] == '-' {
			p.pos++
			v, err := p.parseUnary()
			return -v, err
		}
	}
	return p.parsePrimary()
}

func (p *exprParser) parsePrimary() (float64, error) {
	p.skipSpaces()
	if p.pos >= len(p.s) {
		return 0, fmt.Errorf("表达式意外结束")
	}
	if p.s[p.pos] == '(' {
		p.pos++
		v, err := p.parseAddSub()
		if err != nil {
			return 0, err
		}
		p.skipSpaces()
		if p.pos >= len(p.s) || p.s[p.pos] != ')' {
			return 0, fmt.Errorf("缺少右括号 ')'")
		}
		p.pos++
		return v, nil
	}

	start := p.pos
	hasDot := false
	for p.pos < len(p.s) {
		ch := p.s[p.pos]
		if ch >= '0' && ch <= '9' {
			p.pos++
		} else if ch == '.' && !hasDot {
			hasDot = true
			p.pos++
		} else {
			break
		}
	}
	if start == p.pos {
		return 0, fmt.Errorf("无法解析表达式字符: %q", p.s[p.pos:])
	}
	return strconv.ParseFloat(p.s[start:p.pos], 64)
}
