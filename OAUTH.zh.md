# OAuth 应用申请

[English](OAUTH.md) | 简体中文

Epistra 的 Gmail 和 Outlook 各需要一个 OAuth 应用。两者都在服务商控制台中注册为 Web 应用，拿到的客户端 ID 和密钥只需在 **设置 → 连接与邮箱** 的 **OAuth 应用注册** 中填写一次。同一个客户端可供该服务商的所有邮箱使用。

## 回调地址

Epistra 根据公开基础 URL 生成回调地址，并显示在设置中：

| 服务商 | 回调地址 |
| :--- | :--- |
| Gmail | `<公开基础 URL>/api/oauth/callback/gmail` |
| Outlook | `<公开基础 URL>/api/oauth/callback/outlook` |

以设置页面显示的地址为准，不要手拼。服务商登记的回调地址必须与它完全一致，包括协议和路径。之后修改公开基础 URL 时，还要同步更新服务商处的登记。

## Gmail

Epistra 申请的权限范围：

| 权限范围 | 用途 |
| :--- | :--- |
| `openid`、`email` | 登录身份和邮箱地址 |
| `https://www.googleapis.com/auth/gmail.modify` | 通过 Gmail API 读取和修改邮件 |
| `https://mail.google.com/` | 供 IMAP 使用，维持 IDLE 实时推送 |

1. 打开 [Google Cloud 控制台](https://console.cloud.google.com/)，选择或新建一个项目。
2. 启用 Gmail API：**APIs & Services → Library → Gmail API → Enable**。
3. 在 **Google Auth Platform** 中配置 OAuth 应用（项目里首次创建应用时，先完成 **Get started** 表单）：
   - **Branding**：填写应用名称、用户支持邮箱和开发者联系邮箱。
   - **Audience**：用户类型选 **External**，发布状态为 **Testing**。
   - **Data Access**：点击 **Add or remove scopes**，添加上面列出的权限范围。如果列表里找不到，先启用 Gmail API，或用 **Manually add scopes** 手动添加。
   - **Test users**：在 **Audience → Test users** 中添加所有要连接的 Google 账号（最多 100 个）。不在列表里的账号在授权时会被 Testing 应用拒绝，报错 `Error 403: access_denied`（“Access blocked: ... has not completed the Google verification process”）；项目所有者本人也不例外。
4. 在 **Google Auth Platform → Clients** 中点击 **Create client**，选择 **Web application**，在 **Authorized redirect URIs** 中填入 Gmail 回调地址。不需要填写 JavaScript 来源。创建后复制 **Client ID** 和 **Client secret**；完整密钥只显示这一次。
5. 在 Gmail 账号中启用 IMAP：**设置 → 转发和 POP/IMAP → IMAP 访问 → 启用 IMAP → 保存更改**。Epistra 的 Gmail 推送使用 IMAP IDLE，未启用时会退回轮询。
6. 在 Epistra 中进入 **设置 → 连接与邮箱 → OAuth 应用注册 → Gmail**，填入客户端 ID 和密钥并保存，然后点击 **连接 Gmail 邮箱**，用测试用户列表中的账号授权。应用未验证时 Google 会给出警告：通过 **Advanced → Go to \<应用名称\> (unsafe)** 继续，再允许所申请的访问权限。

### Gmail 说明

- 用户类型为 External、发布状态为 Testing 时，授权在同意后 7 天过期，刷新令牌同样过期。届时 Epistra 会提示重新授权，点击 **重新授权** 再次授权即可。
- 如果只有创建项目的那个 Google 账号会使用，Google 的 **Personal mode** 更合适：不需要测试用户、应用验证或未验证提示，授权也不会在 7 天后过期。Personal mode 只能在创建项目时选择，之后不能切换为 External，且只有创建项目的账号能授权。上面启用 Gmail API、配置权限范围、创建 OAuth 客户端和启用 IMAP 的步骤仍然适用。
- 修改回调地址后，可能要几分钟到几小时才生效。`redirect_uri_mismatch` 表示登记的回调地址与 Epistra 显示的地址不一致。
- Google Workspace 或 Advanced Protection 的管控策略仍可能拦截列表中的测试用户。

## Outlook

Epistra 申请 Microsoft Graph 的委派权限 `offline_access`、`User.Read`、`Mail.ReadWrite` 和 `Mail.Send`，并通过 `/common` 端点登录。

1. 登录 [Microsoft Entra 管理中心](https://entra.microsoft.com/)，打开 **Identity → Applications → App registrations → New registration**。注册需要 Entra 租户；免费的 Azure 账号自带一个默认租户。
2. 填写名称，在 **Supported account types** 下选择 **Accounts in any organizational directory and personal Microsoft accounts**，同时覆盖 Outlook.com 和 Microsoft 365 邮箱。不要选单租户选项：Epistra 使用 `/common` 端点，单租户应用会报 `AADSTS50194`。
3. 在 **Redirect URI** 中选择平台 **Web**，填入 Epistra 显示的 Outlook 回调地址，点击 **Register**。如果注册时没填，之后可在 **Authentication → Add a platform → Web** 补上。
4. 在应用概览页复制 **Application (client) ID**。
5. 打开 **Certificates & secrets → Client secrets → New client secret**，填写描述和有效期（最长 24 个月），点击 **Add**。立即复制密钥的 **Value**，离开页面后就看不到；**Secret ID** 不是密钥。
6. 打开 **API permissions → Add a permission → Microsoft Graph → Delegated permissions**，添加 `User.Read`（默认已有）、`Mail.ReadWrite`、`Mail.Send` 和 `offline_access`。如果 Microsoft 365 邮箱所在的租户禁止用户自行同意，还需要管理员点击 **Grant admin consent for \<租户\>**。
7. 在 Epistra 中进入 **设置 → 连接与邮箱 → OAuth 应用注册 → Outlook**，填入客户端 ID 和密钥并保存，然后点击 **连接 Outlook 邮箱** 登录。Microsoft 没有测试用户列表，每个邮箱通过各自的同意提示授权。

### Outlook 说明

- 客户端密钥会过期。在到期前新建密钥，替换 Epistra 中保存的密钥；如果 Epistra 提示需要重新授权，再重新授权邮箱。
- `AADSTS50011` 表示应用注册的回调地址与 Epistra 显示的地址不一致。已有的单租户应用可以在 **Authentication → Supported account types** 改为多租户账号类型。
