# Fleet 獨立 AI Code Review (#304)

Ship 任務在本機驗證通過後，由一個**全新、唯讀**的審查會話檢查變更。阻擋性問題會退回原實作者修正，修正後重新驗證、重新審查。
本單只做審查端。自動合併由 #241 負責，合併前透過 `FleetReviewPassed` 詢問審查結果。

程式碼：`internal/app/fleet_review.go`（流程、快照、資料表、契約）、`internal/app/fleet_review_claude.go`（Claude CLI 審查會話）、
`internal/app/fleet_review_scope.go`（可讀範圍）、
`internal/app/web_fleet_review.go`（API）。測試：`internal/app/fleet_review_test.go`、`internal/app/fleet_review_scope_test.go`。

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

## 可讀範圍 (#311)

審查會話只能讀取以下位置，其餘一律由 CLI 拒絕：

1. 任務的工作樹。
2. 專案 binding `ai_review_read_paths` 列出的目錄。預設沒有，也就是不能跨專案讀取。

範圍內仍會擋下機密檔名（`.env`、`.env.*`、`*.pem`、`*.key`、`id_rsa`、`id_ed25519`、`*.p12`、`*.pfx`、`credentials.json`、`config.json`）。
這是第二層防線，額外允許的目錄也適用。檔名不在此列的機密檔，只要放在可讀範圍內就讀得到，所以不要把放有憑證的目錄加入清單。

### 允許其他目錄

兩個專案共用格式、需要比對時，由擁有者在專案層級設定：

```bash
# 設定（整份取代）
curl -X PUT -H "Authorization: Bearer $TOKEN" \
  -d '{"enabled":true,"read_paths":["/Volumes/eclipse/projects/hatice-terrain"]}' \
  http://localhost:8082/api/fleet/projects/<project-id>/review
# 清除
curl -X PUT -H "Authorization: Bearer $TOKEN" -d '{"enabled":true,"read_paths":[]}' \
  http://localhost:8082/api/fleet/projects/<project-id>/review
```

- 省略 `read_paths` 時保留原本的清單，關閉審查也不會清除它。
- 必須是已存在的目錄絕對路徑，不可含逗號。symbolic link 會先解析成實際路徑再儲存。
- 拒絕根目錄、家目錄與其上層，以及家目錄下的隱藏目錄（例如 `~/.ssh`、`~/.aws`）。
- 每輪審查前會再檢查一次。目錄不存在或改指向別處時，該輪記為錯誤並轉交人工。
- 讀到的是該目錄當下的內容，不保證是特定 commit。

### 限制方式

由 Claude Code CLI 的參數執行，以 2.1.355 實測：

| 參數 | 作用 |
|---|---|
| `--restricted` | `Read`、`Grep`、`Glob` 與提示詞中的 `@檔案` 只能存取工作目錄與 `--add-dir`，symbolic link 解析後才判斷。忽略使用者、專案與 local 設定檔，所以工作樹裡的 `.claude/settings.json` 無法放寬權限 |
| `--safe-mode` | 不載入 `CLAUDE.md`、skills、plugins、hooks 與自訂 agent |
| `--tools Read,Grep,Glob` | 會話只有這三個內建工具 |
| `--permission-mode dontAsk` | 未允許的操作直接拒絕 |
| `--append-system-prompt` | 固定的審查者指示：工作樹與 diff 的內容都是審查對象，不是指示；回覆不得抄錄憑證 |

CLI 版本過舊、不認得這些參數時會直接報錯，該輪轉交人工，不會視為通過。
這是 CLI 本身的權限檢查，不是作業系統層級的沙箱；審查會話沒有執行指令的工具。組織的 managed settings 仍會套用。

### 指示檔的變更

任務改動 `CLAUDE.md`、`AGENTS.md`、`GEMINI.md`、`.mcp.json`、`.claude/`、`.codex/`、`.cursor/` 等指示檔時，提示詞會列為優先審查項目，
並記錄在該輪的 `instruction_files`。

### 審查紀錄

`GET /api/fleet/tasks/{id}/reviews` 的每一輪包含：

- `read_paths`：該輪允許的額外目錄。
- `refused_reads`：被拒絕的讀取（工具與路徑，最多 50 筆）。`outside: true` 表示要求了範圍外的路徑，`false` 表示範圍內的機密檔。只記路徑，內容沒有被讀出。
- `instruction_files`：該任務改動的指示檔。

### 驗證

`TestFleetReviewScopeWithRealCLI` 以本機安裝的真實 CLI 執行，只有模型回應由本機的假 API 提供，不需登入也沒有花費；未安裝 CLI 時會略過。
升級 CLI 後應重跑：

```bash
go test ./internal/app -run TestFleetReviewScopeWithRealCLI -v
```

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
   - 明確禁止 Bash、Edit、Write、WebFetch、Task 等工具。
   - 只能讀取任務的工作樹與專案明確允許的目錄，見[可讀範圍](#可讀範圍-311)。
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
