# Fleet 單筆派工的相依等待（#312）

派出的 Ship 任務所屬 issue 若還有未完成的前置 issue，任務會保留下來，前置完成後自動開工，不必再派一次。`/ship #<issue>`、看板、API 與 MCP 派工都適用；調查任務（scout）不等待。

程式在 `internal/app/fleet_dependency.go`（相依規則，與[里程碑批次](FLEET_MILESTONE.md)共用）與 `internal/app/fleet_dependency_wait.go`（等待中的任務）。等待中的任務使用 alice-core 的保留狀態 `held`（v0.4.7 起，見 alice-core 的 `docs/fleet-held-tasks.md`）：alice 判斷何時解除，alice-core 負責保存、不排程，並確保只解除一次。

## 行為

- 派工立即回傳任務 ID。同一 issue 已有等待中的任務時，重送會重新檢查並回傳同一個任務；模型、預算等選項以第一次派工為準。
- 等待中的任務列在「排隊」欄並計入數量，但不啟動模型、不占執行名額，也不擋其他任務。
- 前置全部滿足後轉為一般排隊任務，套用正常的並行、預算、權限與分支規則。任務內容以當時的 issue 內文為準。
- 里程碑批次遇到已有等待任務的 issue，沿用該任務，不另外派工。批次自己排程的 issue 不會產生等待任務。

相依關係讀 issue 內文中以 `fleet.milestone.dependency_markers` 開頭的行（預設 `依賴`、`相依`、`Depends on`、`Blocked by`）。

## 何時算滿足

前置 issue 必須以 completed 結案，而且成果已在新任務的起始版本內：

- 前置由 Fleet 任務交付：該任務要完成，它的 PR 合併 commit 或分支要包含在目標分支中。需要時先 fetch 目標分支。
- 前置在 Fleet 之外完成，或 Fleet 任務的分支已刪除：無從比對 commit，以 issue 結案為準；專案有遠端時先 fetch 成功才開工。設定 `no_base_fetch` 時不 fetch。

## 等待原因

有多個原因時，`state` 取表中最上面的一個；每個前置 issue 各有自己的狀態。

| `state` | 情況 | 處理 |
|---|---|---|
| `self` | issue 相依於自己 | 修改 issue 內文 |
| `cycle` | 前置 issue 又相依回這張 | 修改其中一張的內文 |
| `not_completed` | 前置未完成就關單（例如 not planned） | 重開並完成前置，或從內文移除這項相依 |
| `issue_busy` | 同一 issue 有另一個未結束的任務（例如重試了先前失敗的任務），alice-core 也會拒絕解除（`ErrSourceBusy`） | 任務繼續等待，另一個結束後自動開工；或取消其中一個 |
| `close_pending` | 前置任務已完成並合併，只差 issue 未關閉 | 在卡片上按「關閉 issue」，或開啟專案的自動關閉（見 [`FLEET_ISSUE_SYNC.md`](FLEET_ISSUE_SYNC.md)） |
| `open` | 前置尚未結案（包括前置任務被取消） | 完成前置 |
| `not_landed` | 前置已結案，成果還沒進目標分支 | 核准或合併前置的任務 |
| `containment_not_ready` | 相依都已完成，但 Ship 任務的沙箱無法啟動或缺少憑證（見 `FLEET_CONTAINMENT.md`） | 修好並重啟後自動開工 |
| `unknown` | 讀不到 GitHub 或遠端 | 自動重試；無法確認時不會開工 |

連續讀取失敗時，`detail` 保留第一次的錯誤訊息，只更新檢查時間；原因改變時才換新，避免事件紀錄重複增加。

等待中的 issue 自己被關閉時，任務會取消。

## 重新檢查與取消

自動重查的時機：服務啟動、任務結束、issue 結案或 PR 合併的事件、已合併任務的 issue 同步結果，以及每隔 `fleet.milestone.reconcile_seconds`（預設 120 秒）。等待狀態存在資料庫，重啟後接續。

卡片與詳情頁有「重新檢查」和「取消」；Telegram 卡片有取消按鈕。取消後不會再自動啟動，要重做請重新派工。

## API

- `GET /api/fleet/tasks`、`GET /api/fleet/tasks/{id}`：等待中的任務 `status` 為 `queued`，並帶 `dependency_wait`（`state`、`blockers[]`、`detail`、`since`、`checked_at`）。`close_pending` 的 blocker 另有 `task_id`（要關閉 issue 的任務）與 `issue_open`（未關閉的原因；關閉後就沒有這個欄位），以 `POST /api/fleet/tasks/{task_id}/sync-issue?close=true` 關閉。沒有 `dependency_wait` 的 `queued` 才是可執行的排隊任務。
- `POST /api/fleet/tasks/{id}/recheck`、`POST /api/fleet/tasks/{id}/cancel`。
- 事件：`hold`（開始等待及原因改變時，`data` 內容同 `dependency_wait` 的 `state`、`blockers`、`detail`），以及 `status` 的 `held → queued`（轉為可執行）。
- 稽核：建立記為 `hold`，自動解除記為 `release`（操作者 `alice`、來源 `dependencies`），取消記為 `cancel`。
- 派工不再因相依回 409 `dependency_open`。

## 儲存

任務在 alice-core 的狀態是 `held`，等待原因存在它的 `Hold.Data`。alice 只透過 alice-core 的 API 建立、更新、解除與取消，不直接寫入 `fleet_tasks` 或 `fleet_task_events`。API 對外仍顯示 `queued` 加 `dependency_wait`。

驗收項目在解除時才確定。它們隨解除寫入一筆 `acceptance.seeded` 事件（同一個交易），再由該事件補進 alice 的 `fleet_acceptance_log`。中途停止時，下次讀取驗收狀態會補上，且只記錄一次。

### 舊資料

#312 的第一版用自訂狀態 `waiting_dependency` 保存等待中的任務。服務啟動時、排程器執行前，會把這些資料列轉為 `held`，任務 ID、內容與歷史不變，並移除當時加在 `fleet_tasks` 上的索引 `idx_fleet_tasks_waiting_issue`。這一步可以重複執行，中斷後下次啟動會繼續。舊的 `fleet_dependency_waits` 資料表只在轉換時讀取，之後不再使用，也不會自動刪除。歷史中的 `waiting_dependency`、`dependency.waiting` 與 `dependency.ready` 保持原樣。

### 降版

降版到使用 alice-core v0.4.6 或更早版本的 alice 之前，先取消等待中的任務，或等它們解除。舊版不認得 `held`：不會執行這些任務，也無法取消它們，計數不包含它們，同一 issue 還可能被重複派工。資料不會損壞，升級回來後會繼續等待。

## 測試

```bash
go test ./internal/app -run 'Waiting|Dependenc|IssueOpen|IssueAutoClose|FleetDispatch|Milestone|FleetHold|ReleasedCriteria|FleetAdopts'
cd frontend && npx vitest run src/components/fleet
```
