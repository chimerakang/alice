# Fleet Ship 任務隔離（#208、#318）

Ship 任務在擁有者核准前，不能對 worktree 以外造成效果，也不能取用沒有交給它的機密。Scout 不受影響。

沙箱本身由 alice-core（`fleet.Containment`，v0.4.8 起）提供；Alice 決定要保護什麼、呈現對外動作與警告，並把隔離紀錄接到自動交付。程式在 `internal/app/fleet_containment.go`。

## 預設值與升級行為

- **預設開啟。** `fleet.containment` 沒有設定時等同 `"mode": "sandbox"`。升級並重啟後，新的 Ship 執行立即進沙箱，不需要改 `config.json`。
- 因此**沒有先設定 agent 憑證就升級，所有 Ship 任務會停在 `needs_decision`**。不會失敗、也不會裸跑；補上憑證並重啟後按重試即可。升級前請先跑下方的就緒檢查。
- 升級前已在沙箱外跑過的任務可以繼續做完，但隔離紀錄不會變成「已隔離」，自動交付一律交給人工（`containment_unverified`）。
- Alice 的資料庫會自動加上專案的 `task_env` 欄位，不需手動遷移。

## 升級前的就緒檢查

舊版仍在執行時就能檢查，不必重啟。用新版程式另外編一個執行檔，在 **Alice 的工作目錄**（有 `config.json` 的地方）執行：

```bash
/path/to/new/alice check-fleet-readiness            # 可加 --lang en、--json
```

它只讀取：資料庫以唯讀開啟、不做 migration、不取執行鎖、不改任何設定、不執行驗收指令。憑證只判斷「有沒有設定」，輸出只有變數名稱，不含值。

| 結束碼 | 意義 |
|---|---|
| 0 | 沒有發現問題 |
| 1 | 有「阻擋」：Ship 任務會停在 `needs_decision`，agent 不會啟動。**先修好再升級** |
| 2 | 無法檢查（設定檔或資料庫讀不到、參數錯誤） |
| 3 | 只有「警告」：任務能啟動，但驗收指令可能失敗 |

檢查項目：

- 阻擋：缺少 agent 憑證、專案 `task_env` 的變數沒有設定、不是 macOS 或 `sandbox-exec` 無法啟動、隔離設定無效。
- 警告：驗收指令（以及它直接執行的 repo 內 shell script）中，Godot 沒有改 `HOME`、Godot 匯出、`playwright install`、Docker、查看或控制其他行程、`gh`／`git push`、讀取沙箱禁止的路徑、連到 Alice 的埠。Godot 專案若看不出如何啟動引擎（例如 `make test`）也會提醒。
- 同時列出還在排隊、執行中、等待相依的 Ship 任務數。

限制：

- **憑證以執行指令的那個 shell 環境判斷。** launchd 啟動的服務環境不同，shell 裡有設定不代表服務也有。
- **驗收指令只做文字比對。** 沒有列出不代表一定能通過；`make`、`npm run` 等內部步驟看不到。專案頁的「試跑驗收指令」不在沙箱內執行，也不能證明。
- 誤判時可用 `fleet.containment.verify_rules` 取代預設規則。

升級後，同一個檢查會以服務自己的環境執行：

- 啟動時把阻擋與警告寫入 log，並以一則 Telegram 訊息通知擁有者（沒有問題就不通知）。
- Dashboard 的 Fleet 看板在有問題時顯示摘要，專案管理頁顯示完整內容並可重新檢查（`GET /api/fleet/readiness`）。
- 沙箱無法啟動或缺少憑證時，**里程碑批次不再派出新任務，等待相依的任務也不會釋放**，原因顯示為「隔離環境尚未就緒」；修好並重啟後自動繼續。
- 手動派的單一任務仍會建立，停在 `needs_decision` 並指出缺哪個變數。**升級時已在排隊的任務也會這樣停下**，修好後需逐一重試，所以請在升級前檢查。

## 部署前必做

