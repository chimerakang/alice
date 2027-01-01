# Fleet issue 回寫：local-only 任務的推送

local-only 任務核准後只快轉本機的目標分支。專案有設定 remote 時，`FleetIssueSync` 會再確認這個變更是否已推送，並更新 issue 留言。

## 判定

- 抓取 `<remote>/<目標分支>`，檢查它是否**包含**任務的 commit。分支在推送後繼續前進、或經由 PR 以 merge commit 併入，都能判定。
- 已包含：留言改為「已推送到遠端」，並依既有規則（`issue_auto_close` 或操作者授權、驗收通過、項目完成、沒有未完成的關聯任務）決定是否關閉 issue。
- 尚未包含：維持「僅合併至本機」，之後再複查。
- 抓取逾時或失敗：留言與紀錄的結果不變，原因記在任務的 `issue_sync.error` 事件。
- 以 **squash 或 cherry-pick** 併入會產生不同的 commit，不會辨識，避免誤關。請自行關閉 issue。

## 複查

| 設定（`fleet`） | 預設 | 說明 |
|---|---|---|
| `local_push_recheck_minutes` | 30 | 每個任務多久查一次遠端 |
| `local_push_recheck_days` | 14 | 核准後持續多久；負值關閉自動複查 |

`POST /api/fleet/tasks/{id}/sync-issue` 一定會重新查詢遠端，不受上述頻率與期限影響；加上 `?close=true` 表示授權關閉。
