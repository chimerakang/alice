# Fleet：交付時排除無關的變動

Ship 任務結束後，Fleet 會把 worktree 裡還沒 commit 的變動全部 commit 成一個提交。外掛重寫的檔案、產生工具的版本雜訊也會因此進到成果裡（#209）。這份文件說明怎麼把它們擋在交付之外。

## 設定

| 位置 | 欄位 | 說明 |
|------|------|------|
| `config.json` 的 `fleet` | `deliver_exclude` | 套用到所有專案的樣式清單，預設空 |
| 專案設定（Dashboard 專案管理頁，或 `PUT /api/fleet/projects/{id}`） | `deliver_exclude` | 這個專案另外加上的樣式 |

兩邊的樣式會合併使用。

## 樣式語法

路徑相對於 repo 根目錄，一律用 `/`。

| 樣式 | 符合 |
|------|------|
| `CLAUDE.md` | 任何目錄下名為 `CLAUDE.md` 的檔案 |
| `*.log` | 任何目錄下的 `.log` 檔 |
| `/CLAUDE.md` | 只有根目錄的 `CLAUDE.md` |
| `gen/go/**/*.pb.go` | `gen/go/` 底下任何層的 `.pb.go`（含 `/` 的樣式從根目錄比對） |
| `node_modules/` | 任何位置的 `node_modules` 目錄底下的所有檔案 |
| `gen/go/` | 根目錄的 `gen/go/` 底下的所有檔案 |

`*` 不跨目錄，`?` 是一個字元，`**` 跨任意層目錄。其他字元都照字面比對。

## 行為

- 交付前，符合樣式的**未提交**變動會被還原：分支上有的檔案還原成已提交的內容，分支上沒有的檔案移除。
- 被排除的檔案寫入任務事件 `delivery.excluded`，任務詳細頁的 Diff 區塊會列出「有變動但未納入交付」的檔案。
- 排除後沒有任何剩餘變動時，任務照「agent 沒有產生變動」處理（`needs_decision`），不會產生空的 commit。
- agent 自己 commit 進去的變動不會被排除。Ship 的提示已要求 agent 不要自己 commit。

## 範圍外變動的提示

任務詳細頁的 Diff 區塊另外會標出「有變動，但 agent 的編輯工具（Edit / Write / MultiEdit / NotebookEdit）沒有直接改過」的檔案。這只是提醒：agent 透過指令間接修改的檔案也會被列出，所以不會自動排除。agent 的工具操作沒有指名任何檔案時不顯示。
