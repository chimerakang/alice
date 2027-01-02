# Fleet 自動驗收、合併與結案（#241）

Ship 任務進入待審（`review_ready`）後，自動交付可以代替擁有者完成剩下的流程：

1. 依 #224 的逐項證據，驗證**機器可判定**的驗收條件並代為核准；
2. 檢查變更範圍（#209）、權限隔離（#208）與獨立審查（#304）；
3. 以固定的 base/head 開 PR（或沿用信任模式已開的 PR），等待最新 head 的必要 CI 通過；
4. 合併前再次核對授權、版本與審查，以 `--match-head-commit` 固定 head 合併，不使用 `--admin`、`--auto` 或 force push；
5. 向遠端確認 PR 已合併到目標分支、且合併的 head 就是固定的版本後，才把任務標記完成；
6. 交給 `FleetIssueSync`（#213）回寫證據、版本與結果，並依 `issue_auto_close` 授權關閉 issue。

任何一項無法確認都會停止，記錄原因，交給人工處理。程式在 `internal/app/fleet_autodeliver.go`。

> **目前狀態：所有判斷都已接上，預設仍為關閉。** 獨立審查（#304）與權限隔離（#208、#318，`FleetContainmentPassed`）都由 Fleet 自己回答。啟用下面兩層設定後，符合全部條件的任務**會真的被合併**。
>
> 隔離的答案來自任務執行當時的紀錄，不看目前設定：只要有任何一次 agent 執行或一輪驗收指令不在沙箱內，這個任務就永遠停在 `containment_unverified`。因此隔離上線前跑過的任務、`fleet.containment.mode` 為 `off` 時跑的任務，都只能人工交付。見 [FLEET_CONTAINMENT.md](FLEET_CONTAINMENT.md)。

## 啟用（預設關閉）

需要**兩層**都開啟：

```json
"fleet": {
  "auto_delivery": {
    "enabled": false,
    "interval_seconds": 120,
    "max_forge_attempts": 3,
    "manual_markers": null,
    "blocked_paths": null
  }
}
```

- `enabled`：Fleet 全域開關，也是停用開關；關閉後所有專案立即停止自動交付。
- `interval_seconds`：背景檢查間隔，預設 120 秒。
- `max_forge_attempts`：GitHub 連續失敗幾次後轉人工，預設 3。轉人工後不再自動重試，直到有人按「重新嘗試」。
- `manual_markers`：驗收條件文字含這些片段（不分大小寫）即視為需要人工判斷。`null` 使用預設（人工、手動、評分、外部確認、審核者、主觀、manual、by hand、human、grade、reviewer、sign-off）；空陣列關閉此規則。
- `blocked_paths`：自動交付的變更不得觸及的路徑樣式（`path.Match`，比對完整路徑與檔名）。`null` 使用預設（`.env`、`.env.*`、`*.pem`、`*.key`、`id_rsa`、`id_ed25519`、`config.json`、`CLAUDE.md`）。

專案層用 bindings 選用，經 API 設定會寫入 Fleet 稽核紀錄：

```
PUT /api/fleet/projects/{id}/auto-delivery
{"mode": "auto", "branch": "develop", "required_checks": "unit, lint", "blocked_paths": "gen/*"}
```

| binding | 說明 |
|---|---|
| `auto_delivery` | `auto`：自動交付；`manual`：執行所有檢查後交給人工核准（人工核准模式）；其他值或未設定：關閉 |
| `auto_delivery_branch` | 必填，明確選用的目標分支。必須存在，且必須等於任務（及批次）的目標分支 |
| `auto_delivery_required_checks` | 以逗號分隔的必要 CI 名稱。留空則使用 GitHub 標記為 required 的檢查；兩者都沒有時視為「無法判定」，不會合併 |
| `auto_delivery_blocked_paths` | 額外的禁止路徑樣式 |
| `issue_auto_close` | 專案設定頁的「合併後自動關閉 issue」（#213、#317）。`true` 才會在合併後關閉 issue |
| `ai_review` | #304 的設定（見 [FLEET_REVIEW.md](FLEET_REVIEW.md)）。必須是 `on`：有變更的任務只有在獨立審查通過該版本後才會開 PR 或合併 |

既有政策保持不變：`local-only` 專案一律維持人工快轉合併；`direct-pr`、`no-mistakes` 的信任模式照舊在待審時開 PR，自動交付只沿用、核對這個 PR。只有任務沒有 PR 紀錄時，自動交付才會在通過所有檢查與再次核對後自己開 PR，開之前一定先查詢是否已有相同分支的 PR。

## 何時不會自動核准或合併

