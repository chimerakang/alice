# Fleet 獨立 AI Code Review (#304、#309)

Ship 任務在本機驗證通過後，由一個**全新、唯讀**的審查會話檢查變更。阻擋性問題會退回原實作者修正，修正後重新驗證、重新審查。
本單只做審查端。自動合併由 #241 負責，合併前透過 `FleetReviewPassed` 詢問審查結果。

程式碼：`internal/app/fleet_review.go`（流程、快照、資料表、契約）、`internal/app/fleet_review_settings.go`（專案設定）、`internal/app/fleet_review_claude.go`（Claude CLI 審查會話）、
`internal/app/web_fleet_review.go`（API）。測試：`internal/app/fleet_review_test.go`、`internal/app/fleet_review_settings_test.go`。

## 啟用（逐專案，預設關閉）

審查只對專案 binding `ai_review` 設為 `on` 的專案生效。沒有這個 binding 的專案行為完全不變。

```bash
# 開啟
curl -X PUT -H "Authorization: Bearer $TOKEN" -d '{"enabled":true}' \
  http://localhost:8082/api/fleet/projects/<project-id>/review
# 關閉
curl -X PUT -H "Authorization: Bearer $TOKEN" -d '{"enabled":false}' \
  http://localhost:8082/api/fleet/projects/<project-id>/review
```

專案應設定 verify commands。沒有通過的驗證結果時，審查不會啟動，任務直接轉交人工（證據不足）。

## 專案設定 API（#309）

每個專案可以個別覆寫輪數與預算上限。專案沒有任務時也能查詢與設定。

### 查詢 `GET /api/fleet/projects/{id}/review`

與其他 Fleet 查詢相同，不需 token。

```json
{
  "project_id": "alice",
  "enabled": true,
  "max_rounds": 5,
  "budget_usd": 5,
  "defaults":  {"enabled": false, "max_rounds": 3, "budget_usd": 5},
  "overrides": {"enabled": true,  "max_rounds": 5, "budget_usd": null}
}
```

- 最上層的 `enabled`、`max_rounds`、`budget_usd` 是**目前生效的值**。
- `defaults` 是全域預設。上限來自 `fleet.review`，未設定時為內建預設。審查沒有全域開關，所以 `enabled` 固定為 `false`。
- `overrides` 是專案自己的設定，`null` 表示沿用預設。關閉審查會移除 `ai_review` binding，因此關閉後 `overrides.enabled` 為 `null`。

### 修改 `PUT /api/fleet/projects/{id}/review`

需要 `Authorization: Bearer <token>`。成功時回傳與 GET 相同的內容，前端可直接用來更新畫面。

| 欄位 | 可用值 | 說明 |
|---|---|---|
| `enabled` | `true` / `false` | 開關審查，不影響已設定的上限。不接受 `null` |
| `max_rounds` | 正整數（上限 2147483647）或 `null` | `null` 清除覆寫，改用全域上限 |
| `budget_usd` | 大於 0 的有限數字（美元）或 `null` | `null` 清除覆寫，改用全域上限 |

至少要送一個欄位，未送的欄位維持原值。

```jsonc
{"enabled": true}                          // 只開關，與 #304 相容
{"max_rounds": 5, "budget_usd": 2.5}       // 只改上限
{"budget_usd": null}                       // 預算改回全域上限
{"enabled": true, "max_rounds": null}      // 可以一起送
```

任何欄位不合法時整個請求都不寫入：

```json
{"error": "max_rounds must be a positive whole number, or null to use the global limit", "code": "invalid"}
```

| HTTP | `code` | 情況 |
|---|---|---|
| 400 | `invalid` | 值不合法、未知或重複的欄位、空的內容 |
| 401 | `unauthorized` | 缺少 token 或 token 錯誤 |
| 404 | `not_found` | 沒有這個專案 |
| 503 | `disabled` | Fleet 未啟用 |

設定存在專案 binding `ai_review`、`ai_review_max_rounds`、`ai_review_budget_usd`，重啟後仍有效。
修改會記入 Fleet 稽核（`update_project`），只影響該專案，不會更動信任模式、自動合併（#241）或部署權限。人工核准照舊。

### 何時生效

寫入後立即生效，不需重啟。系統在每個決策點讀取當時的設定：開始新一輪審查前，以及決定是否退修時。
修改設定本身不會啟動、中止或重新派工，也不會重置已花費用與已用輪次；新上限會與累計值比較。

| 任務狀態 | 處理 |
|---|---|
| 執行中、驗證中 | 進入 `review_ready` 時使用新設定 |
| 已在 `review_ready`，等待交付完成（settle） | 等待結束後、開始審查前讀取設定，因此使用新設定 |
| 審查中 | 目前的會話會跑完並記錄結果，不會中斷。是否退修依**結束時**的上限判斷，已達上限則轉交人工 |
| 審查中被關閉審查 | 本輪結果仍照常處理，包括退修；退修後不再開始下一輪，`FleetReviewPassed` 一律回傳 `false` |
| 退修中 | 修正完成後，以新設定決定是否再審。已達上限則轉交人工 |
| 已通過 | 結果不變。降低上限不會使通過的審查失效 |
| 已因上限轉交人工 | 調高上限不會自動重審。擁有者讓任務繼續修改，且變更內容不同時，才會在新上限內開始下一輪 |
| 開啟審查前就已在 `review_ready` | 不會立即審查。再次進入 `review_ready` 或 Alice 重啟掃描時才會開始（與 #304 相同） |

`GET /api/fleet/tasks/{id}/reviews` 的 `max_rounds` 與 `budget_usd` 使用同一套目前生效的設定，因此調低上限後，已用輪次或花費可能高於顯示的上限。

