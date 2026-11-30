# FLS 接入 AI：MCP 最小方案

> 状态：已实现（2026-11-30）。一个端点、三个工具、一个环境变量。
> 不做 REST、不做 OpenAPI、不做 token 表、不加独立文档站。

## 用法

```bash
export FLS_AGENT_TOKEN=$(openssl rand -hex 32)   # 未设置则不启用 /mcp
./fls --port 8080 --data-dir ./data
```

```bash
# Claude Code
claude mcp add --transport http fls https://fls.example.com/mcp \
  --header "Authorization: Bearer $FLS_AGENT_TOKEN"
```

```json
// Cursor: ~/.cursor/mcp.json
{"mcpServers":{"fls":{"url":"https://fls.example.com/mcp",
  "headers":{"Authorization":"Bearer ${env:FLS_AGENT_TOKEN}"}}}}
```

## 三个工具

| 工具 | 参数 | 返回 |
|------|------|------|
| `list_files` | `query?`, `limit?` | `{files[], total}` |
| `upload_file` | `filename`, `content_text` 或 `content_base64` | `{file}` |
| `create_share` | `file_id` 或 `text`, `password?`, `expires_in_hours?`, `max_downloads?` | `{share: {url, download_url, ...}}` |

约定：

- 上传上限 8MB，超过时提示改用 TUS（`/api/upload/tus`），不重复造轮子。
- `expires_in_hours` 为 0 表示永久；不传密码就不加密。
- 返回绝对 URL：`FLS_PUBLIC_BASE_URL` 优先，否则用请求的 Host 拼。
- 错误走 `isError: true` 的文本内容，模型能看到原因并自己纠正。

## 代码落点

| 文件 | 作用 |
|------|------|
| `internal/mcp/server.go` | 工具定义、Bearer 校验、stateless Streamable HTTP |
| `internal/service/share.go` | `ShareService.Create`：密码哈希、file/text 分支（网页与 AI 共用） |
| `internal/service/file.go` | `List(search, limit, offset)` |
| `internal/tus/handler.go` | `StoreUpload(name, reader)`：落盘 + 写表，网页与 AI 共用 |
| `main.go` | 读 `FLS_AGENT_TOKEN`，挂 `/mcp`（限流，不挂 CSRF/session） |
| `internal/mcp/server_test.go` | 端到端（上传→分享→列表）+ 401 |

网页侧只改了 `CreateShare` 去调用 `ShareService.Create`，模板和其余 handler 未动。

## 维护规则

- **规则归 service，适配器只做三件事**：解码输入、调 service、编码输出。不写 SQL、不写业务规则。
- 新增分享选项：service 参数 + 表单 + 工具参数（后两处各 1–2 行）。
- 改规则、改表结构、改 URL：只动 service / helper，两个出口自动生效。
- 工具描述和代码同一个 PR 改：描述错了模型会持续用错。
- 两边各有一条冒烟：`internal/handler`（网页）+ `internal/mcp`（工具）。

## 安全

- token 只从环境变量读，不落库、不打日志；轮换 = 改 env + 重启。
- 无 token 或 token 错误 → 401 JSON + `WWW-Authenticate`。
- `/mcp` 走现有按 IP 限流，不暴露配置类操作。
- 上传文件名复用 `ValidatePath` 与 TUS 的落盘逻辑。

## 什么时候再扩展

| 触发 | 加什么 |
|------|--------|
| agent 需要删除/改名 | `delete_share` / `delete_file`（带 `confirm`） |
| 要接 ChatGPT 自定义 GPT / 非 MCP 框架 | 4 个 REST 端点 + OpenAPI（工具里同一批 service 调用） |
| 多个 agent 要不同权限 | token 表 + scope |
| 接 claude.ai / 托管 connector | OAuth 2.1 + RFC 9728 |

现在不做，直到真需要。

## 验证

```bash
go test ./...
curl -s -o /dev/null -w '%{http_code}\n' -X POST localhost:8080/mcp \
  -H 'Content-Type: application/json' \
  -d '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25"}}'
# 期望 401；带 Authorization: Bearer $FLS_AGENT_TOKEN 后期望返回 serverInfo
```

参考：[go-sdk protocol.md](https://github.com/modelcontextprotocol/go-sdk/blob/main/docs/protocol.md)