| 代碼 | 情況 |
|---|---|
| `disabled` / `project_off` / `branch_not_chosen` / `target_mismatch` | 未授權、未明確選用分支，或任務／批次目標不一致 |
| `local_only` | local-only 專案 |
| `no_criteria` / `criteria_changed` | 沒有逐項紀錄，或 issue 條件變更尚待確認 |
| `verification_not_passed` | 最新一輪自動驗證未通過、未設定，或曾「略過自動驗證送審」 |
| `item_needs_person` | 條件需要人工判斷（`manual_markers`），或任務有「核准後執行」的項目、尚未執行的對外動作（要執行哪些由擁有者決定） |
| `item_evidence_missing` / `item_awaiting_external` | 證據缺漏、要求補件或等待外部確認 |
| `evidence_not_verifiable` | 證據無法由機器對固定版本確認（見下） |
| `worktree_dirty` / `out_of_scope` | 有未提交的變更，或觸及禁止路徑／#209 判定超出範圍 |
| `containment_unverified` | 執行紀錄無法證明任務全程在沙箱內（#208）；詳細原因會一併顯示 |
| `review_pending`（等待） | 專案已開啟 AI 審查，但這個版本的審查還沒跑完 |
| `review_off` | 專案未開啟 AI 審查（binding `ai_review` 不是 `on`）；沒有審查就不會自動合併 |
| `review_not_passed` | 審查未接上、回傳錯誤，或最新一輪不是通過（要求修改、需人工、錯誤） |
| `review_stale` | 通過的那一輪審查的 head 不是要交付的版本，或已過期、工作樹／驗證／驗收證據在審查後有變動 |
| `review_base_mismatch` | 審查與 PR 的比較基準不同（見「base 的定義」） |
| `head_changed` / `pr_mismatch` / `pr_closed` | 版本在固定後變動、PR 目標或 head 不符、PR 被關閉 |
| `ci_pending`（等待）/ `ci_failed` / `ci_unknown` | 必要 CI 還在跑、失敗，或無法判定 |
| `forge_error` / `merge_unconfirmed` / `write_back_failed` | GitHub 異常、無法確認合併落點、回寫 issue 失敗（會重試） |

機器可確認的證據只有三種，全部都要能對固定的 head 驗證：

- `test`：命令必須是最新一輪驗證中**通過**的驗收指令；
- `file`：檔案必須存在於固定的 head；
- `commit`：必須在交付分支上；若尚未進入目標分支，引用的路徑必須在本次變更內。

`pr`、`report` 需要人閱讀，一律不自動核准。只要有任一項需要人工，自動交付**不核准任何一項**。已由人工核准的項目會保留（條件或證據變更時 #224 會重新開啟）；自動核准的項目在每次檢查時都會重新對目前版本驗證。

## 零變更的研究任務

沒有任何檔案變更的 Ship 任務（Deliverer 停在「nothing to deliver」）在所有項目都通過機器驗證後，直接以證據結案：不建立空 commit、不開 PR，目標分支不變，再由 #213 回寫並依授權關閉 issue。

這條路徑不要求獨立審查（審查狀態顯示 `not_applicable`）：審查保護的是開 PR 與合併，而這裡沒有任何變更會落到目標分支；#304 也只審查 `review_ready` 的任務，不會替停在 `needs_decision` 的零變更任務產生審查紀錄。權限隔離（#208）仍然必須通過。

## 單筆與 milestone 入口

- 單筆：背景每 `interval_seconds` 檢查所有 `review_ready` 的 Ship 任務；也可 `POST /api/fleet/tasks/{id}/auto-delivery/run` 立即檢查。
- Milestone：`POST /api/fleet/batches/{id}/auto-delivery` 依批次建立時固定的目標分支逐一處理；背景檢查也會自動找出任務所屬的批次。第一次處理時記下批次與目標分支，之後若不一致即停止。部分任務被擋下時，只有已交付的任務會合併與結案，其餘保持待審。

## 狀態持久化與重試

每筆任務的進度存於 `fleet_auto_deliveries`。對遠端寫入（push、開 PR、合併）前先記錄意圖：

- 重啟或重送時，開 PR 前會先找既有 PR 並沿用，不會開第二個；
- 合併請求送出但回應遺失時，下次先讀 PR 狀態，已合併就直接確認，不會再合併一次；
- 只有遠端確認 PR 已合併到目標分支後，任務才標記 `done`；
- 完成（`closed`）後任何重送都不再動作；issue 回寫由 #213 的冪等同步處理。

## 介面與人工接手

