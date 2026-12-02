package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	serverName    = "modelscope-audio-mcp"
	serverVersion = "v1.0.0"

	defaultBaseURL = "https://api-inference.modelscope.cn"
	defaultModel   = "ACE-Step/acestep-v15-xl-sft"

	submitTimeout   = 120 * time.Second
	pollTimeout     = 60 * time.Second
	downloadTimeout = 180 * time.Second

	defaultPollInterval = 5   // 秒
	defaultMaxWait      = 900 // 秒:音频比图片慢,留足余量

	defaultDuration = 60
	minDuration     = 15
	maxDuration     = 120

	maxJSONBytes  = 1 << 20   // 1 MiB
	maxAudioBytes = 128 << 20 // 128 MiB

	// 异步任务式音频接口的协议头。这是接口本身的要求,与命名无关。
	headerAsyncMode = "X-ModelScope-Async-Mode"
	headerTaskType  = "X-ModelScope-Task-Type"
	taskTypeAudio   = "audio_generation"
)

// ---------- 配置:从环境变量读取(MCP 客户端 environment 字段注入) ----------

type config struct {
	apiKey  string
	baseURL string
	model   string
}

func configFromEnv() (config, error) {
	c := config{
		apiKey:  strings.TrimSpace(os.Getenv("MODELSCOPE_API_KEY")),
		baseURL: strings.TrimSpace(os.Getenv("MODELSCOPE_BASE_URL")),
		model:   strings.TrimSpace(os.Getenv("MODELSCOPE_AUDIO_MODEL")),
	}
	if c.apiKey == "" {
		return config{}, errors.New("MODELSCOPE_API_KEY is required (set it in the MCP client environment)")
	}
	if c.baseURL == "" {
		c.baseURL = defaultBaseURL
	}
	if c.model == "" {
		c.model = defaultModel
	}
	// 规范化:去掉末尾的 "/",以及误带的 "/v1"(请求路径里已含 /v1)
	c.baseURL = strings.TrimRight(c.baseURL, "/")
	c.baseURL = strings.TrimSuffix(c.baseURL, "/v1")
	c.baseURL = strings.TrimRight(c.baseURL, "/")
	return c, nil
}

// ---------- 参数辅助 ----------

func unmarshalArgs(req *mcp.CallToolRequest) (map[string]any, error) {
	if req.Params == nil || len(req.Params.Arguments) == 0 {
		return map[string]any{}, nil
	}
	var args map[string]any
	if err := json.Unmarshal(req.Params.Arguments, &args); err != nil {
		return nil, fmt.Errorf("invalid arguments: %v", err)
	}
	return args, nil
}

func argString(args map[string]any, name string, def string) (string, error) {
	v, ok := args[name]
	if !ok || v == nil {
		return def, nil
	}
	s, ok := v.(string)
	if !ok {
		return "", fmt.Errorf("argument %q must be a string", name)
	}
	s = strings.TrimSpace(s)
	if s == "" {
		return def, nil
	}
	return s, nil
}

func argRequiredString(args map[string]any, name string) (string, error) {
	s, err := argString(args, name, "")
	if err != nil {
		return "", err
	}
	if s == "" {
		return "", fmt.Errorf("missing required argument %q", name)
	}
	return s, nil
}

// argInt 返回可选整数参数,缺失时用 def,超出 [lo,hi] 报错。
func argInt(args map[string]any, name string, def, lo, hi int) (int, error) {
	v, ok := args[name]
	if !ok || v == nil {
		return def, nil
	}
	f, ok := v.(float64)
	if !ok {
		return 0, fmt.Errorf("argument %q must be an integer", name)
	}
	n := int(f)
	if float64(n) != f {
		return 0, fmt.Errorf("argument %q must be an integer", name)
	}
	if n < lo || n > hi {
		return 0, fmt.Errorf("argument %q must be between %d and %d", name, lo, hi)
	}
	return n, nil
}

// ---------- 结果构造(非类型化 handler,只发 TextContent) ----------

