# modelscope-audio-mcp

基于官方 [modelcontextprotocol/go-sdk](https://github.com/modelcontextprotocol/go-sdk) 的 [ModelScope](https://www.modelscope.cn) 音频生成 MCP 服务,提供一个工具:

| 工具 | 说明 |
|---|---|
| `modelscope_audio_generate` | 用音频模型生成歌曲或音乐:提交异步任务 → 轮询 → 下载音频到本地,返回文件路径 |

参数:

| 参数 | 必填 | 默认 | 说明 |
|---|---|---|---|
| `prompt` | 是 | - | 风格/编曲描述,如「中文民谣,男声,木吉他弹唱」 |
| `lyrics` | 否 | 空 | 歌词,可用 `[Verse]` / `[Chorus]` / `[Bridge]` / `[Outro]` 分段;纯器乐可省略 |
| `duration` | 否 | `60` | 时长(秒),范围 15–120 |
| `filename` | 否 | `audio` | 文件名(不含扩展名) |
| `model` | 否 | 环境变量 `MODELSCOPE_AUDIO_MODEL` | 本次调用用的模型 ID,可覆盖配置 |
| `save_dir` | 否 | 进程当前目录 | 保存目录 |
| `poll_interval` | 否 | `5` | 轮询间隔(秒) |
| `max_wait` | 否 | `900` | 最长等待(秒) |

生成成功返回落盘路径,例如:

```
生成成功(model=ACE-Step/acestep-v15-xl-sft, task=xxx, duration=60s):
E:\work\audio.mp3
```

音频只落盘、不内联返回;需要试听时让模型 `read` 该路径即可。

## 构建

```bash
go build -o modelscope-audio-mcp.exe .
```

依赖:Go 1.25+,官方 go-sdk v1.7.0。编译后 `go vet ./...` 应无本项目代码告警。

## 环境变量

| 变量 | 必填 | 默认值 | 说明 |
|---|---|---|---|
| `MODELSCOPE_API_KEY` | 是 | - | ModelScope API Key(`ms-` 开头) |
| `MODELSCOPE_BASE_URL` | 否 | `https://api-inference.modelscope.cn` | API 基地址(填到域名即可,末尾 `/` 或误带的 `/v1` 会自动去掉) |
| `MODELSCOPE_AUDIO_MODEL` | 否 | `ACE-Step/acestep-v15-xl-sft` | 模型 ID |

缺失 `MODELSCOPE_API_KEY` 时服务启动即报错退出。`MODELSCOPE_AUDIO_MODEL` 不填时用内置默认模型。

## 调用流程

ModelScope 音频生成是**异步任务式**接口,三步走:

```
① POST {MODELSCOPE_BASE_URL}/v1/audios/generations
     header: Authorization: Bearer <key>
             Content-Type: application/json
             X-ModelScope-Async-Mode: true          ← 声明异步模式,立即返回 task_id
     body:   {"model": "...", "prompt": "...", "lyrics": "...", "duration": 60}
     → {"request_id": "...", "status": "PENDING", "task_id": "..."}

② GET  {MODELSCOPE_BASE_URL}/v1/tasks/{task_id}
     header: Authorization: Bearer <key>
             X-ModelScope-Task-Type: audio_generation   ← 声明查的是音频生成类任务
     → {"task_status": "SUCCEED", "outputs": {"url": "https://...mp3"}}

③ 下载 outputs.url 到本地,按 Content-Type 决定扩展名(兜底 .mp3)
```

轮询间隔默认 5s,总等待默认 900s;状态出现 `FAILED` / `CANCELED` 立即报错,其余状态持续轮询到超时。

> 注意与生图接口的差异:音频结果的产物是**单个 `outputs.url`**,不是 `output_images` 数组,所以下载逻辑是单文件而不是循环。

## MCP 客户端接入

### opencode

在 opencode 配置(`opencode.jsonc`,全局或项目级)的 `mcp.servers` 段添加:

```json
{
  "$schema": "https://opencode.ai/config.json",
  "mcp": {
    "servers": {
      "modelscope-audio": {
        "type": "local",
        "disabled": false,
        "command": ["E:/mcp/modelscope-audio-mcp.exe"],
        "environment": {
          "MODELSCOPE_API_KEY": "ms-xxxx",
          "MODELSCOPE_AUDIO_MODEL": "ACE-Step/acestep-v15-xl-sft"
        }
      }
    }
  }
}
```

地址有内置默认值,不需要配;要指向别处再加 `MODELSCOPE_BASE_URL`。保存后重启 opencode 生效。

### Claude Code

项目级配置放根目录 `.mcp.json`(随仓库共享);用户级配置放 `~/.claude.json` 的 `mcpServers` 键下。`command` 是**字符串**(非数组),`env` 支持 `${VAR}` 展开(从 shell 环境取):

```json
{
  "mcpServers": {
    "modelscope-audio": {
      "type": "stdio",
      "command": "E:/mcp/modelscope-audio-mcp.exe",
      "args": [],
      "env": {
        "MODELSCOPE_API_KEY": "ms-xxxx",
        "MODELSCOPE_AUDIO_MODEL": "ACE-Step/acestep-v15-xl-sft"
      }
    }
  }
}
```

也可以用 CLI 添加:`claude mcp add modelscope-audio -- E:/code/test/go/mcp/modelscope-audio-mcp/modelscope-audio-mcp.exe`,之后 `claude mcp get modelscope-audio` 查看。修改后重启 Claude Code 生效。

### OpenAI Codex CLI

配置在 `~/.codex/config.toml`,`[mcp_servers.<名字>]` 段,`command` 为字符串,环境变量用 `env` 表:

```toml
[mcp_servers.modelscope-audio]
command = "E:/mcp/modelscope-audio-mcp.exe"
args = []
env = { MODELSCOPE_API_KEY = "ms-xxxx", MODELSCOPE_AUDIO_MODEL = "ACE-Step/acestep-v15-xl-sft" }
```

也可以用 CLI 添加:`codex mcp add modelscope-audio -- E:/code/test/go/mcp/modelscope-audio-mcp/modelscope-audio-mcp.exe`(加 `--scope project` 则写入项目级配置)。修改后重启 Codex 生效。

> 三个客户端差异速记:opencode 用 `command` 数组 + `environment`;Claude Code 用 `command` 字符串 + `env`;Codex 用 TOML 段 + `env` 表。都通过 stdio 拉起本进程,环境变量注入 key 与模型 ID。

## 验证

```powershell
.\modelscope-audio-mcp.exe -transport http -http-addr :18099
```

另开一个终端跑:

```python
import requests
base = "http://127.0.0.1:18099/"
h = {"Accept": "application/json, text/event-stream", "Content-Type": "application/json"}

r = requests.post(base, headers=h, json={"jsonrpc":"2.0","id":1,"method":"initialize",
    "params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"probe","version":"1"}}})
print("initialize:", r.text[:200])
h["Mcp-Session-Id"] = r.headers["Mcp-Session-Id"]

requests.post(base, headers=h, json={"jsonrpc":"2.0","method":"notifications/initialized"})
r = requests.post(base, headers=h, json={"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}})
print("tools:", r.text[:400])
```

预期:`initialize` 返回 `serverInfo: {name: modelscope-audio-mcp, version: v1.0.0}`;`tools/list` 返回 `modelscope_audio_generate` 及其 8 个参数(`required: ["prompt"]`)。

注意 http 传输的响应是 SSE(`event: message` + `data: {...}`),按行解析 `data:` 后的 JSON 即可。

## 传输

支持 **stdio**(默认,三个客户端都用这种)和 **http**:

```bash
modelscope-audio-mcp.exe                                      # stdio
modelscope-audio-mcp.exe -transport http -http-addr :8080     # http (StreamableHTTP)
```

## 实现说明

- 非类型化 handler(`server.AddTool` + `mcp.ToolHandler`),结果只发 `TextContent`,不发 `structuredContent`(opencode 客户端要求 record,字符串会导致校验失败)
- 错误统一转 `IsError: true` result,LLM 可直接看到错误信息
- 分阶段超时:提交 120s / 单次轮询 60s / 下载 180s;任务总等待由 `max_wait` 控制
- 歌词可选:不传 `lyrics` 时不下发该字段,用于纯器乐/环境音
- 同一时长下,歌词字数过多会被模型压缩甚至截断;经验值约 **每秒 1.5–2 个字**(60s 配 90–120 字)

## 已知限制

- 该接口按 `duration` 精确出固定长度音频,内容排不满时填充伴奏,排不下时压缩语速甚至截断,不会自动延长
- 模型对「男声/女声」这类音色属性的控制不稳定,只能靠 prompt 影响,不能保证
- 长英文标识词、专有名词在**歌词**里更容易被唱错,必要时改成近似发音的写法