- 任務頁「自動交付」區塊顯示階段、阻擋原因、獨立審查結果、CI、版本、PR、合併提交與「人工接手」說明，並提供「立即檢查」「重新嘗試」。
- `GET /api/fleet/tasks/{id}/auto-delivery` 回傳 `record`，以及 `message`、`handoff`（zh-TW / en）。
- 人工接手：依說明在任務頁逐項審核、核准或合併即可。任務離開待審後自動交付就不再動作；`POST .../auto-delivery/reset` 讓停止的交付重新嘗試（已開的 PR 與已完成的合併會被找回，不會重複）。
- 每次狀態改變都寫入任務事件 `auto_delivery.state`，開 PR、合併另有 `auto_delivery.pr_opened`、`auto_delivery.merged`。

## 與其他工作的契約

| 依賴 | 介面 | 未接上時 |
|---|---|---|
| #304 獨立審查（已在 main） | `FleetReviewGate`（`internal/app/fleet_review.go`）由 `*FleetService` 實作，經 `FleetReviewGateAllows` 以動態介面斷言呼叫；本功能不重複定義此方法 | 阻擋（`review_not_passed`，審查狀態 `unavailable`） |
| #208 權限隔離（#318 已實作） | `FleetContainmentPassed(ctx, taskID, headSHA string) (bool, error)`（`internal/app/fleet_containment.go`），依 alice-core `Store.Isolation` 的執行紀錄回答；未通過時 error 說明原因 | 阻擋（`containment_unverified`） |
| #209 變更範圍 | 選用介面 `FleetScopeVerified(ctx, taskID, baseSHA, headSHA string) (bool, error)` | 只套用禁止路徑規則 |
| alice-core#75 CI 檢查 | `autoDeliveryForge.Checks`，由本套件自己的 `gh pr checks` 實作（`internal/app/fleet_autodeliver_gh.go`），可替換 | 無可靠檢查即不合併 |

CI 狀態目前由本套件自己讀取。alice-core#75 在 alice-core 另外做了一份（`Forge.PullRequestChecks`），已在本機合併但尚未發布；之後可以在升級 alice-core 時改用共用的實作，這次沒有更動 `go.mod`。

## base 的定義

審查與交付必須對同一組 base/head 有共識，`FleetReviewPassed` 只對完全相同的 base/head 回答通過。

- **交付的 base**：先 fetch `<remote>/<target>`，再取它與任務 HEAD 的 merge-base。這是 PR 實際帶進目標分支的變更起點，所以以它為準。
- **審查的 base**：`Commander.TaskDiff` 的 base。alice-core 會先以任務自己固定的目標分支（`task.TargetBranch`）取代專案預設分支，再由 `chooseBase` 在本機分支與遠端追蹤分支之間選一個。

因此目標分支不是專案預設分支時（例如專案預設已改成 `main`，而批次固定在 `develop`），兩邊仍讀同一個分支，base 一致（有整合測試）。唯一會不一致的情況是**本機目標分支領先遠端**：任務從擁有者尚未推送的提交分出，審查以本機分支為基準，PR 卻會連同那些未經審查的提交一起合併。這時自動交付停在 `review_base_mismatch`，並寫明兩個 base。處理方式是推送本機目標分支（或移除未推送的提交）；推送後兩邊自然一致，原本通過的那一輪審查仍然有效，不需重審。審查端的程式沒有修改。

## 尚需整合驗證的前置條件

以下項目在本工作樹內只以測試替身與模擬遠端（bare repository）驗證，尚未在真實環境驗證：

1. #304 已整合：自動交付直接呼叫真正的 `FleetReviewPassed`，整合測試以 #304 自己的審查紀錄驗證「通過即放行、過期／關閉／要求修改／未接上即阻擋」，以及 base 的一致性。只有審查模型（LLM）的回答是替身。尚未在真實環境跑過真正的審查會話加自動交付。
2. #208 已整合：`TestAutoDeliveryRealContainmentGate` 以真正的沙箱與真正的 `FleetContainmentPassed` 驗證「沙箱外跑過即阻擋、全程在沙箱內即放行」。尚未以真實的 Claude 會話跑過。
3. #209 提供 `FleetScopeVerified`（選用）與其交付排除路徑設定。
4. alice-core#75 的 `Forge.PullRequestChecks` 發布後，把 `autoDeliveryForge.Checks` 換成共用實作，並在真實 repo 驗證 `gh pr checks --required` 與 `gh pr merge --match-head-commit` 的行為，以及分支保護的必要檢查設定。
5. 以真實測試專案（非正式專案）跑完整流程：開啟 `ai_review`、設定 `auto_delivery_branch`，單筆與 milestone 各一次，確認 GitHub 上的 PR、合併落點與 issue 留言、結案。
