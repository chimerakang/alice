# Fleet：agent 提問時附選項

ship 任務的 agent 需要使用者決定時，可以在最後的訊息附上一個 `fleet-question` 區塊。
Telegram 與 dashboard 會把同一組選項顯示成按鈕；選擇的結果組成一則回覆，送進任務原本的 session。
沒有這個區塊的提問，行為與以前相同：使用者用文字回覆。

## 格式

````
```fleet-question which option
{"questions": [
  {"question": "Telegram 要不要直接決定項目？", "options": [
    {"label": "不支援", "description": "附上 dashboard 連結", "recommended": true},
    {"label": "支援", "description": "每項一個按鈕"}]}
]}
```
````

- 第一行要照抄。alice-core 依最後訊息的用詞判斷 agent 是否在等回答，`which option` 是它認得的用詞，少了這幾個字，任務可能不會停下來等。
- 每題 2 個以上互斥的選項；同一則提問中，只能用文字回答的題目可以給空的 `options`。
- 每題最多標示一個 `recommended`。
- 不支援多選題。需要多選時，請 agent 拆成幾題，或改用純文字提問。

格式與使用時機會附在每個 ship 任務的目標後面（`fleetQuestionConfig.instructions`）。這項功能上線前已派出的任務沒有這段說明。

## 上限與退回純文字

`config.json` 的 `fleet.questions`，0 或未設定時使用預設值：

| 設定 | 預設 | 最大 |
|------|------|------|
| `max_questions` | 4 | 10 |
| `max_options`（每題） | 5 | 8 |
| `max_question_chars` | 200 | |
| `max_label_chars` | 40 | |
| `max_description_chars` | 100 | |

全部文字合計另有 2200 字的上限，這樣一則 Telegram 訊息才放得下。

違反規則時，整個區塊退回純文字，並顯示原因：

| 代碼 | 原因 |
|------|------|
| `invalid_format` | JSON 錯誤、區塊不完整、有兩個區塊、選項重複或只有一個 |
| `too_many_questions`、`too_many_options`、`text_too_long` | 超過上限 |
| `reserved_label` | 選項名稱只有系統動作的名稱（核准、合併、捨棄、重試、取消…） |
| `contains_link` | 題目或選項含有連結 |

## 作答

- 只有一題：點選選項就送出。要加補充，先寫補充再點選（Telegram 按「✍️ 自行輸入／補充」後回覆該訊息）。
- 多題：全部選完後一次送出。每題都可以改用文字回答，或在選擇之外補充。
- 直接回覆 Telegram 訊息：文字會連同已選的答案立刻送出；沒有選任何選項時，原文照送。

選項只會產生回覆文字，不會觸發核准、合併、捨棄等動作；那些動作仍然只走既有的按鈕與權限檢查。

## 重複與過期

每個提問以 agent 說出它的事件編號識別。送出時會再確認任務仍在等這一個提問，否則不送出，API 回 409 `question_stale`。
Telegram 上過期的訊息會在下一次點選或回覆時移除按鈕；在 dashboard 回答後，Telegram 訊息不會主動更新。

## 紀錄

送出後在任務事件寫入 `question.answered`：題目、當時的選項、所選的答案、補充文字、由誰從哪裡回答。任務頁的時間軸會顯示。

## API

`GET /api/fleet/tasks/{id}` 的 `question` 是目前等待回答的提問。回答用：

```
POST /api/fleet/tasks/{id}/reply
{"question_id": "123", "answers": [{"option": 1}, {"option": 0, "text": "之後再說"}], "text": "整體補充"}
```

`option` 從 1 起算，0 表示沒有選。沒有整體補充時，每題都要有答案，否則回 400 `answer_incomplete`。
