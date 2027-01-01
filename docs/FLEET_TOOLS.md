# Fleet 專案工具環境與派工前檢查（issue #300）

背景服務（launchd / systemd）不會載入 `~/.zshrc`，只寫在互動式 shell 的 PATH 對它不可見。
Alice 因此不讀取任何 shell 設定檔，改由專案層級設定明確宣告工具。

## 設定（`config.json` → `fleet.project_tools.<project id>`）

| 欄位 | 說明 |
|------|------|
| `path_prepend` | 放到 PATH 最前面的絕對目錄 |
| `env` | 額外環境變數；值可寫 `${NAME}`，由 Alice 自己的環境讀取，密鑰不必寫進檔案 |
| `tools[]` | `name`、`command`（預設同 name）、`required`、`known_paths`、`version_args`（預設 `--version`）、`version_pattern`（第一個群組為版本）、`min_version` |
| `probe_timeout_seconds` | 版本探測逾時，預設 10、上限 120 |

限制：路徑必須是絕對路徑且不含 `..`；`env` 不可設定 `PATH`、`LD_*`、`DYLD_*`、`BASH_ENV`、`ENV`、`HOME` 等會改變程式載入方式的變數（PATH 用 `path_prepend`）；`command` 只能是單純名稱，路徑放 `known_paths`。設定錯誤時 Alice 啟動失敗並指出欄位。

## 優先序與生效時機

由低到高：
1. Alice 行程環境（不是登入或互動式 shell）
2. 標準目錄（`/usr/local/bin`、`/opt/homebrew/bin`、`/usr/bin`、`/bin`、`/usr/sbin`、`/sbin`）補在 PATH 尾端
3. 專案 `env`
4. 專案 `path_prepend`（放 PATH 最前）
5. 只在 `known_paths` 找到的工具，其所在目錄放最前，讓同名呼叫可用

設定於 Alice 啟動時讀入（`config.json` 不會被 Alice 改寫，修改後需重啟）。每次派工前與按「重新檢查」時都會重新探測，不使用快取。每個專案各自建立環境，彼此不共用，也不修改行程或全域 shell 環境。

## 狀態

`ok`（PATH 可用）、`known_path_only`（僅指定路徑可用）、`not_found`、`not_executable`、`version_mismatch`（含讀不到版本）、`timeout`。探測以 Alice 實際執行身分進行，報告會標示該身分。

- 必要工具（`required: true`）不可用：派工被拒（HTTP 409 `tools_unavailable`／Telegram 回錯誤），訊息含修復指引；修好後再派工即為重試。
- 選用工具不可用：只在報告列為警告，不擋派工。輔助工具（如 `timeout`、`gtimeout`）各自一筆，不會被誤判成主工具缺失。
- 沒有 `project_tools` 設定的專案完全不受影響。

## 安全

- 報告與日誌只含工具名稱、路徑、版本、狀態與 `env` 的**鍵名**；值一律不輸出。探測輸出會遮蔽 `env` 設定的值與 token 樣式（`ghp_…`、`sk-…`、`KEY=…`）。
- 啟動時若 `config.json` 對 group/other 可寫，會記錄警告（建議 `chmod 600`）。

## 端點與 Dashboard

- `GET /api/fleet/projects/{id}/tools`、`POST /api/fleet/projects/{id}/tools/check`（需 API token）
- `GET /api/fleet/tasks/{id}/tools`（回傳含 `verification_source: "fleet"`）
- 專案頁與任務詳情顯示工具、解析路徑、版本、狀態與「重新檢查」。交付摘要註明驗收由 Fleet 於代理完成後另行執行，代理自行執行的命令不計入。
- 專案頁的「試跑驗收」會使用此環境。

## macOS Godot 範例

```json
{
  "fleet": {
    "project_tools": {
      "my-godot-game": {
        "path_prepend": ["/opt/homebrew/bin"],
        "env": { "GODOT_SILENCE_ROOT_WARNING": "1" },
        "tools": [
          {
            "name": "godot",
            "required": true,
            "known_paths": ["/Applications/Godot.app/Contents/MacOS/Godot"],
            "version_pattern": "^(\\d+\\.\\d+(?:\\.\\d+)?)",
            "min_version": "4.6"
          },
          { "name": "timeout", "command": "gtimeout", "required": false }
        ]
      }
    }
  }
}
```

## 手動驗證

1. 只在 `~/.zshrc` 放 Godot 的 PATH，以 launchd/nohup 啟動 Alice；專案頁先不設定 `tools`，`command -v godot` 在 agent 內找不到。
2. 加上上面設定並重啟，開專案頁：godot 顯示「僅指定路徑可用」、路徑與版本（如 4.6.1）。
3. 暫時把 `min_version` 改為 `9.0` 重啟：狀態為「版本不符」，派工被拒並附指引；改回後按「重新檢查」、再派工成功。
4. 未安裝 `gtimeout` 時只顯示警告，派工照常。
5. `curl localhost:8082/api/fleet/projects/<id>/tools` 的輸出中不應出現任何 `env` 的值。

## 目前限制

alice-core v0.4.5 的 Runner（agent）與 Verifier 自行建立子行程環境，沒有「依專案提供環境」的掛鉤。
因此目前：派工前檢查與閘門、Dashboard、專案頁「試跑驗收」已使用專案環境；
實際排程中的 agent 與 Verifier 行程**尚未**注入此環境，需要在 alice-core 加入
`Runner.EnvFor(project)` / `Verifier.EnvFor(project)` 後，以 `effectiveToolEnv` 接上。
