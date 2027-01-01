# Fleet 單筆派工的相依等待（#312）

派出的 Ship 任務所屬 issue 若還有未完成的前置 issue，任務會保留下來，前置完成後自動開工，不必再派一次。`/ship #<issue>`、看板、API 與 MCP 派工都適用；調查任務（scout）不等待。

程式在 `internal/app/fleet_dependency.go`（相依規則，與[里程碑批次](FLEET_MILESTONE.md)共用）與 `internal/app/fleet_dependency_wait.go`（等待中的任務）。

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
| `issue_busy` | 同一 issue 有另一個任務在進行 | 等它結束，或取消其中一個 |
| `open` | 前置尚未結案（包括前置任務被取消） | 完成前置 |
| `not_landed` | 前置已結案，成果還沒進目標分支 | 核准或合併前置的任務 |
| `unknown` | 讀不到 GitHub 或遠端 | 自動重試；無法確認時不會開工 |

等待中的 issue 自己被關閉時，任務會取消。

## 重新檢查與取消

自動重查的時機：服務啟動、任務結束、issue 結案或 PR 合併的事件，以及每隔 `fleet.milestone.reconcile_seconds`（預設 120 秒）。等待狀態存在資料庫，重啟後接續。

卡片與詳情頁有「重新檢查」和「取消」；Telegram 卡片有取消按鈕。取消後不會再自動啟動，要重做請重新派工。

## API

- `GET /api/fleet/tasks`、`GET /api/fleet/tasks/{id}`：等待中的任務 `status` 為 `queued`，並帶 `dependency_wait`（`state`、`blockers[]`、`detail`、`since`、`checked_at`）。沒有 `dependency_wait` 的 `queued` 才是可執行的排隊任務。
- `POST /api/fleet/tasks/{id}/recheck`、`POST /api/fleet/tasks/{id}/cancel`。
- 事件：`dependency.waiting`（開始等待及原因改變時）、`dependency.ready`（轉為可執行）。
- 派工不再因相依回 409 `dependency_open`。

資料庫中 `fleet_tasks.status` 為 `waiting_dependency`，原因存在 `fleet_dependency_waits`。降版到不認得此狀態的版本前，先取消等待中的任務；舊版不會執行它們。

## 測試

```bash
go test ./internal/app -run 'Waiting|Dependenc|FleetDispatch|Milestone'
cd frontend && npx vitest run src/components/fleet
```