func okResult(parts ...string) *mcp.CallToolResult {
	content := make([]mcp.Content, 0, len(parts))
	for _, p := range parts {
		if strings.TrimSpace(p) == "" {
			continue
		}
		content = append(content, &mcp.TextContent{Text: p})
	}
	return &mcp.CallToolResult{Content: content}
}

func errResult(text string) *mcp.CallToolResult {
	return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: text}}}
}

// ---------- 音频生成客户端 ----------
//
// 该接口是异步任务式,三步走:
//  1. POST {baseURL}/v1/audios/generations (带异步模式头) -> task_id
//  2. GET  {baseURL}/v1/tasks/{task_id}    (带任务类型头) -> 轮询
//  3. 状态 SUCCEED 时,从 outputs.url 下载音频
//
// 注意:音频接口的产物结构与图片不同,不是 output_images 数组,
// 而是单个 outputs.url。

type audioClient struct {
	apiKey  string
	baseURL string
	http    *http.Client
}

type audioTask struct {
	TaskID     string `json:"task_id"`
	TaskStatus string `json:"task_status"`
	Outputs    struct {
		URL string `json:"url"`
	} `json:"outputs"`
	Errors  json.RawMessage `json:"errors"`
	Message string          `json:"message"`
}

// errorText 把接口返回的 errors 字段转成人能读的一行文本。
func (t *audioTask) errorText() string {
	if len(t.Errors) > 0 && string(t.Errors) != "null" {
		return trimBody(t.Errors)
	}
	if t.Message != "" {
		return trimBody([]byte(t.Message))
	}
	return "(no detail)"
}