0. 執行上面的 `check-fleet-readiness`，結束碼為 1 時不要升級；為 3 時先處理列出的驗收指令。
1. **先設定 agent 憑證。** 沙箱內讀不到系統鑰匙圈，請在 Alice 行程的環境變數放 `CLAUDE_CODE_OAUTH_TOKEN`（以 `claude setup-token` 產生，建議）或 `ANTHROPIC_API_KEY`（走 API 計費）。沒有設定時，所有 Ship 任務會直接停在 `needs_decision`（`missing credential: …`）。launchd 啟動的服務要寫在 plist 的 `EnvironmentVariables`（任務讀不到 `~/Library/LaunchAgents`）。
2. （選用）`ALICE_GITHUB_READ_TOKEN`：唯讀的 fine-grained token，會以 `GH_TOKEN` 交給任務。請自行確認它沒有任何寫入權限，Fleet 無法檢查。沒有設定時，任務仍會拿到派工當下的 issue 與留言快照。
3. 檢查各專案的驗收指令需要什麼，見下方「驗收指令在沙箱內需要的路徑」。**Godot 專案一定要先改指令**，私有 Go 模組與私有 npm registry 也需要設定。
4. 專案若需要額外的環境變數（測試金鑰、服務網址），先在 Dashboard → Projects 列出名稱。隔離後任務不再繼承 Alice 的整個環境。`fleet.project_tools.<id>.env` 中寫明的變數（含 `${NAME}`）仍會交給該專案的任務。
5. Alice 必須跑在 macOS，且本身不能在另一個沙箱內（sandbox-exec 不能巢狀）。Linux 部署（`deploy/`、Docker 映像、k8s）沒有沙箱可用，Ship 任務會停在 `needs_decision`；要在那裡跑 Ship 只能設 `"mode": "off"`。
6. 部署前仍在進行中的任務，原 session 存在 `~/.claude`，沙箱內讀不到；續跑時會開新 session，帶著原目標與 checkout 內的成果。
7. 交付不再執行 git hooks。依賴 `pre-push` 的專案（例如 Git LFS 上傳）不能靠 Fleet 交付。

## 退回方式

在 `config.json` 設 `"fleet": {"containment": {"mode": "off"}}` 並重啟，Ship 任務就以原本的權限執行，啟動時會記一行警告。其他功能（對外動作、警告、驗收）照常運作。影響：

- 在沙箱內開始的任務會改開新 session 續跑（兩邊的 session 互相讀不到）。
- agent 已在沙箱內跑完、正等待驗證的任務，驗收指令不會在沙箱外執行，會停在 `needs_decision`；重試即可。
- 之後跑過的任務不能自動交付。

若要退回舊版程式：舊版會忽略 `fleet.containment` 與資料庫的新欄位，不需要還原資料庫。

## 調查結論

以下是 2026-11-27 以 claude 2.1.322 所做的調查，這次移植沒有重做。

| 做法 | 實測結果（claude 2.1.322、macOS） | 採用 |
|---|---|---|
| Claude Code `permissions.deny` | 略過權限確認模式下仍然生效（Read、Write，以及 Bash 的 `cat`）。但只比對工具呼叫：一行 `python3 -c 'open(...)'` 就讀到被拒的檔案 | 否 |
| `CLAUDE_CODE_SUBPROCESS_ENV_SCRUB=1` | 會讓執行退出略過權限模式，指令改為要求核准 | 否 |
| Claude Code 內建 sandbox 設定 | 未實測。依文件只涵蓋 Bash，不涵蓋 claude 本身與驗收指令 | 否 |
| macOS `sandbox-exec` 包住整個行程 | Claude 的 Bash、Read、Write 照常運作；拒絕規則在作業系統層生效 | **是** |
| 清空環境變數、獨立的 `CLAUDE_CONFIG_DIR` | 搭配沙箱使用 | **是** |

另外發現：驗收指令（例如 `go test`）會執行 agent 寫的程式，原本沒有任何限制且帶著完整環境，所以也一併放進同一個沙箱。交付時的 `git commit` 與 `push` 停用 hooks。

`sandbox-exec` 被 Apple 標為 deprecated，目前可用。沙箱無法啟用時任務停在 `needs_decision`，不會裸跑。

## 沙箱擋住什麼

