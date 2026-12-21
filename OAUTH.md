# OAuth app setup

English | [简体中文](OAUTH.zh.md)

Epistra uses one OAuth application for Gmail and one for Outlook. Both are registered in the provider's console as a web application, and the resulting client ID and secret are saved once in **Settings → Connections and mailboxes** under **OAuth application registration**. The same client serves every mailbox of that provider.

## Callback URLs

Epistra builds the callback URL from the public base URL and shows it in Settings:

| Provider | Callback URL |
| :--- | :--- |
| Gmail | `<public base URL>/api/oauth/callback/gmail` |
| Outlook | `<public base URL>/api/oauth/callback/outlook` |

Use the value shown in Settings rather than building it by hand. The provider registration must match it exactly, including scheme and path. Changing the public base URL later means updating the provider registration as well.

## Gmail

Epistra requests these scopes:

| Scope | Purpose |
| :--- | :--- |
| `openid`, `email` | Sign-in identity and email address |
| `https://www.googleapis.com/auth/gmail.modify` | Read and modify mail through the Gmail API |
| `https://mail.google.com/` | IMAP access for IDLE push notifications |

1. Open the [Google Cloud console](https://console.cloud.google.com/) and select or create a project.
2. Enable the Gmail API: **APIs & Services → Library → Gmail API → Enable**.
3. Configure the OAuth app under **Google Auth Platform** (complete its **Get started** form first if this is the first app in the project):
   - **Branding**: set the app name, user support email and developer contact email.
   - **Audience**: choose user type **External** and publishing status **Testing**.
   - **Data Access**: add the scopes listed above with **Add or remove scopes**. If a scope is not listed, enable the Gmail API first or use **Manually add scopes**.
   - **Test users**: under **Audience → Test users**, add every Google account that will be connected (up to 100). A Testing app rejects any account that is not on the list at consent with `Error 403: access_denied` ("Access blocked: ... has not completed the Google verification process"); the project owner is not exempt.
4. Under **Google Auth Platform → Clients**, click **Create client**, choose **Web application**, and add the Gmail callback URL under **Authorized redirect URIs**. No JavaScript origins are needed. After creation, copy the **Client ID** and **Client secret**; the full secret is shown only once.
5. Enable IMAP in the Gmail account: **Settings → Forwarding and POP/IMAP → IMAP access → Enable IMAP → Save Changes**. Epistra uses IMAP IDLE for Gmail push, so push falls back to polling without it.
6. In Epistra, go to **Settings → Connections and mailboxes → OAuth application registration → Gmail**, enter the client ID and secret, and save. Then click **Connect Gmail mailbox** and authorize with an account from the test-user list. Google warns that the app is unverified: continue through **Advanced → Go to <app name> (unsafe)**, then allow the requested access.

### Gmail notes

- An External app in Testing status issues authorizations that expire seven days after consent, including the refresh token. Epistra then asks for reauthorization; use **Reauthorize** to grant access again.
- If only the Google account that owns the project will ever connect, Google's **Personal mode** fits better: it requires no test users, verification or unverified-app warning, and authorizations do not expire after seven days. Personal mode is chosen when the project is created and cannot be switched to External later; only the account that created the project can authorize it. The Gmail API, scopes, OAuth client and IMAP steps above still apply.
- Redirect URI changes can take from a few minutes to a few hours to become effective. A `redirect_uri_mismatch` error means the registered URI differs from the callback URL shown in Epistra.
- A Google Workspace or Advanced Protection policy can still block the app for a listed test user.

## Outlook

Epistra requests the delegated Microsoft Graph permissions `offline_access`, `User.Read`, `Mail.ReadWrite` and `Mail.Send`, and signs in through the `/common` endpoint.

1. Sign in to the [Microsoft Entra admin center](https://entra.microsoft.com/) and open **Identity → Applications → App registrations → New registration**. An Entra tenant is required; a free Azure account includes a default tenant.
2. Enter a name and choose **Accounts in any organizational directory and personal Microsoft accounts** under **Supported account types**. This covers both Outlook.com and Microsoft 365 mailboxes. Do not choose the single-tenant option: Epistra uses the `/common` endpoint, and single-tenant registrations reject it with `AADSTS50194`.
3. Under **Redirect URI**, choose platform **Web** and enter the Outlook callback URL shown in Epistra. Click **Register**. If the redirect URI was left empty, add it later under **Authentication → Add a platform → Web**.
4. Copy the **Application (client) ID** from the app's **Overview** page.
5. Open **Certificates & secrets → Client secrets → New client secret**, set a description and expiry (at most 24 months), and click **Add**. Copy the secret **Value** immediately; it is hidden once you leave the page. The **Secret ID** is not the secret.
6. Open **API permissions → Add a permission → Microsoft Graph → Delegated permissions** and add `User.Read` (present by default), `Mail.ReadWrite`, `Mail.Send` and `offline_access`. For Microsoft 365 mailboxes whose tenant disables user consent, an administrator must also click **Grant admin consent for <tenant>**.
7. In Epistra, go to **Settings → Connections and mailboxes → OAuth application registration → Outlook**, enter the client ID and secret, and save. Then click **Connect Outlook mailbox** and sign in. Microsoft has no test-user list; each mailbox grants access through its own consent prompt.

### Outlook notes

- Client secrets expire. Before the expiry date, create a new secret, replace the saved secret in Epistra, and reauthorize the mailbox if Epistra asks for reauthorization.
- `AADSTS50011` means the redirect URI in the app registration does not match the callback URL shown in Epistra. An existing single-tenant registration can be switched to a multitenant account type under **Authentication → Supported account types**.
