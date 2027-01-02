# Fleet issue 回寫與關閉

## 合併後關閉 issue（#317）

PR 合併到非預設分支時，GitHub 不會依「Closes #」關閉 issue，由 Fleet 決定是否關閉。核准合併不等於同意關閉 issue，授權有兩種：

| 授權方式 | 範圍 |
|---|---|
| 專案設定頁的「合併後自動關閉 issue」（`issue_auto_close`，預設關閉） | 整個專案 |
| 任務卡片、詳情頁或等待中任務的「關閉 issue」，等同 `POST /api/fleet/tasks/{id}/sync-issue?close=true` | 單一任務，只用一次 |

兩種授權都只在以下條件全部成立時才關閉：變更已在遠端的目標分支、驗收通過、驗收項目全部完成、沒有未完成的關聯任務。條件不符時 issue 維持開啟，並顯示實際原因。

- 設定以 `PUT /api/fleet/projects/{id}` 的 `issue_auto_close` 寫入，省略視為 `false`（與 `skip_merge_checks` 相同）。寫入後立即生效，不需重啟；變更記入稽核的 `update_project`。單一任務的授權記為 `close_issue`。
- 開啟後，先前只因未授權而留著 issue 的任務會在下一次同步（約 2 分鐘內）補查一次，不限合併多久。條件不符的任務之後照一般規則，合併 14 天內持續複查。
- 關閉設定不會重開 issue；人工重開的 issue 也不會再被自動關閉。

### API

已合併但 issue 仍開著的任務帶 `issue_open`（`reason`、`detail`）。`reason` 為 `not_authorized` 時只差授權，其他值是未成立的條件，完整清單見 `proto/alice/v1/fleet.proto` 的 `FleetIssueOpen`。只合併到本機的任務也會帶這個欄位，原因是 `local_only` 或 `remote_unread`，此時無法關閉。

`issue_open` 是上一次同步的結果。在 GitHub 人工關閉 issue 後，合併 14 天內的任務每隔 `local_push_recheck_minutes` 更新一次；更早的任務在按「關閉 issue」時更新。這個版本之前就已同步、且合併超過 14 天的任務沒有這項紀錄，不顯示原因，但開啟自動關閉後仍會補查。

## PR 在 GitHub 上直接合併（#319）

程式碼：`internal/app/fleet_issue_sync_merged.go`。

任務停在 `review_ready` 或 `needs_decision` 時，PR 可能已由有權限的人在 GitHub 合併。Fleet 確認以下全部成立，才把任務記為 `done`：

- 任務紀錄的那個 PR 狀態為已合併。
- PR 來自任務的分支，合併到任務的目標分支。
- PR 的 head 就是任務分支的 head，或 PR 包含該 commit（例如合併前按過「Update branch」）。

任一項不成立或讀不到時，任務維持原狀。過程不會 push、開 PR 或重跑任務。

- **驗收項目**：不會代為核准，已有的決定全部保留。issue 同步在項目全部核准，或 issue 已由人關閉時完成任務。只剩「核准後執行」的項目時也會完成任務（這類項目要在任務完成後才能執行），issue 則保持開啟。`reconcile.applied` 事件記錄 base、head、merge commit 與尚未核准的項目。
- **時機**：`review_ready` 每次同步都查；`needs_decision` 約每 10 分鐘查一次。按「同步 issue」（`POST /api/fleet/tasks/{id}/sync-issue`）會立即查。
- **Reconciler**：`reconcile_interval_minutes` 的定期對帳使用同一套 PR、分支、head 與驗收項目規則：issue 仍開啟且有項目未核准，或 issue 讀不到時，不會完成任務，也不會關閉 issue。
- 已合併的任務停在 `needs_decision` 時，不再提供「重試」與「略過自動驗證，送審」。
- issue 是否關閉仍依上面的規則。

## local-only 任務的推送

local-only 任務核准後只快轉本機的目標分支。專案有設定 remote 時，`FleetIssueSync` 會再確認這個變更是否已推送，並更新 issue 留言。

### 判定

- 抓取 `<remote>/<目標分支>`，檢查它是否**包含**任務的 commit。分支在推送後繼續前進、或經由 PR 以 merge commit 併入，都能判定。
- 已包含：留言改為「已推送到遠端」，並依既有規則（`issue_auto_close` 或操作者授權、驗收通過、項目完成、沒有未完成的關聯任務）決定是否關閉 issue。
- 尚未包含：維持「僅合併至本機」，之後再複查。
- 抓取逾時或失敗：留言與紀錄的結果不變，原因記在任務的 `issue_sync.error` 事件。
- 以 **squash 或 cherry-pick** 併入會產生不同的 commit，不會辨識，避免誤關。請自行關閉 issue。

### 複查

| 設定（`fleet`） | 預設 | 說明 |
|---|---|---|
| `local_push_recheck_minutes` | 30 | 每個任務多久查一次遠端 |
| `local_push_recheck_days` | 14 | 核准後持續多久；負值關閉自動複查 |

`POST /api/fleet/tasks/{id}/sync-issue` 一定會重新查詢遠端，不受上述頻率與期限影響；加上 `?close=true` 表示授權關閉。
