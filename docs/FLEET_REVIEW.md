# Fleet 獨立 AI Code Review (#304)

Ship 任務在本機驗證通過後，由一個**全新、唯讀**的審查會話檢查變更。阻擋性問題會退回原實作者修正，修正後重新驗證、重新審查。
本單只做審查端。自動合併由 #241 負責，合併前透過 `FleetReviewPassed` 詢問審查結果。

程式碼：`internal/app/fleet_review.go`（流程、快照、資料表、契約）、`internal/app/fleet_review_claude.go`（Claude CLI 審查會話）、
`internal/app/web_fleet_review.go`（API）。測試：`internal/app/fleet_review_test.go`。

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

## 設定 `fleet.review`（config.json）

| 欄位 | 預設 | 說明 |
|---|---|---|
| `max_rounds` | 3 | 每個任務最多審查輪數（含第一輪）。耗盡後轉交人工 |
| `budget_usd` | 5 | 每個任務所有審查會話的花費上限。退修時的實作者執行仍計入任務本身的預算 |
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
  - 總花費、輪數上限、預算。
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
