package app

import (
	"database/sql"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestInsertDecisionLogWritesUnifiedTaskGraph(t *testing.T) {
	s := newTestSQLiteStorage(t)
	now := time.Now().UTC().Truncate(time.Second)

	err := s.InsertDecisionLog(DecisionLog{
		Timestamp:     now,
		SessionID:     "sess-unified",
		ProjectPath:   "/repo",
		ChatID:        42,
		ThreadID:      7,
		UserPrompt:    "fix the failing test",
		AgentResponse: "done",
		ToolCalls: []ToolExecution{{
			Timestamp: now.Add(500 * time.Millisecond),
			ToolName:  "bash",
			Input:     map[string]interface{}{"cmd": "go test ./..."},
			Status:    "success",
		}},
		Outcome: ExecutionOutcome{
			Success:      true,
			FilesChanged: []string{"internal/app/foo.go"},
		},
		DurationMs: 2500,
		TokensUsed: TokenStats{
			TotalInputTokens:  11,
			TotalOutputTokens: 13,
			TotalCostUSD:      0.02,
		},
		Model:          "gpt-5.3-codex",
		RoutingReason:  "test",
		RoutingLatency: 9,
	})
	if err != nil {
		t.Fatalf("InsertDecisionLog: %v", err)
	}

	var task struct {
		id, goal, engine, backend, status string
		chatID                            int64
		threadID                          int
		inputTokens, outputTokens         int
	}
	err = s.db.QueryRow(`
		SELECT id, chat_id, thread_id, goal, engine, backend, status,
		       total_input_tokens, total_output_tokens
		FROM tasks WHERE id LIKE ?`, "decision:sess-unified:%").
		Scan(&task.id, &task.chatID, &task.threadID, &task.goal, &task.engine,
			&task.backend, &task.status, &task.inputTokens, &task.outputTokens)
	if err != nil {
		t.Fatalf("query task: %v", err)
	}
	if !strings.HasPrefix(task.id, "decision:sess-unified:") {
		t.Fatalf("task id should embed timestamp: %s", task.id)
	}
	if task.engine != "direct" || task.backend != "codex" || task.status != "done" {
		t.Fatalf("unexpected task fields: %+v", task)
	}
	if task.chatID != 42 || task.threadID != 7 || task.goal != "fix the failing test" {
		t.Fatalf("unexpected task identity: %+v", task)
	}
	if task.inputTokens != 11 || task.outputTokens != 13 {
		t.Fatalf("unexpected token totals: %+v", task)
	}

	graphs, err := s.ListUnifiedTaskGraphs(UnifiedTaskQuery{Limit: 10})
	if err != nil {
		t.Fatalf("ListUnifiedTaskGraphs: %v", err)
	}
	if len(graphs) != 1 {
		t.Fatalf("graph count: got %d, want 1", len(graphs))
	}
	if !strings.HasPrefix(graphs[0].ID, "decision:sess-unified:") || len(graphs[0].SubTasks) != 1 {
		t.Fatalf("unexpected graph shape: %+v", graphs[0])
	}
	if len(graphs[0].SubTasks[0].ToolEvents) != 1 || len(graphs[0].SubTasks[0].Artifacts) != 1 {
		t.Fatalf("unexpected graph children: %+v", graphs[0].SubTasks[0])
	}

	count, err := s.CountUnifiedTasks(UnifiedTaskQuery{ProjectDir: "/repo"})
	if err != nil {
		t.Fatalf("CountUnifiedTasks: %v", err)
	}
	if count != 1 {
		t.Fatalf("CountUnifiedTasks: got %d, want 1", count)
	}

	var subModel, subResult, routingReason string
	var routingLatency int
	err = s.db.QueryRow(`
		SELECT model, result_text, routing_reason, routing_latency_ms
		FROM sub_tasks WHERE id = ?`, task.id+":1").
		Scan(&subModel, &subResult, &routingReason, &routingLatency)
	if err != nil {
		t.Fatalf("query sub_task: %v", err)
	}
	if subModel != "gpt-5.3-codex" || subResult != "done" || routingReason != "test" || routingLatency != 9 {
		t.Fatalf("unexpected subtask mirror: model=%q result=%q reason=%q latency=%d", subModel, subResult, routingReason, routingLatency)
	}

	assertCount(t, s.db, "tool_events", 1)
	assertCount(t, s.db, "artifacts", 1)

	if err := s.DeleteDecisionLogsBySessionID("sess-unified"); err != nil {
		t.Fatalf("DeleteDecisionLogsBySessionID: %v", err)
	}
	assertCount(t, s.db, "tasks", 0)
	assertCount(t, s.db, "sub_tasks", 0)
	assertCount(t, s.db, "tool_events", 0)
	assertCount(t, s.db, "artifacts", 0)
}

func TestUnifiedReviewResultsIncludeSubTaskReviews(t *testing.T) {
	s := newTestSQLiteStorage(t)
	now := time.Now().UTC().Truncate(time.Second)

	if err := s.UpsertUnifiedTask(UnifiedTask{
		ID:        "task-review",
		Goal:      "review me",
		Engine:    "plan-execute",
		Backend:   "codex",
		Status:    "done",
		StartedAt: now,
	}); err != nil {
		t.Fatalf("UpsertUnifiedTask: %v", err)
	}
	if err := s.UpsertUnifiedSubTask(UnifiedSubTask{
		ID:          "task-review:s1",
		TaskID:      "task-review",
		Idx:         0,
		Description: "first",
		Status:      "done",
		StartedAt:   now,
	}); err != nil {
		t.Fatalf("UpsertUnifiedSubTask: %v", err)
	}
	reviewID, err := s.InsertUnifiedReviewResult(UnifiedReviewResult{
		TaskID:        "task-review",
		ReviewerModel: "gpt-5.5",
		Verdict:       "partial",
		OverallScore:  72,
		FeedbackText:  "needs more checks",
		IssueTags:     []string{"missing_context"},
		CreatedAt:     now,
	})
	if err != nil {
		t.Fatalf("InsertUnifiedReviewResult: %v", err)
	}
	if err := s.InsertUnifiedReviewSubTaskResult(UnifiedReviewSubTaskResult{
		ReviewID:  reviewID,
		SubTaskID: "task-review:s1",
		Score:     70,
		Feedback:  "subtask feedback",
		IssueTags: []string{"ambiguous_goal"},
	}); err != nil {
		t.Fatalf("InsertUnifiedReviewSubTaskResult: %v", err)
	}

	graphs, err := s.ListUnifiedTaskGraphs(UnifiedTaskQuery{ID: "task-review", Limit: 1})
	if err != nil {
		t.Fatalf("ListUnifiedTaskGraphs: %v", err)
	}
	if len(graphs) != 1 || len(graphs[0].Reviews) != 1 {
		t.Fatalf("unexpected review graph: %+v", graphs)
	}
	review := graphs[0].Reviews[0]
	if review.ID != reviewID || review.IssueTags[0] != "missing_context" {
		t.Fatalf("unexpected task review: %+v", review)
	}
	if len(review.SubTaskResults) != 1 || review.SubTaskResults[0].IssueTags[0] != "ambiguous_goal" {
		t.Fatalf("unexpected subtask review: %+v", review.SubTaskResults)
	}
}

func TestUnifiedTaskQueryHasReviewFiltersTasks(t *testing.T) {
	s := newTestSQLiteStorage(t)
	now := time.Now().UTC().Truncate(time.Second)

	if err := s.UpsertUnifiedTask(UnifiedTask{
		ID:        "task-with-review",
		Goal:      "reviewed task",
		Engine:    "plan_execute",
		Backend:   "claude",
		Status:    "done",
		StartedAt: now,
	}); err != nil {
		t.Fatalf("UpsertUnifiedTask(reviewed): %v", err)
	}
	if err := s.UpsertUnifiedSubTask(UnifiedSubTask{
		ID:          "task-with-review:s1",
		TaskID:      "task-with-review",
		Idx:         0,
		Description: "review step",
		Status:      "done",
		StartedAt:   now,
	}); err != nil {
		t.Fatalf("UpsertUnifiedSubTask(reviewed): %v", err)
	}
	if _, err := s.InsertUnifiedReviewResult(UnifiedReviewResult{
		TaskID:        "task-with-review",
		ReviewerModel: "gpt-5.5",
		Verdict:       "pass",
		OverallScore:  95,
		FeedbackText:  "looks good",
		IssueTags:     []string{"clear_goal"},
		CreatedAt:     now,
	}); err != nil {
		t.Fatalf("InsertUnifiedReviewResult(reviewed): %v", err)
	}

	if err := s.UpsertUnifiedTask(UnifiedTask{
		ID:        "task-without-review",
		Goal:      "plain task",
		Engine:    "plan_execute",
		Backend:   "claude",
		Status:    "done",
		StartedAt: now.Add(-time.Minute),
	}); err != nil {
		t.Fatalf("UpsertUnifiedTask(unreviewed): %v", err)
	}

	onlyReviewed, err := s.ListUnifiedTaskGraphs(UnifiedTaskQuery{Limit: 10, HasReview: boolPtr(true)})
	if err != nil {
		t.Fatalf("ListUnifiedTaskGraphs(has review): %v", err)
	}
	if len(onlyReviewed) != 1 || onlyReviewed[0].ID != "task-with-review" {
		t.Fatalf("unexpected reviewed tasks: %+v", onlyReviewed)
	}
	reviewCount, err := s.CountUnifiedTasks(UnifiedTaskQuery{HasReview: boolPtr(true)})
	if err != nil {
		t.Fatalf("CountUnifiedTasks(has review): %v", err)
	}
	if reviewCount != 1 {
		t.Fatalf("CountUnifiedTasks(has review): got %d, want 1", reviewCount)
	}

	onlyUnreviewed, err := s.ListUnifiedTaskGraphs(UnifiedTaskQuery{Limit: 10, HasReview: boolPtr(false)})
	if err != nil {
		t.Fatalf("ListUnifiedTaskGraphs(no review): %v", err)
	}
	if len(onlyUnreviewed) != 1 || onlyUnreviewed[0].ID != "task-without-review" {
		t.Fatalf("unexpected unreviewed tasks: %+v", onlyUnreviewed)
	}
	unreviewedCount, err := s.CountUnifiedTasks(UnifiedTaskQuery{HasReview: boolPtr(false)})
	if err != nil {
		t.Fatalf("CountUnifiedTasks(no review): %v", err)
	}
	if unreviewedCount != 1 {
		t.Fatalf("CountUnifiedTasks(no review): got %d, want 1", unreviewedCount)
	}
}

func TestParseUnifiedTaskQueryHasReview(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/api/tasks?has_review=true", nil)
	query, err := parseUnifiedTaskQuery(req)
	if err != nil {
		t.Fatalf("parseUnifiedTaskQuery(true): %v", err)
	}
	if query.HasReview == nil || !*query.HasReview {
		t.Fatalf("expected has_review=true, got %+v", query.HasReview)
	}

	req = httptest.NewRequest(http.MethodGet, "/api/tasks?has_review=false", nil)
	query, err = parseUnifiedTaskQuery(req)
	if err != nil {
		t.Fatalf("parseUnifiedTaskQuery(false): %v", err)
	}
	if query.HasReview == nil || *query.HasReview {
		t.Fatalf("expected has_review=false, got %+v", query.HasReview)
	}

	req = httptest.NewRequest(http.MethodGet, "/api/tasks?has_review=maybe", nil)
	if _, err := parseUnifiedTaskQuery(req); err == nil {
		t.Fatal("parseUnifiedTaskQuery(invalid): expected error")
	}
}

func boolPtr(v bool) *bool {
	return &v
}

func TestQualityDecompositionStatsAggregateTaskShape(t *testing.T) {
	s := newTestSQLiteStorage(t)
	now := time.Now().UTC().Truncate(time.Second)
	window := QualityWindow{Start: now.Add(-30 * 24 * time.Hour), End: now.Add(time.Hour), Label: "30d"}

	seedQualityTask(t, s, "quality-a", now.Add(-48*time.Hour), []qualitySeedSubTask{
		{ID: "quality-a:s1", Description: "tiny", Model: "", Status: "done", Tools: []string{"Edit", "Bash"}, Score: 60, Tags: []string{"missing_validation"}},
		{ID: "quality-a:s2", Description: strings.Repeat("validated step ", 8), Model: "sonnet", Status: "done", Tools: []string{"Bash"}, Score: 88},
	}, "partial", 74, []string{"missing_validation"})
	seedQualityTask(t, s, "quality-b", now.Add(-24*time.Hour), []qualitySeedSubTask{
		{ID: "quality-b:s1", Description: strings.Repeat("well scoped implementation ", 4), Model: "sonnet", Status: "done", Tools: []string{"Edit", "Bash"}, Score: 95},
		{ID: "quality-b:s2", Description: strings.Repeat("test coverage and validation ", 4), Model: "sonnet", Status: "done", Tools: []string{"Bash"}, Score: 92},
		{ID: "quality-b:s3", Description: strings.Repeat("documentation update ", 4), Model: "sonnet", Status: "done", Tools: []string{"Edit"}, Score: 90},
		{ID: "quality-b:s4", Description: strings.Repeat("final verification ", 4), Model: "sonnet", Status: "done", Tools: []string{"Bash"}, Score: 91},
	}, "pass", 92, []string{"test_gap"})

	stats, err := s.GetQualityDecompositionStats(window)
	if err != nil {
		t.Fatalf("GetQualityDecompositionStats: %v", err)
	}
	if stats.TaskCount != 2 || stats.AvgSubTasks != 3 {
		t.Fatalf("unexpected task shape: count=%d avg=%.1f", stats.TaskCount, stats.AvgSubTasks)
	}
	if stats.GranularityBuckets[0].Count != 1 || stats.GranularityBuckets[1].Count != 1 {
		t.Fatalf("unexpected distribution: %+v", stats.GranularityBuckets)
	}
	if stats.DescriptionBuckets[0].AvgScore != 60 {
		t.Fatalf("short description failure rate: %+v", stats.DescriptionBuckets)
	}
	if len(stats.ToolHintStats) == 0 || stats.ToolHintStats[0].ToolHints == "" {
		t.Fatalf("missing tool hint stats: %+v", stats.ToolHintStats)
	}
}

func TestQualityScoreStatsAndInsights(t *testing.T) {
	s := newTestSQLiteStorage(t)
	now := time.Now().UTC().Truncate(time.Second)
	window := QualityWindow{Start: now.Add(-14 * 24 * time.Hour), End: now.Add(time.Hour), Label: "14d"}

	seedQualityTask(t, s, "commit-deploy-change", now.Add(-72*time.Hour), []qualitySeedSubTask{
		{ID: "commit-deploy-change:s1", Description: "short", Model: "", Status: "done", Tools: []string{"Edit", "Bash"}, Score: 55, Tags: []string{"missing_validation"}},
	}, "partial", 60, []string{"missing_validation"})
	seedQualityTask(t, s, "push-release", now.Add(-48*time.Hour), []qualitySeedSubTask{
		{ID: "push-release:s1", Description: "short", Model: "", Status: "done", Tools: []string{"Bash"}, Score: 62, Tags: []string{"scope_creep"}},
	}, "partial", 65, []string{"scope_creep"})
	seedQualityTask(t, s, "quality-pass", now.Add(-24*time.Hour), []qualitySeedSubTask{
		{ID: "quality-pass:s1", Description: strings.Repeat("clear validated task ", 5), Model: "sonnet", Status: "done", Tools: []string{"Edit", "Bash"}, Score: 95},
	}, "pass", 95, nil)

	stats, err := s.GetQualityScoreStats(window)
	if err != nil {
		t.Fatalf("GetQualityScoreStats: %v", err)
	}
	if stats.ReviewCount != 3 || stats.VerdictDistribution["partial"] != 2 || int(stats.PassRate) != 33 {
		t.Fatalf("unexpected score stats: %+v", stats)
	}
	if len(stats.TopIssueTags) == 0 || stats.TopIssueTags[0].Count == 0 {
		t.Fatalf("missing issue tag stats: %+v", stats.TopIssueTags)
	}

	insights, err := s.GetQualityInsights(window)
	if err != nil {
		t.Fatalf("GetQualityInsights: %v", err)
	}
	if !hasQualityInsight(insights, "risk_verbs_partial_rate") {
		t.Fatalf("expected risk verb insight, got %+v", insights)
	}
	if !hasQualityInsight(insights, "missing_subtask_model") {
		t.Fatalf("expected missing model insight, got %+v", insights)
	}
}

type qualitySeedSubTask struct {
	ID          string
	Description string
	Model       string
	Status      string
	Tools       []string
	Score       int
	Tags        []string
}

func seedQualityTask(t *testing.T, s *SQLiteStorage, id string, startedAt time.Time, subTasks []qualitySeedSubTask, verdict string, score int, tags []string) {
	t.Helper()
	if err := s.UpsertUnifiedTask(UnifiedTask{
		ID:        id,
		Goal:      id,
		Engine:    "plan-execute",
		Backend:   "codex",
		Status:    "done",
		StartedAt: startedAt,
	}); err != nil {
		t.Fatalf("UpsertUnifiedTask(%s): %v", id, err)
	}
	for idx, subTask := range subTasks {
		if err := s.UpsertUnifiedSubTask(UnifiedSubTask{
			ID:          subTask.ID,
			TaskID:      id,
			Idx:         idx,
			Description: subTask.Description,
			Model:       subTask.Model,
			Status:      subTask.Status,
			StartedAt:   startedAt.Add(time.Duration(idx) * time.Minute),
		}); err != nil {
			t.Fatalf("UpsertUnifiedSubTask(%s): %v", subTask.ID, err)
		}
		for toolIdx, tool := range subTask.Tools {
			if err := s.InsertUnifiedToolEvent(UnifiedToolEvent{
				SubTaskID: subTask.ID,
				ToolName:  tool,
				Timestamp: startedAt.Add(time.Duration(toolIdx) * time.Second),
				Status:    "done",
			}); err != nil {
				t.Fatalf("InsertUnifiedToolEvent(%s): %v", subTask.ID, err)
			}
		}
	}
	reviewID, err := s.InsertUnifiedReviewResult(UnifiedReviewResult{
		TaskID:       id,
		Verdict:      verdict,
		OverallScore: score,
		IssueTags:    tags,
		CreatedAt:    startedAt.Add(30 * time.Minute),
	})
	if err != nil {
		t.Fatalf("InsertUnifiedReviewResult(%s): %v", id, err)
	}
	for _, subTask := range subTasks {
		if err := s.InsertUnifiedReviewSubTaskResult(UnifiedReviewSubTaskResult{
			ReviewID:  reviewID,
			SubTaskID: subTask.ID,
			Score:     subTask.Score,
			IssueTags: subTask.Tags,
		}); err != nil {
			t.Fatalf("InsertUnifiedReviewSubTaskResult(%s): %v", subTask.ID, err)
		}
	}
}

func hasQualityInsight(insights []QualityInsight, name string) bool {
	for _, insight := range insights {
		if insight.Name == name {
			return true
		}
	}
	return false
}

func assertCount(t *testing.T, db *sql.DB, table string, want int) {
	t.Helper()
	var got int
	if err := db.QueryRow("SELECT COUNT(*) FROM " + table).Scan(&got); err != nil {
		t.Fatalf("count %s: %v", table, err)
	}
	if got != want {
		t.Fatalf("count %s: got %d, want %d", table, got, want)
	}
}

func newTestI18nManager(t *testing.T) *I18nManager {
	t.Helper()

	i18n, err := NewI18nManager(filepath.Join("..", "..", "locales"), "en")
	if err != nil {
		t.Fatalf("NewI18nManager: %v", err)
	}
	return i18n
}

// A page of tasks loads the children of all its tasks together. Every child
// must still land under its own parent, in the order it had before, and a
// page larger than one batch must lose nothing.
func TestListUnifiedTaskGraphsFilesChildrenUnderTheirOwnTask(t *testing.T) {
	s := newTestSQLiteStorage(t)
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	const tasks = unifiedTaskBatch + 20
	for i := 0; i < tasks; i++ {
		err := s.InsertDecisionLog(DecisionLog{
			Timestamp:     base.Add(time.Duration(i) * time.Minute),
			SessionID:     "sess-batch",
			UserPrompt:    "goal " + strings.Repeat("x", i%3),
			AgentResponse: "done",
			ToolCalls: []ToolExecution{
				{Timestamp: base.Add(time.Duration(i)*time.Minute + time.Second), ToolName: "first", Status: "success"},
				{Timestamp: base.Add(time.Duration(i)*time.Minute + 2*time.Second), ToolName: "second", Status: "success"},
			},
			Outcome: ExecutionOutcome{Success: true, FilesChanged: []string{"a.go", "b.go"}},
		})
		if err != nil {
			t.Fatalf("InsertDecisionLog %d: %v", i, err)
		}
	}

	graphs, err := s.ListUnifiedTaskGraphs(UnifiedTaskQuery{Limit: tasks})
	if err != nil {
		t.Fatalf("ListUnifiedTaskGraphs: %v", err)
	}
	if len(graphs) != tasks {
		t.Fatalf("got %d tasks, want %d", len(graphs), tasks)
	}
	for i, g := range graphs {
		if i > 0 && g.StartedAt.After(graphs[i-1].StartedAt) {
			t.Fatalf("task %d is newer than the one before it", i)
		}
		if g.Reviews == nil || len(g.SubTasks) != 1 {
			t.Fatalf("task %s: %d sub-tasks, reviews nil %v", g.ID, len(g.SubTasks), g.Reviews == nil)
		}
		sub := g.SubTasks[0]
		if sub.TaskID != g.ID {
			t.Fatalf("task %s holds a sub-task of %s", g.ID, sub.TaskID)
		}
		if len(sub.ToolEvents) != 2 || sub.ToolEvents[0].ToolName != "first" || sub.ToolEvents[1].ToolName != "second" {
			t.Fatalf("task %s: tool events %+v", g.ID, sub.ToolEvents)
		}
		for _, e := range sub.ToolEvents {
			if e.SubTaskID != sub.ID {
				t.Fatalf("sub-task %s holds an event of %s", sub.ID, e.SubTaskID)
			}
		}
		if len(sub.Artifacts) != 2 || sub.Artifacts[0].Path != "a.go" || sub.Artifacts[0].SubTaskID != sub.ID {
			t.Fatalf("task %s: artifacts %+v", g.ID, sub.Artifacts)
		}
	}
}

// A summary cuts the long texts and leaves the tool inputs out. Everything
// a list counts or names is still there.
func TestListUnifiedTaskGraphsSummary(t *testing.T) {
	s := newTestSQLiteStorage(t)
	long := strings.Repeat("字", unifiedTaskSummaryRunes+50)
	err := s.InsertDecisionLog(DecisionLog{
		Timestamp:     time.Now().UTC().Truncate(time.Second),
		SessionID:     "sess-summary",
		UserPrompt:    long,
		AgentResponse: long,
		ToolCalls: []ToolExecution{{
			Timestamp: time.Now().UTC(), ToolName: "bash", Status: "success",
			Input: map[string]interface{}{"cmd": strings.Repeat("y", 5000)},
		}},
		Outcome: ExecutionOutcome{Success: true, FilesChanged: []string{"a.go"}},
	})
	if err != nil {
		t.Fatalf("InsertDecisionLog: %v", err)
	}

	full, err := s.ListUnifiedTaskGraphs(UnifiedTaskQuery{Limit: 1})
	if err != nil || len(full) != 1 {
		t.Fatalf("full: %v, %d tasks", err, len(full))
	}
	if full[0].Goal != long || !strings.Contains(full[0].SubTasks[0].ToolEvents[0].InputJSON, "yyyy") {
		t.Fatal("the full view lost text")
	}

	sum, err := s.ListUnifiedTaskGraphs(UnifiedTaskQuery{Limit: 1, Summary: true})
	if err != nil || len(sum) != 1 {
		t.Fatalf("summary: %v, %d tasks", err, len(sum))
	}
	want := strings.Repeat("字", unifiedTaskSummaryRunes) + "…"
	sub := sum[0].SubTasks[0]
	if sum[0].Goal != want || sub.ResultText != want {
		t.Fatalf("summary texts are %d and %d runes long", len([]rune(sum[0].Goal)), len([]rune(sub.ResultText)))
	}
	if len(sub.ToolEvents) != 1 || len(sub.Artifacts) != 1 {
		t.Fatalf("summary: %d events, %d artifacts", len(sub.ToolEvents), len(sub.Artifacts))
	}
	e := sub.ToolEvents[0]
	if e.ToolName != "bash" || e.Status != "success" || e.InputJSON != "" || e.SubTaskID != "" || sub.Artifacts[0].SubTaskID != "" {
		t.Fatalf("summary event %+v, artifact %+v", e, sub.Artifacts[0])
	}

	req := httptest.NewRequest(http.MethodGet, "/api/tasks?view=summary", nil)
	if q, err := parseUnifiedTaskQuery(req); err != nil || !q.Summary {
		t.Fatalf("view=summary: %+v, %v", q, err)
	}
	req = httptest.NewRequest(http.MethodGet, "/api/tasks", nil)
	if q, err := parseUnifiedTaskQuery(req); err != nil || q.Summary {
		t.Fatalf("no view: %+v, %v", q, err)
	}
}

func TestDeleteDecisionLogsBySessionIDKeepsOtherSessions(t *testing.T) {
	s := newTestSQLiteStorage(t)
	now := time.Now().UTC().Truncate(time.Second)

	// "sessAx" would match the pattern "sess_x" under LIKE; "sess_x2" shares the prefix.
	sessions := []string{"sess_x", "sessAx", "sess_x2", "sess_"}
	for _, session := range sessions {
		for turn := 0; turn < 2; turn++ {
			id := unifiedDecisionTaskID(DecisionLog{SessionID: session, Timestamp: now.Add(time.Duration(turn) * time.Second)})
			if err := s.UpsertUnifiedTask(UnifiedTask{ID: id, Goal: session, Engine: "direct", Backend: "codex", Status: "done", StartedAt: now}); err != nil {
				t.Fatalf("UpsertUnifiedTask %s: %v", id, err)
			}
		}
	}

	if err := s.DeleteDecisionLogsBySessionID("sess_x"); err != nil {
		t.Fatalf("DeleteDecisionLogsBySessionID: %v", err)
	}

	rows, err := s.db.Query(`SELECT goal, COUNT(*) FROM tasks GROUP BY goal`)
	if err != nil {
		t.Fatalf("query tasks: %v", err)
	}
	defer rows.Close()
	left := map[string]int{}
	for rows.Next() {
		var goal string
		var n int
		if err := rows.Scan(&goal, &n); err != nil {
			t.Fatalf("scan: %v", err)
		}
		left[goal] = n
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows: %v", err)
	}
	if len(left) != 3 || left["sessAx"] != 2 || left["sess_x2"] != 2 || left["sess_"] != 2 {
		t.Fatalf("only sess_x should be gone, left: %v", left)
	}
}

func TestDeleteDecisionTasksUsesPrimaryKey(t *testing.T) {
	s := newTestSQLiteStorage(t)
	lower, upper := decisionTaskIDRange("sess-plan")

	rows, err := s.db.Query(`EXPLAIN QUERY PLAN `+deleteDecisionTasksSQL, lower, upper)
	if err != nil {
		t.Fatalf("explain: %v", err)
	}
	defer rows.Close()
	var plan []string
	for rows.Next() {
		var id, parent, notUsed int
		var detail string
		if err := rows.Scan(&id, &parent, &notUsed, &detail); err != nil {
			t.Fatalf("scan: %v", err)
		}
		plan = append(plan, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows: %v", err)
	}
	if len(plan) == 0 {
		t.Fatal("no query plan")
	}
	// Cascades may add lines for child tables; the tasks table itself must be searched, not scanned.
	for _, detail := range plan {
		if strings.HasPrefix(detail, "SCAN tasks") {
			t.Fatalf("delete scans the tasks table: %v", plan)
		}
	}
	if !strings.Contains(strings.Join(plan, "\n"), "SEARCH tasks USING") {
		t.Fatalf("delete does not search tasks by index: %v", plan)
	}
}
