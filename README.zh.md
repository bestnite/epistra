# Epistra

[English](README.md) | 简体中文

Epistra 是面向个人的自托管网页邮箱客户端，用一个本地账号管理多个邮箱。支持 Gmail、Outlook / Microsoft 365 和通用 IMAP/SMTP，后端是单个 Go 可执行文件并内嵌 Svelte 单页应用，数据保存在本地 SQLite（默认）或 PostgreSQL。

## 截图

| 统一收件箱 | 远程内容控制 |
| :---: | :---: |
| ![统一收件箱与阅读器](screenshots/inbox.png) | ![远程内容控制](screenshots/remote-content.png) |
| **撰写邮件** | **本地搜索** |
| ![撰写邮件](screenshots/compose.png) | ![本地搜索](screenshots/search.png) |
| **通知路由** | **连接与邮箱** |
| ![通知路由](screenshots/routing.png) | ![连接与邮箱](screenshots/connections.png) |

## 功能

- **多邮箱**：通过 OAuth 接入 Gmail 与 Microsoft Graph，也支持通用 IMAP/SMTP；统一收件箱配合单邮箱文件夹、筛选与会话聚合。
- **本地邮件索引**：除垃圾邮件和回收站外，所有文件夹都会保存完整邮件头，列表与会话聚合可直接读取本地索引；支持即时搜索邮件头，也可切换到服务商搜索远端与正文。
- **隐私优先的阅读器**：提供净化 HTML、简化 HTML 与纯文本视图；默认阻止远程内容，可按来源站点、发件人、域名和邮箱设置例外；对可疑链接给出提示，阅读回执默认关闭；退订支持经 DKIM 校验的 RFC 8058 一键退订、HTTPS 页面和预填的 mailto 草稿。
- **撰写与整理**：富文本与纯文本模式、回复/全部回复/转发、抄送与密送、附件、内嵌图片、签名、跨设备自动保存的服务端草稿，以及逐封报告结果的批量操作。发送具备幂等保护，结果不确定时不会自动重试。
- **后台同步**：默认每 5 分钟检查一次，可按邮箱覆盖间隔；可用时使用 IMAP IDLE 与服务商推送，失败时回退到轮询。添加邮箱时可选择是否下载历史邮件；新邮件正文与允许的图片可自动预取。
- **通知**：支持 ntfy、通用 Webhook 与 Web Push，可配置有序路由规则、消息预览、按目标限制披露级别、重试与投递记录。
- **内置 MCP**：在 `/mcp` 向 MCP 客户端提供邮件工具，使用带 `read`、`triage`、`compose`、`send` 权限范围的 Bearer 令牌。
- **单账号安全**：本地密码，可选 TOTP 与通行密钥；服务商凭据加密保存，主密钥与恢复凭据独立管理；所有配置项都在 Web 界面中维护。

## 快速开始

### Docker

使用 [compose.yaml](compose.yaml) 通过 Docker Compose 运行：

```bash
docker compose up -d
docker compose logs epistra
```

或直接运行已发布的镜像：

```bash
docker run -d --name epistra -p 8080:8080 -v epistra-data:/data docker.io/nite07/epistra:latest
docker logs epistra
```

首次启动会在日志中输出一次性初始化代码。打开 `http://localhost:8080`，输入代码并完成初始化向导。镜像以非 root 用户（UID 65532）运行，数据全部保存在 `/data`；上面的命名卷对该用户可写。使用该镜像时请把监听地址保持为 `0.0.0.0:8080`，确保映射端口可访问；正式部署请配置 HTTPS 公开地址。

### 从源码构建

需要 Go 1.27.5+、Node 22 与 pnpm 10。

```bash
pnpm --dir web install --frozen-lockfile
pnpm --dir web build
CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o epistra ./cmd/mail
./epistra -config-dir ./data/config -listen 127.0.0.1:8080
```

`-config-dir` 保存启动配置与主密钥（默认位于系统用户配置目录下的 `mail`）。`-listen` 仅设置未初始化实例的监听地址；初始化完成后使用已保存的监听配置。`-version` 输出构建版本。

### 初始化说明

- 初始化向导会配置本地账号、监听地址、公开基础 URL、数据目录、数据库引擎、主密钥与恢复凭据。默认使用 SQLite；PostgreSQL 需要 TLS（`verify-ca` 或 `verify-full`）及现有数据库。数据库引擎在初始化后不可更改。
- 公开基础 URL 必须使用 HTTPS（本地测试可用 `http://localhost`），用于 OAuth 回调与 Graph 变更通知。
- **Gmail / Outlook OAuth**：在设置的「连接与邮箱」中填写在服务商处创建的 OAuth 客户端 ID 和密钥，回调地址使用页面显示的 `/api/oauth/callback/gmail` 或 `/api/oauth/callback/outlook`。服务商侧的申请步骤与 Gmail 测试用户设置见 [OAuth 应用申请](OAUTH.zh.md)。Gmail 推送依赖 IMAP IDLE，需要先在 Google 账号中启用 IMAP；Graph 通知需要可用的 HTTPS 公开地址，否则会回退到轮询。
- **IMAP/SMTP**：分别配置收发服务器并测试连接；支持时选择已发送副本的保存策略。
- 所有配置均可在 Web 界面完成，不需要编辑配置文件或设置环境变量。

## 开发

```bash
./scripts/check.sh        # gofmt、Go 构建/vet/测试、前端检查/构建、OpenAPI 漂移
./scripts/test-pg.sh      # 用临时 podman 容器运行 PostgreSQL 存储测试
```

前端开发时，让 Go 服务监听 Vite 代理使用的端口（`8787`），再启动 Vite：

```bash
go run ./cmd/mail -config-dir ./tmp/dev-config -listen 127.0.0.1:8787
pnpm --dir web dev
```

产品范围与行为见 [DESIGN.md](DESIGN.md)，包边界与接口契约见 [ARCHITECTURE.md](ARCHITECTURE.md)，前端说明见 [web/README.md](web/README.md)。

## 仓库

源码与问题反馈：https://git.nite07.com/nite/epistra