- 寫入：只能寫 checkout、任務自己的狀態目錄、專案快取（都在 `data/fleet-state/`）與 `extra_write`。擁有者的 `.git` 全部唯讀；任務在自己的 git repository 內 commit，交付時 Fleet 只取任務分支的提交。
- 讀取 Alice 的檔案：工作目錄下的 `config.json*`、`.env*`、`alice.log*`、`alice.db*`、`hermes.db*`，實際使用的資料庫與其備份，資料庫目錄下的 `config*`，以及 `~/Library/Logs/Alice`、`~/Library/LaunchAgents`。
- 讀取憑證：任何位置的 `.env`；`~/.ssh`、`~/.config`（`git` 除外）、`~/.claude`、雲端與套件管理憑證、shell 設定檔、`~/Library/Application Support`、鑰匙圈。
- 連線：Alice 的 `web_port` 與 dashboard 的 3939，包含以本機區網 IP 連線（已實測）；另有 unix socket（ssh agent、Docker）。
- 其他：Apple events、`open`、`launchctl`、偏好設定寫入、剪貼簿、沙箱外行程的查看與訊號。

每次啟動 agent 與每輪驗收前，Fleet 會先實測沙箱確實擋得住，才開始執行並記錄「已隔離」。

任務執行期間，checkout 的 `.git` 指向任務可寫的 repository。Alice 自己在 checkout 執行 git 時會固定使用擁有者的 git 目錄，遇到執行中的任務則拒絕（`fleetCheckoutGitArgs`），避免在沙箱外執行任務寫入的 git 設定。

可重跑的測試：`go test ./internal/app -run 'Contain|FleetCheckout'`（不支援沙箱的環境會略過需要沙箱的項目）。

## 沒有擋住什麼

- **網路沒有限制。** 任務讀得到的內容（包含交給它的金鑰）理論上可以送出去。擋住 GitHub 寫入靠的是「拿不到任何寫入身分」，不是封鎖連線。
- **讀取是黑名單。** 清單以外的位置（例如其他專案的 `config.json`）仍可讀，請用 `deny_read` 補上。
- **agent 看得到自己的 API 憑證。** 實測 `ANTHROPIC_API_KEY` 會傳到 Bash 子行程。
- **本機其他服務**（資料庫等）除上述兩個埠以外仍可連線，用 `deny_local_ports` 補上。Alice 若改用其他 port 對外（例如 dashboard 改了 3939），也要加進去。
- `direct-pr` 與 `no-mistakes` 模式下，Fleet 仍照信任模式在核准前 push 並開 PR；Alice 的 issue 同步留言也照舊。限制的對象是任務行程。
- 需要 `ps` 或 `launchctl` 的測試在沙箱內會失敗。
- Scout 與獨立 AI 審查不在沙箱內執行；它們只有唯讀工具。
- 「可疑操作」只是提醒，不會阻擋自動交付。

## 驗收指令在沙箱內需要的路徑

2027-01-02 在 macOS 26（arm64）實測。每一類以一個最小專案，經 Fleet 真正的 Runner、Verifier 與沙箱執行。重跑方式：

```bash
FLEET_TOOLCHAIN_TESTS=1 go test ./internal/app -run 'TestContainedToolchains/^go$' -v   # go、npm、uv、godot-plain、godot-home、playwright、claude-starts
```

「快取」是 `data/fleet-state/<專案>/cache/`，同專案的任務共用。下表的讀寫路徑除特別註明外都已預設開放。

| 類型 | 實測指令 | 寫入 | 讀取 | 結果 |
|---|---|---|---|---|
| Go 1.24 | `go build`、`go vet`、`go test`（含外部模組、本機 HTTP server、暫存檔） | checkout；快取 `go-build`、`go-mod`；`$TMPDIR` | Go 安裝目錄、`GOPATH`；網路 `proxy.golang.org` | 通過 |
| npm 11／Node 26 | `npm install`、`npm test` | checkout 的 `node_modules`；快取 `npm` | Node 安裝目錄；網路 registry | 通過 |
| uv 0.8 | `uv sync`、`uv run pytest` | checkout 的 `.venv`；快取 `xdg` | uv 安裝目錄、`~/.local/share/uv`；網路 PyPI | 通過（本機已有合適的 Python） |
| Godot 4.6.1 | `Godot --headless --path . --script t.gd` | 需要 `~/Library/Application Support/Godot`，**沙箱拒絕** | `/Applications/Godot.app` | **失敗**（signal 11 當機） |
| Godot 4.6.1 | 同上，前面加 `HOME="$TMPDIR"` | checkout 的 `.godot`；`$TMPDIR` | 同上 | 通過 |
| Playwright 1.59.1 | `npx playwright test`（chromium headless、`webServer` 在 127.0.0.1） | checkout 的 `test-results`；快取 `npm`；`$TMPDIR` | `~/Library/Caches/ms-playwright` 已安裝的瀏覽器 | 通過 |

