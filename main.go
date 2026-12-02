package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

// ---------- OpenAI 兼容的线格式（DeepSeek 用的就是这套） ----------

type ToolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type Message struct {
	Role       string     `json:"role"`
	Content    string     `json:"content,omitempty"`
	ToolCalls  []ToolCall `json:"tool_calls,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
	Name       string     `json:"name,omitempty"`
}

type Usage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
}

type ChatRequest struct {
	Model         string         `json:"model"`
	Messages      []Message      `json:"messages"`
	Tools         []toolDef      `json:"tools,omitempty"`
	MaxTokens     int            `json:"max_tokens,omitempty"`
	Stream        bool           `json:"stream,omitempty"`
	StreamOptions *StreamOptions `json:"stream_options,omitempty"`
	Thinking      *Thinking      `json:"thinking,omitempty"`
}

// Thinking 控制思考模式；摘要这类短输出关掉它，避免推理 token 吃掉预算。
type Thinking struct {
	Type string `json:"type"`
}

// StreamOptions 让流式的最后一个 chunk 也带 usage。
type StreamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

type ChatResponse struct {
	Choices []struct {
		Message      Message `json:"message"`
		FinishReason string  `json:"finish_reason"`
	} `json:"choices"`
	Usage Usage `json:"usage"`
}

type Config struct {
	APIKey  string
	BaseURL string
	Model   string
}

type Agent struct {
	cfg              Config
	mock             bool
	stream           bool
	yes              bool
	compactAt        int
	compactMin       int
	compactKeep      int
	approve          func(string) bool
	log              *os.File
	usage            Usage
	turn             int
	stepSeq          int
	lastCompactSeq   int
	lastPromptTokens int
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func main() {
	mock := flag.Bool("mock", false, "用假模型跑通循环，不调用 API")
	stream := flag.Bool("stream", false, "使用流式输出（SSE）")
	yes := flag.Bool("yes", false, "自动批准 run_command（不询问）")
	repl := flag.Bool("repl", false, "多轮交互模式（内存历史，退出即丢失）")
	compactAt := flag.Int("compact-at", 2500, "prompt_tokens 超过该值时压缩上下文；0 表示关闭")
	compactMin := flag.Int("compact-min", 1200, "旧消息少于该字符数时跳过压缩（防止摘要比原文还长）")
	compactKeep := flag.Int("compact-keep", 4, "压缩时保留最近多少条消息（越小越容易触发）")
	task := flag.String("task", "读取 go.mod，告诉我 module 名和 go 版本，然后用一句话说明你用了哪些工具。", "交给 agent 的任务")
	maxSteps := flag.Int("max-steps", 8, "最多模型调用次数")
	flag.Parse()

	cfg := Config{
		APIKey:  os.Getenv("DEEPSEEK_API_KEY"),
		BaseURL: envOr("DEEPSEEK_BASE_URL", "https://api.deepseek.com"),
		Model:   envOr("DEEPSEEK_MODEL", "deepseek-flash"),
	}
	if !*mock && cfg.APIKey == "" {
		fmt.Fprintln(os.Stderr, "缺少 DEEPSEEK_API_KEY。先设置环境变量，或加 -mock 用假模型跑通循环。")
		os.Exit(1)
	}

	logFile, err := os.Create("session.jsonl")
	if err != nil {
		fmt.Fprintln(os.Stderr, "创建会话日志失败:", err)
		os.Exit(1)
	}
	defer logFile.Close()

	a := &Agent{
		cfg: cfg, mock: *mock, stream: *stream, yes: *yes,
		compactAt: *compactAt, compactMin: *compactMin, compactKeep: *compactKeep,
		approve: askApproval, log: logFile, lastCompactSeq: -1000,
	}
	if *repl {
		err = a.REPL(context.Background(), *maxSteps)
	} else {
		err = a.Run(context.Background(), *task, *maxSteps)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "\n[agent 失败]", err)
		os.Exit(1)
	}
	fmt.Printf("\n[总用量] prompt=%d completion=%d total=%d\n", a.usage.PromptTokens, a.usage.CompletionTokens, a.usage.TotalTokens)
}

func (a *Agent) initialMessages(task string) []Message {
	msgs := []Message{
		{Role: "system", Content: "你是一个最小可用的编码 Agent。需要事实时先调用工具；工具失败时自己修正；回答用中文，尽量简洁。读文件用 read_file（需要更多行就用 offset/limit 分页），搜索用 grep；除非用户明确要求执行命令，否则不要用 run_command 做文件探索或搜索。如果一次 read_file 没有返回完整范围，用返回的 next_offset 继续读，读完整段再回答，不要中途停下来询问。"},
	}
	if task != "" {
		msgs = append(msgs, Message{Role: "user", Content: task})
	}
	return msgs
}

// Run 跑一次性任务。
func (a *Agent) Run(ctx context.Context, task string, maxSteps int) error {
	_, err := a.runTurn(ctx, a.initialMessages(task), maxSteps)
	return err
}

// REPL 在进程内维持多轮历史；退出即丢失（持久化是后续步骤）。
func (a *Agent) REPL(ctx context.Context, maxSteps int) error {
	msgs := a.initialMessages("")
	fmt.Println("mini-agent REPL：直接输入任务（自然语言），exit / quit 退出")
	fmt.Println("启动参数请先退出，再在 PowerShell 里加，例如：go run . -repl -compact-at 800 -compact-keep 3")
	for {
		fmt.Print("\nyou> ")
		line, err := stdinReader.ReadString('\n')
		if err != nil {
			fmt.Println()
			return nil
		}
		line = strings.TrimSpace(line)
		line = strings.TrimPrefix(line, "\ufeff") // 管道输入可能带 BOM
		if line == "" {
			continue
		}
		if line == "exit" || line == "quit" {
			return nil
		}
		if strings.HasPrefix(line, "go run .") {
			fmt.Println("（这看起来是启动命令。REPL 里请输入任务描述；要调参数请先 exit，再在 PowerShell 里运行。）")
			continue
		}

		prefix := append([]Message(nil), msgs...)
		msgs = append(msgs, Message{Role: "user", Content: line})
		next, err := a.runTurn(ctx, msgs, maxSteps)
		if err != nil {
			fmt.Fprintf(os.Stderr, "\n[turn 失败] %v\n", err)
			msgs = prefix // 丢弃这一轮，避免留下没有结果的 tool_calls
			continue
		}
		msgs = next
	}
}

// runTurn 跑一轮：请求模型、执行工具、必要时压缩，返回更新后的历史。
func (a *Agent) runTurn(ctx context.Context, msgs []Message, maxSteps int) ([]Message, error) {
	a.turn++
	approve := a.approve
	if a.yes {
		approve = func(cmd string) bool {
			fmt.Printf("[approval] -yes：自动允许执行 %s\n", cmd)
			return true
		}
	}

	// 上一轮结束时上下文已经很大，就在本轮请求前先压缩。
	if a.compactAt > 0 && a.lastPromptTokens >= a.compactAt && a.canCompact() {
		compacted, err := a.compact(ctx, msgs, 0)
		if err != nil {
			fmt.Fprintf(os.Stderr, "[compaction 失败] %v\n", err)
		} else {
			msgs = compacted
			a.lastCompactSeq = a.stepSeq
			a.lastPromptTokens = 0
		}
	}

	for step := 1; step <= maxSteps; step++ {
		a.stepSeq++
		req := ChatRequest{Model: a.cfg.Model, Messages: msgs, Tools: toolDefs(), MaxTokens: 1024}
		fmt.Printf("\n── turn %d · step %d ──\n", a.turn, step)
		var resp *ChatResponse
		var err error
		if a.stream {
			resp, err = a.streamComplete(ctx, req)
		} else {
			resp, err = a.complete(ctx, req)
		}
		if err != nil {
			return msgs, fmt.Errorf("step %d 请求失败: %w", step, err)
		}
		if len(resp.Choices) == 0 {
			return msgs, fmt.Errorf("step %d 没有返回 choices", step)
		}
		fmt.Printf("[usage] prompt=%d completion=%d\n", resp.Usage.PromptTokens, resp.Usage.CompletionTokens)
		a.usage.PromptTokens += resp.Usage.PromptTokens
		a.usage.CompletionTokens += resp.Usage.CompletionTokens
		a.usage.TotalTokens += resp.Usage.TotalTokens
		a.lastPromptTokens = resp.Usage.PromptTokens

		msg := resp.Choices[0].Message
		msgs = append(msgs, msg)

		if len(msg.ToolCalls) == 0 {
			if !a.stream || a.mock {
				fmt.Println("\nassistant:", msg.Content)
			}
			a.writeLog(step, msg, nil, resp.Usage)
			return msgs, nil
		}

		var results []Message
		for _, tc := range msg.ToolCalls {
			fmt.Printf("→ tool: %s %s\n", tc.Function.Name, tc.Function.Arguments)
			out := runTool(ctx, tc.Function.Name, tc.Function.Arguments, approve)
			fmt.Printf("← %s\n", preview(out))
			results = append(results, Message{
				Role:       "tool",
				ToolCallID: tc.ID,
				Name:       tc.Function.Name,
				Content:    out,
			})
		}
		msgs = append(msgs, results...)
		a.writeLog(step, msg, results, resp.Usage)

		if a.compactAt > 0 && resp.Usage.PromptTokens >= a.compactAt && a.canCompact() {
			compacted, err := a.compact(ctx, msgs, step)
			if err != nil {
				fmt.Fprintf(os.Stderr, "[compaction 失败] %v\n", err)
			} else {
				msgs = compacted
				a.lastCompactSeq = a.stepSeq
				a.lastPromptTokens = 0
			}
		}
	}

	return msgs, errors.New("达到 max-steps 仍未结束：检查工具是否总是失败，或调大 -max-steps")
}

func (a *Agent) complete(ctx context.Context, req ChatRequest) (*ChatResponse, error) {
	if a.mock {
		return mockComplete(req), nil
	}

	body, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, a.cfg.BaseURL+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+a.cfg.APIKey)

	client := &http.Client{Timeout: 120 * time.Second}
	resp, err := client.Do(httpReq)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		hint := ""
		if resp.StatusCode == http.StatusUnauthorized {
			hint = "（检查 DEEPSEEK_API_KEY 是否正确）"
		}
		return nil, fmt.Errorf("HTTP %d %s%s", resp.StatusCode, string(raw), hint)
	}

	var out ChatResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	return &out, nil
}

// writeLog 模拟 DSH 的会话日志：每一步把 assistant 消息和工具结果追加成一行 JSON。
func (a *Agent) writeLog(step int, assistant Message, results []Message, usage Usage) {
	entry := map[string]any{
		"type":      "step",
		"turn":      a.turn,
		"step":      step,
		"assistant": assistant,
		"usage":     usage,
	}
	if len(results) > 0 {
		entry["tool_results"] = results
	}
	line, err := json.Marshal(entry)
	if err != nil {
		return
	}
	a.log.Write(append(line, '\n'))
	a.log.Sync()
}

func mockComplete(req ChatRequest) *ChatResponse {
	hasToolResult := false
	for _, m := range req.Messages {
		if m.Role == "tool" {
			hasToolResult = true
		}
	}

	var msg Message
	usage := Usage{PromptTokens: 320, CompletionTokens: 24, TotalTokens: 344}

	if !hasToolResult {
		var tc ToolCall
		tc.ID = "call_mock_1"
		tc.Type = "function"
		tc.Function.Name = "read_file"
		tc.Function.Arguments = `{"path":"go.mod"}`
		msg = Message{Role: "assistant", Content: "", ToolCalls: []ToolCall{tc}}
	} else {
		msg = Message{Role: "assistant", Content: "（mock）我只做了一件事：调用 read_file 读取 go.mod。真实模型会根据文件内容继续回答。"}
		usage = Usage{PromptTokens: 512, CompletionTokens: 42, TotalTokens: 554}
	}

	return &ChatResponse{
		Choices: []struct {
			Message      Message `json:"message"`
			FinishReason string  `json:"finish_reason"`
		}{{Message: msg, FinishReason: "stop"}},
		Usage: usage,
	}
}

func preview(s string) string {
	const n = 120
	s = string([]rune(s))
	if len([]rune(s)) <= n {
		return s
	}
	return string([]rune(s)[:n]) + "…"
}