// submitTask 提交异步音频生成任务,返回 task_id。
func (c *audioClient) submitTask(ctx context.Context, payload map[string]any) (string, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("marshal payload: %w", err)
	}

	ctx, cancel := context.WithTimeout(ctx, submitTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/v1/audios/generations", bytes.NewReader(raw))
	if err != nil {
		return "", fmt.Errorf("build submit request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.apiKey)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(headerAsyncMode, "true")

	resp, err := c.http.Do(req)
	if err != nil {
		return "", fmt.Errorf("submit task failed: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxJSONBytes))
	if err != nil {
		return "", fmt.Errorf("read submit response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("submit task returned %s: %s", resp.Status, trimBody(body))
	}

	var out struct {
		TaskID  string          `json:"task_id"`
		Status  string          `json:"status"`
		Errors  json.RawMessage `json:"errors"`
		Message string          `json:"message"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return "", fmt.Errorf("decode submit response: %w (%s)", err, trimBody(body))
	}
	if strings.EqualFold(out.Status, "FAILED") {
		if len(out.Errors) > 0 && string(out.Errors) != "null" {
			return "", fmt.Errorf("task rejected: %s", trimBody(out.Errors))
		}
		return "", fmt.Errorf("task rejected: %s", trimBody(body))
	}
	if out.TaskID == "" {
		return "", fmt.Errorf("submit response has no task_id: %s", trimBody(body))
	}
	return out.TaskID, nil
}

// waitTask 轮询任务直到成功/失败/超时。
func (c *audioClient) waitTask(ctx context.Context, taskID string, interval, maxWait int) (*audioTask, error) {
	deadline := time.Now().Add(time.Duration(maxWait) * time.Second)
	for {
		st, err := c.pollTask(ctx, taskID)
		if err != nil {
			return nil, err
		}
		switch strings.ToUpper(st.TaskStatus) {
		case "SUCCEED":
			return st, nil
		case "FAILED", "CANCELED", "CANCELLED", "UNKNOWN":
			return nil, fmt.Errorf("task %s ended with status %s: %s", taskID, st.TaskStatus, st.errorText())
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("task %s not finished within %ds (last status %s); re-run with a larger max_wait", taskID, maxWait, st.TaskStatus)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Duration(interval) * time.Second):
		}
	}
}

func (c *audioClient) pollTask(ctx context.Context, taskID string) (*audioTask, error) {
	ctx, cancel := context.WithTimeout(ctx, pollTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/v1/tasks/"+taskID, nil)
	if err != nil {
		return nil, fmt.Errorf("build poll request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.apiKey)
	req.Header.Set(headerTaskType, taskTypeAudio)

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("poll task failed: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxJSONBytes))
	if err != nil {
		return nil, fmt.Errorf("read poll response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("poll task returned %s: %s", resp.Status, trimBody(body))
	}

	var st audioTask
	if err := json.Unmarshal(body, &st); err != nil {
		return nil, fmt.Errorf("decode poll response: %w (%s)", err, trimBody(body))
	}
	return &st, nil
}

// audioExt 根据 Content-Type 与 URL 推断落盘扩展名,兜底 .mp3。
func audioExt(contentType, rawURL string) string {
	ct := strings.ToLower(contentType)
	switch {
	case strings.Contains(ct, "mpeg"), strings.Contains(ct, "mp3"):
		return ".mp3"
	case strings.Contains(ct, "wav"), strings.Contains(ct, "wave"):
		return ".wav"
	case strings.Contains(ct, "ogg"):
		return ".ogg"
	case strings.Contains(ct, "flac"):
		return ".flac"
	case strings.Contains(ct, "aac"):
		return ".aac"
	case strings.Contains(ct, "mp4"), strings.Contains(ct, "m4a"):
		return ".m4a"
	}
	// 回退:看 URL 后缀,再把已知后缀映射一次
	switch strings.ToLower(filepath.Ext(strings.SplitN(rawURL, "?", 2)[0])) {
	case ".mp3":
		return ".mp3"
	case ".wav":
		return ".wav"
	case ".ogg":
		return ".ogg"
	case ".flac":
		return ".flac"
	case ".m4a":
		return ".m4a"
	case ".aac":
		return ".aac"
	}
	return ".mp3"
}

// download 下载音频到 dir/name+扩展名,返回落盘路径。
func (c *audioClient) download(ctx context.Context, url, dir, name string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, downloadTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", fmt.Errorf("build download request: %w", err)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return "", fmt.Errorf("download audio failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("download returned %s", resp.Status)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxAudioBytes))
	if err != nil {
		return "", fmt.Errorf("read audio body: %w", err)
	}
	if len(data) == 0 {
		return "", errors.New("download returned an empty body")
	}

	ext := audioExt(resp.Header.Get("Content-Type"), url)
	path := filepath.Join(dir, name+ext)
	if err := os.WriteFile(path, data, 0o644); err != nil {
		return "", fmt.Errorf("write %s: %w", path, err)
	}
	return path, nil
}

func trimBody(b []byte) string {
	s := strings.TrimSpace(string(b))
	if len(s) > 300 {
		return s[:300] + "..."
	}
	return s
}

// ---------- 工具:modelscope_audio_generate ----------

func generateAudioHandler(c *audioClient, cfg config) mcp.ToolHandler {
	return func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		args, err := unmarshalArgs(req)
		if err != nil {
			return errResult(err.Error()), nil
		}

		prompt, err := argRequiredString(args, "prompt")
		if err != nil {
			return errResult(err.Error()), nil
		}
		lyrics, err := argString(args, "lyrics", "")
		if err != nil {
			return errResult(err.Error()), nil
		}
		filename, err := argString(args, "filename", "audio")
		if err != nil {
			return errResult(err.Error()), nil
		}
		model, err := argString(args, "model", cfg.model)
		if err != nil {
			return errResult(err.Error()), nil
		}
		saveDir, err := argString(args, "save_dir", "")
		if err != nil {
			return errResult(err.Error()), nil
		}
		duration, err := argInt(args, "duration", defaultDuration, minDuration, maxDuration)
		if err != nil {
			return errResult(err.Error()), nil
		}
		pollInterval, err := argInt(args, "poll_interval", defaultPollInterval, 1, 60)
		if err != nil {
			return errResult(err.Error()), nil
		}
		maxWait, err := argInt(args, "max_wait", defaultMaxWait, 5, 1800)
		if err != nil {
			return errResult(err.Error()), nil
		}

		payload := map[string]any{
			"model":    model,
			"prompt":   prompt,
			"duration": duration,
		}
		// 纯器乐/环境音可以不给歌词;给了才带这个字段。
		if lyrics != "" {
			payload["lyrics"] = lyrics
		}

		taskID, err := c.submitTask(ctx, payload)
		if err != nil {
			return errResult(err.Error()), nil
		}

		st, err := c.waitTask(ctx, taskID, pollInterval, maxWait)
		if err != nil {
			return errResult(err.Error()), nil
		}
		if strings.TrimSpace(st.Outputs.URL) == "" {
			return errResult(fmt.Sprintf("task %s succeeded but returned no audio url (%s)", taskID, st.errorText())), nil
		}

		dir := saveDir
		if dir == "" {
			wd, err := os.Getwd()
			if err != nil {
				wd = "."
			}
			dir = wd
		}
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return errResult(fmt.Sprintf("create save_dir %q: %v", dir, err)), nil
		}

		base := filepath.Base(filename)
		base = strings.TrimSuffix(base, filepath.Ext(base))
		if base == "" || base == "." {
			base = "audio"
		}

		saved, err := c.download(ctx, st.Outputs.URL, dir, base)
		if err != nil {
			return errResult(fmt.Sprintf("download audio failed: %v", err)), nil
		}

		return okResult(
			fmt.Sprintf("生成成功(model=%s, task=%s, duration=%ds):", model, taskID, duration),
			saved,
		), nil
	}
}

var generateAudioSchema = map[string]any{
	"type": "object",
	"properties": map[string]any{
		"prompt":   map[string]any{"type": "string", "description": "风格/编曲描述,例如:中文民谣,男声,木吉他弹唱,节奏舒缓 (required)"},
		"lyrics":   map[string]any{"type": "string", "description": "歌词,可用 [Verse]/[Chorus]/[Bridge]/[Outro] 分段;纯器乐可省略"},
		"duration": map[string]any{"type": "integer", "description": "音频时长(秒),15-120,默认 60"},
		"filename": map[string]any{"type": "string", "description": "输出文件名(不含扩展名),默认 audio"},
		"model":    map[string]any{"type": "string", "description": "模型 id;默认取环境变量 MODELSCOPE_AUDIO_MODEL"},
		"save_dir": map[string]any{"type": "string", "description": "落盘目录,默认当前工作目录"},
		"poll_interval": map[string]any{"type": "integer",
			"description": "轮询间隔(秒),默认 5"},
		"max_wait": map[string]any{"type": "integer",
			"description": "最长等待(秒),默认 900"},
	},
	"required": []string{"prompt"},
}

// ---------- 入口 ----------

func main() {
	transport := flag.String("transport", "stdio", "transport: stdio or http")
	httpAddr := flag.String("http-addr", ":8080", "HTTP listen address (http transport only)")
	flag.Parse()

	cfg, err := configFromEnv()
	if err != nil {
		log.Fatalf("config error: %v", err)
	}

	client := &audioClient{
		apiKey:  cfg.apiKey,
		baseURL: cfg.baseURL,
		http:    &http.Client{},
	}

	server := mcp.NewServer(&mcp.Implementation{Name: serverName, Version: serverVersion}, nil)
	server.AddTool(&mcp.Tool{
		Name: "modelscope_audio_generate",
		Description: "Generate audio (song or ambient) with a ModelScope audio model (async task + polling) and save it to disk. " +
			"Args: prompt (required), lyrics, duration (15-120, default 60), filename, model, save_dir, poll_interval, max_wait. " +
			"Returns the saved file path.",
		InputSchema: generateAudioSchema,
	}, generateAudioHandler(client, cfg))

	switch *transport {
	case "stdio":
		log.Println(serverName + " starting (stdio)")
		if err := server.Run(context.Background(), &mcp.StdioTransport{}); err != nil {
			log.Fatal(err)
		}
	case "http":
		handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, nil)
		log.Printf("%s starting (http) on %s", serverName, *httpAddr)
		if err := http.ListenAndServe(*httpAddr, handler); err != nil {
			log.Fatal(err)
		}
	default:
		log.Fatalf("unknown transport %q (must be stdio or http)", *transport)
	}
}