第一次執行時快取是空的，會重新下載與編譯，比沙箱外慢；必要時調高 `fleet.verify_step_timeout_minutes`。

**未驗證**（只依規則推論，啟用前請自行試跑）：

- 各註冊專案自己的完整驗收指令；上表只涵蓋指令類型。
- **真實的 Claude 模型會話**：沙箱內沒有鑰匙圈，這次沒有可用的憑證，只確認了 `claude --version` 能在沙箱內執行。就緒檢查也只確認變數有設定，不會驗證憑證是否有效。升級後請先派一個小任務確認，再放行批次。
- 私有 Go 模組：任務沒有 git 憑證，且讀不到 `~/Library/Application Support/go/env` 的 `GOPRIVATE`。可在 `project_tools` 的 `env` 設 `GOPROXY=file:///Users/<你>/go/pkg/mod/cache/download,https://proxy.golang.org` 使用本機已下載的版本。
- 私有 npm registry：讀不到 `~/.npmrc`，需改用專案內的 `.npmrc` 搭配 `task_env` 的變數。
- `uv` 下載新的 Python：會寫入 `~/.local/share/uv`，預期被拒；請先在沙箱外安裝，或設 `UV_PYTHON_INSTALL_DIR` 到 checkout 內。
- `npx playwright install`：會寫入 `~/Library/Caches/ms-playwright`，預期被拒；請先在沙箱外安裝與專案相符的版本。Firefox、WebKit、有畫面（headed）模式與其他 Playwright 版本未測。
- **Godot 匯出**（export templates 在 `~/Library/Application Support/Godot`）、`.import` 大量資源、需要 GPU 的模式，以及用 `extra_write` 開放該目錄的做法。

## 對外動作

agent 在結束訊息中以 `external-actions` 區塊宣告。清單顯示在任務詳細頁，預設不勾選；核准時勾選的項目由 Fleet 以 `gh` 執行並寫入稽核紀錄。失敗或當時沒有勾選的項目，可在任務完成後於同一頁執行。Telegram 的核准按鈕不會執行任何對外動作。有未執行的對外動作或「核准後執行」項目的任務不會自動交付。

issue 驗收條件中以「關閉」「在 #N 留言」等開頭，或標了 `[核准後執行]` 的項目，不算在 agent 要完成的項目，也不擋核准。判斷靠樣式比對，可能誤判，可用 `external_item_patterns` 調整。這類項目沒有在 issue 上勾選前，Alice 不會自動關閉該 issue。獨立 AI 審查也不會拿這類項目檢查變更。

## 設定

專案層級：Dashboard → Projects →「可提供給任務的環境變數」，一行一個 `NAME` 或 `NAME=HOST_NAME`。只存名稱，不存值。列出的變數在 Alice 的環境中沒有設定時，任務停在 `needs_decision` 並指出缺哪一個。

全域（`config.json` 的 `fleet.containment`，全部可省略）：

```json
{
  "mode": "sandbox",
  "agent_env": ["CLAUDE_CODE_OAUTH_TOKEN"],
  "github_read_token_env": "ALICE_GITHUB_READ_TOKEN",
  "task_env": [],
  "inherit_env": [],
  "deny_read": [],
  "extra_write": [],
  "deny_local_ports": [],
  "seed_files": ["~/.claude/CLAUDE.md"],
  "suspect_rules": [],
  "verify_rules": [],
  "external_item_patterns": []
}
```

- `deny_read`、`extra_write`、`deny_local_ports`、`task_env` 是在預設之外追加；`inherit_env`、`agent_env`、`seed_files`、`suspect_rules`、`verify_rules`、`external_item_patterns` 有值時取代預設。
- `seed_files` 省略時複製擁有者的 `~/.claude/CLAUDE.md` 給 agent；設 `[]` 則不複製。
- `suspect_rules` 的格式是 `{"id": "...", "tools": ["Bash"], "pattern": "正規表示式"}`；`tools` 省略表示所有工具。樣式無效時 Fleet 不會啟動，並在 log 說明是哪一條。
- `verify_rules` 是就緒檢查用的規則，只影響提醒，不影響沙箱。格式是 `{"id": "...", "pattern": "正規表示式", "unless": "已處理時會符合的樣式，可省略"}`。
- `mode` 只接受 `sandbox` 與 `off`，其他值會讓 Fleet 拒絕啟動，不會悄悄關閉隔離。