## 全域設定 `fleet.review`（config.json）

| 欄位 | 預設 | 說明 |
|---|---|---|
| `max_rounds` | 3 | 每個任務最多審查輪數（含第一輪）。耗盡後轉交人工。專案可覆寫 |
| `budget_usd` | 5 | 每個任務所有審查會話的花費上限。退修時的實作者執行仍計入任務本身的預算。專案可覆寫 |
| `timeout_minutes` | 20 | 單次審查會話上限，超時視為錯誤 |
| `max_age_hours` | 72 | 通過的審查可被 `FleetReviewPassed` 採用的時效 |
| `settle_seconds` | 60 | 進入 review_ready 後，等待交付步驟把未提交變更 commit 完成的時間 |
| `max_diff_bytes` | 262144 | 放入提示詞的 diff 上限。超過時截斷，並要求 reviewer 讀取其餘檔案 |
| `model` | fleet 預設模型 | 審查模型 |
| `binary` | fleet agent 的 binary | Claude Code CLI 路徑 |

範例見 `config.example.json` 的 `fleet.review`。全部欄位都可省略。

## 流程

1. Ship 任務驗證通過進入 `review_ready`。專案若為 `direct-pr`，開啟審查時任務會停在 `review_ready`，不會因為開了 PR 就直接變成 done。
2. 等待交付完成後建立**快照**，包含以下內容：
   - base：task 分支與目標分支的 merge-base。
   - head：目前 HEAD。
   - tree：用臨時 index 建出的工作目錄樹，含未提交與 untracked 檔案。不會動到真實 index 或任何檔案。
   - 完整 diff（base..tree）與其 SHA-256。
   - 最近一輪驗證結果、驗收條件與實作者的逐項報告，合併成 evidence SHA-256。
3. 建立新的 reviewer 會話，不 resume 實作者的 session：
   - 允許的工具只有 `Read`、`Grep`、`Glob`。
   - 明確禁止 Bash、Edit、Write、WebFetch、Task 等工具，也禁止讀取 `.env`、`*.pem`、`*.key`、`config.json` 等機密檔。
   - 不載入任何 MCP server。
   - 傳給 reviewer 的環境變數會移除 token、secret 與 API key（CLI 自己的登入憑證除外）。
   - 機密檔的內容不會放進 diff。
4. reviewer 必須輸出 ```` ```fleet-review ```` JSON，格式如下：
   - 綁定 `task_id`、`base_sha`、`head_sha`、`tree_sha`。
   - 每個 finding 含 `severity`（blocker/major/minor/nit）、`file`、`line`、`reason`、`required_fix`、`evidence`、`requires_human`。
   - 每個驗收項目對應一個 check（met/not_met/unclear），並附 evidence。
   - 判定為 `verdict`。
5. 審查結束後重新讀取快照。若檔案被改動（包括 reviewer 自己改的），這次判定作廢。
6. 依結果處理：

| 結果 | 處理 |
|---|---|
| pass，無阻擋項目，且所有 check 都是 met | 記錄為 `passed`，任務維持 `review_ready` |
| changes_requested，有 blocker/major | 先在資料表標記已退修（claim），再以原 session 帶入修正要求繼續執行。之後照常驗證、交付、再審 |
| needs_human 或 `requires_human` | 轉交人工（`needs_decision`，原因前綴 `AI review:`） |
| 錯誤、超時、輸出無法解析、欄位不明、綁定不符、自相矛盾（例如 pass 卻有 blocker）、證據不足 | 轉交人工，一律不視為通過 |
| 輪數或預算耗盡、無進展（同一組阻擋問題再次出現，或修正後快照沒變） | 轉交人工 |

轉交人工後，擁有者若把任務放回 `review_ready` 且變更未改動，系統尊重擁有者的決定，不會重審或退修。

## 重啟

- 行程停止時仍在 `running` 的輪次，重啟後標記為錯誤並轉交人工，不會重新派工。
- 退修在派工前先寫入 `rework_at`（條件式更新）。重啟後同一輪不會再退修一次；若快照沒變，則以「無進展」轉交人工。

## 查看

- `GET /api/fleet/tasks/{id}/reviews` 回傳以下內容：
  - 是否啟用、每輪的狀態、判定、findings、checks、錯誤、後續處理（outcome）、花費與 token、base/head/tree、是否含未提交變更。
  - 總花費，以及該專案目前生效的輪數上限與預算。
- 任務時間軸中，每輪審查會記一筆 `review.result` 事件（Fleet events / WebSocket `fleet.review.result`）。
- 資料表：`fleet_reviews`。

## 與 #241 的契約

```go
func (f *FleetService) FleetReviewPassed(ctx context.Context, taskID, baseSHA, headSHA string) (bool, error)

type FleetReviewGate interface {
    FleetReviewPassed(ctx context.Context, taskID, baseSHA, headSHA string) (bool, error)
}
func FleetReviewGateAllows(ctx context.Context, svc any, taskID, baseSHA, headSHA string) (bool, error)
```

只有以下條件全部成立時才回傳 `true`：

- 專案已啟用審查，任務為 ship 且處於 `review_ready`。
- 最新一輪審查為 `passed`，且審查當時沒有未提交變更。
- 該輪的 base/head 與傳入值相同。
- 目前 checkout 乾淨（沒有未提交或 untracked 檔案），base、head、tree、diff、驗證與驗收證據都與審查時一致，驗證仍為通過。
- 審查結果未過期。

其餘情況一律回傳 `false`。交付端應透過 `FleetReviewGateAllows` 以可選介面呼叫。服務沒有實作此介面，或審查端未接上時，會回傳 `false` 加上錯誤，交付端必須拒絕合併。
