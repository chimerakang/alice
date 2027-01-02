# Fleet 合併前的 PR 檢查（#305）

人工合併或核准 PR 時（dashboard、Telegram），Fleet 會先讀 GitHub 上的檢查（CI）。沒有全部通過就不合併，任務狀態不變，按鈕保留，稍後可以再按。程式在 `internal/app/fleet_merge_checks.go`；判斷檢查是否通過的是 alice-core（alice-core#75）。

## 擋下時的回覆

| API `code`（皆為 409） | 情況 | `merge_hold` 內容 |
|---|---|---|
| `checks_pending` | 還有檢查在跑 | `pending` |
| `checks_failed` | 有檢查失敗，可能另有檢查還在跑 | `failed`、`pending` |
| `checks_not_registered` | PR 剛有更新，GitHub 還沒登記任何檢查 | `wait_seconds` |
| `checks_unreadable` | 讀不到檢查狀態 | — |

`merge_hold` 另含 `pr_number`；前兩種還有 `pr_url`。

Telegram 把同樣的說明傳到任務所在的對話。文字在 `locales/*.json` 的 `fleet_merge_checks_*` 與 `frontend/src/i18n/*.json` 的 `fleet.merge_checks.*`，兩邊必須一致，由 `TestFleetMergeCheckTextsMatchDashboard` 檢查。

## PR 剛開出、檢查尚未登記

GitHub 在 PR 開出或推送新 commit 後，要幾秒才會登記檢查，這段時間查到的是「沒有檢查」。決定：在 alice 加上緩衝，PR 最後更新後的一段時間內，沒有檢查視為尚未就緒；過了之後仍沒有檢查，就當作專案沒有 CI，放行合併。

```json
"fleet": { "merge_checks_grace_seconds": 60 }
```

`0` 或未設定使用預設 60 秒；負值關閉緩衝。時間以 PR 的 `updatedAt` 計算，因此留言等更新也會重新起算，沒有 CI 的專案最多多等一個緩衝時間。

## 逐專案關閉

專案設定頁的「不等 PR 檢查（CI）通過就允許合併」（`skip_merge_checks`，預設關閉）開啟後，人工合併完全不看檢查，也不套用緩衝，CI 失敗的變更會直接進入目標分支。[自動交付](FLEET_AUTO_DELIVERY.md)有自己的 CI 條件，不受影響。

例外：經[人工放行](FLEET_REVIEW.md#人工放行-319)略過 AI 審查的任務，即使專案開啟這個設定，仍須在放行的 head 上確認 CI 通過才能合併。
