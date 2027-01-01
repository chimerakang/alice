# Dashboard 登入

單一擁有者帳號。啟用後，8082 上的所有 `/api/*`、`/ws`、`/metrics`（含經 3939 代理的請求）都需要登入或 API token。

公開的例外只有：`/api/auth/login`、`/api/auth/status`、`/api/health/live`，以及登入頁需要的靜態檔案。

未設定帳號時行為與以前相同，啟動日誌與 dashboard 會提示「尚未啟用登入」。

## 設定步驟

1. 建置新版後產生密碼雜湊（在終端機互動輸入，至少 12 字元、最多 72 位元組）：

   ```bash
   ./alice hash-password
   ```

2. 把帳號與雜湊交給 Alice，二擇一：

   - 環境變數（優先於設定檔）：`ALICE_WEB_USERNAME`、`ALICE_WEB_PASSWORD_HASH`。雜湊含 `$`，在 shell 或 `.env` 中要用**單引號**。以 launchd 執行時，需寫在服務的 `EnvironmentVariables`。
   - 設定檔：

     ```json
     "web_auth": { "username": "owner", "password_hash": "$2a$12$..." }
     ```

3. 設定 `web_api_token`（或 `WEB_API_TOKEN`）給腳本使用，例如以 `openssl rand -hex 32` 產生。**沒有 token 時，hooks、`alice-mcp` 與 Prometheus 會被拒絕。**
4. 重啟 Alice，並重建 dashboard 映像（前端與 `nginx.conf` 都有變更）：`docker compose up -d --build dashboard`。

不接受明文密碼（`ALICE_WEB_PASSWORD` 或 `web_auth.password`）。

### 設定錯誤時

只填一半、雜湊格式錯誤、給了明文密碼或數值不合法時，web 介面**不會啟用**：日誌說明原因，除 `/api/health/live` 外一律回 503。保留 liveness 是為了避免 watchdog 反覆重啟 Alice、中斷執行中的任務。Telegram bot 不受影響。

### 其他設定

| `web_auth` 欄位 | 環境變數 | 預設 | 說明 |
|---|---|---|---|
| `session_idle_minutes` | `ALICE_WEB_SESSION_IDLE_MINUTES` | 720 | 多久沒有任何請求即失效。開著且會自動更新資料的頁面算有活動 |
| `session_max_hours` | `ALICE_WEB_SESSION_MAX_HOURS` | 168 | 登入後最長有效時間 |
| `max_login_failures` | `ALICE_WEB_MAX_LOGIN_FAILURES` | 5 | 同一來源的登入嘗試上限（成功即歸零） |
| `login_lockout_minutes` | `ALICE_WEB_LOGIN_LOCKOUT_MINUTES` | 15 | 超過上限後的鎖定時間 |
| `trusted_proxies` | `ALICE_WEB_TRUSTED_PROXIES`（逗號分隔） | 空 | 只有來自這些 IP／CIDR 的連線，其 `X-Forwarded-For` 才用來判斷來源 |
| `allowed_origins` | `ALICE_WEB_ALLOWED_ORIGINS`（逗號分隔） | 空 | 代理沒有原樣傳遞 `Host` 時，額外允許的 Origin |

`trusted_proxies` 留空時，經 dashboard nginx 的請求都算同一個來源：有人連續猜錯，擁有者也要等鎖定結束（或重啟 Alice）。

## 登入狀態

- Session 存在伺服器記憶體，**重啟 Alice 後需要重新登入**。
- Cookie 為 `HttpOnly`、`SameSite=Strict`；經 HTTPS 存取時加 `Secure`。
- 登出或過期後 cookie 立即失效，已開啟的 WebSocket 會以代碼 4401 中斷。
- 以 cookie 驗證的寫入與 WebSocket 會檢查 `Origin`。

API：`POST /api/auth/login`（`{"username","password"}`）、`POST /api/auth/logout`、`GET /api/auth/status`。

## 忘記密碼

沒有線上重設。重新執行 `./alice hash-password`，換掉原本的雜湊後重啟 Alice；重啟同時會登出所有 session。若要暫時停用登入，移除帳號與雜湊兩項後重啟。

## 用戶端需要的調整

腳本一律用 `Authorization: Bearer <web_api_token>`。來自 localhost 不會自動放行。

| 用戶端 | 調整 |
|---|---|
| `scripts/claude-hook.sh`、`scripts/hooks/user-prompt-submit.sh` | 設定 `ALICE_API_TOKEN`，或把 token 放在 `~/.config/alice/api-token`（`chmod 600`；可用 `ALICE_API_TOKEN_FILE` 改路徑）。腳本失敗時不會報錯，啟用後請確認 dashboard 仍收到紀錄 |
| 直接呼叫 `/api/hooks/*` 的自訂程式 | 加上 Bearer 標頭 |
| `alice-mcp` | 設定 `ALICE_API_TOKEN`（現在查詢也需要） |
| Prometheus | 取消 `monitoring/prometheus*.yml` 中 `authorization` 的註解，並把 token 檔掛進容器（見 `docker-compose.yml`）。健康檢查 job 已改用 `/api/health/live` |
| watchdog、`start-bot.sh` | 不需調整（使用 `/api/health/live`） |
| Docker 健康檢查 | 不需調整（只檢查 nginx 首頁） |
| Kubernetes probes | `k8s/base/deployment.yaml` 已改用 `/api/health/live` |
| `/api/health`（完整狀態）、`/debug/pprof/goroutine` | 需帶 token，例如 `curl -H @<(printf 'Authorization: Bearer %s' "$ALICE_API_TOKEN") http://127.0.0.1:8082/api/health` |

以同一個系統帳號執行的程式（包括 agent）仍可能讀到設定檔與 token 檔；登入保護的是網路存取。

## 對外開放

**對本機以外開放時必須使用 HTTPS**，否則密碼、cookie 與 token 都以明文傳輸。在 dashboard 前放 TLS 反向代理，並讓它：

- 原樣傳遞 `Host`（否則設定 `allowed_origins`）；
- 加上 `X-Forwarded-Proto: https`；
- 支援 WebSocket upgrade。
