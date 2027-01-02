# CLAUDE.md

Guidance for Claude Code in this repo. Keep this file minimal; load detail from linked docs or skills on demand.

## Core

Alice 是 Go 語言的 Telegram bot，將 Claude Code CLI 包裝成 AI coding agent。原生 bot + API process，搭配 Docker-hosted React dashboard 監控 AI 決策、工具執行與專案活動。

Agent 預設以**繁體中文**與使用者溝通（system prompt 設定）。
使用 Claude Code CLI 前先 `claude auth`。

## Build & Run

```bash
go build -o alice ./cmd/alice
nohup ./alice >> alice.log 2>&1 &
docker compose up -d dashboard

cd frontend && npm run build && cp -r dist/* ../web/
docker compose up -d --build dashboard
```

`make help` 列出所有 Makefile targets。

## Ports

- `8082`: Alice Bot (native Go)；`web_port` in `config.json` 必須維持 8082，nginx.conf 也硬編碼 proxy 到 `host.docker.internal:8082`
- `3939`: Dashboard (Docker nginx)；使用者存取 `http://localhost:3939`

## Response Markers

Alice 的 bot layer 會解析以下 marker，並在回應中自動觸發對應動作：

| Marker | 格式 | 說明 |
|--------|------|------|
| `[SEND_FILE:path]` | 相對路徑 | 發送工作目錄內的圖片/影片/文件給使用者 |
| `[GENERATE_IMAGE:prompt\|size\|quality]` | size/quality 可省略 | 呼叫 OpenAI Image API 生成圖片並發送，預設 1024x1024, auto |

範例：`[GENERATE_IMAGE:火龍，水彩風格，奇幻場景]`

## Safety

1. **NEVER modify `config.json`**，它含 runtime secrets（tokens、API keys）。
2. **NEVER commit or push to git** without explicit user instruction in the current message.
3. **NEVER remove or clear API keys, tokens, or credentials**。

Build / restart 操作（`go build`、`pkill alice`、process restart）只有在使用者明確要求時才執行。

## Coordination architecture

Fleet 是唯一的任務系統：每個任務一個 agent，在自己的 git worktree 執行（`github.com/chimerakang/alice-core/fleet`）。
Hermes planner/executor、plan-execute engine 的執行路徑與 `/hermes`、`/ghermes`、`/resume`、`/retry`、`/strict`、`/mr` 已移除；
這些指令只回覆改用的 Fleet 指令。設定檔的 `fleet.backend: "hermes"` 只會記一行警告。

舊的 `hermes_*` 資料表保留唯讀、不做遷移。`/hermes-tasks`、`/reviews`、`/quality` 與
`/api/hermes/{tasks,snapshots,stats}`、`/api/quality/*` 提供歷史檢視；`./alice export-hermes-history [database]`
把歷史任務摘要以 JSON 輸出到 stdout。

## Roadmap

- Dashboard 登入、哪些路由公開、腳本如何帶 token：讀 [`docs/DASHBOARD_LOGIN.md`](docs/DASHBOARD_LOGIN.md)
- user-facing 文字、翻譯、模板變數：載入 [`alice-i18n`](.claude/skills/alice-i18n/SKILL.md) 與 [`docs/i18n_guide.md`](docs/i18n_guide.md)
- 新增或修改 Claude / Codex tool integration：載入 [`alice-add-tool`](.claude/skills/alice-add-tool/SKILL.md)
- Dynamic Model Routing：讀 [`docs/arch/model-routing.md`](docs/arch/model-routing.md)
- Deployment Architecture、Startup Sequence、Project Structure：讀 [`docs/arch/deployment.md`](docs/arch/deployment.md) 與 [`docs/DEPLOYMENT.md`](docs/DEPLOYMENT.md)
- Task & Issue Management、`MASTER_TASKS.md` 生成：讀 [`docs/playbooks/tasks.md`](docs/playbooks/tasks.md)
- Subtask 拆分框架與驗收標準：讀 [`docs/SUBTASK_FRAMEWORK.md`](docs/SUBTASK_FRAMEWORK.md) 與 [`docs/SUBTASK_DECISION_CARD.md`](docs/SUBTASK_DECISION_CARD.md)
- Ship 任務沙箱隔離（`fleet.containment`、部署前要設的 agent 憑證、升級前的 `check-fleet-readiness`、對外動作 `external-actions`、`FleetContainmentPassed`）：讀 [`docs/FLEET_CONTAINMENT.md`](docs/FLEET_CONTAINMENT.md)
- Fleet Ship 完成後的獨立 AI Code Review（`ai_review` binding、`FleetReviewPassed`）、人工放行：讀 [`docs/FLEET_REVIEW.md`](docs/FLEET_REVIEW.md)
- 合併後關閉 issue（`issue_auto_close`、`issue_open`）、PR 在 GitHub 直接合併後的對帳、local-only 任務推送後的 issue 回寫與複查：讀 [`docs/FLEET_ISSUE_SYNC.md`](docs/FLEET_ISSUE_SYNC.md)
- 合併被 PR 檢查（CI）擋下、緩衝時間與 `skip_merge_checks`：讀 [`docs/FLEET_MERGE_CHECKS.md`](docs/FLEET_MERGE_CHECKS.md)
- 單筆派工的相依等待（`held`、`dependency_wait`）：讀 [`docs/FLEET_DEPENDENCY_WAIT.md`](docs/FLEET_DEPENDENCY_WAIT.md)
- agent 提問附選項（`fleet-question` 區塊、`fleet.questions` 上限、回答紀錄）：讀 [`docs/FLEET_QUESTIONS.md`](docs/FLEET_QUESTIONS.md)
- Dashboard、WebSocket、Storage、Git integration：讀 [`docs/DASHBOARD.md`](docs/DASHBOARD.md)、[`docs/WEBSOCKET_REALTIME.md`](docs/WEBSOCKET_REALTIME.md)、[`docs/STORAGE_PERSISTENCE.md`](docs/STORAGE_PERSISTENCE.md)、[`docs/GIT_INTEGRATION.md`](docs/GIT_INTEGRATION.md)
