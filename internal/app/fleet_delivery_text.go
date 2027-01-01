package app

import (
	"strconv"
	"strings"
)

// renderFleetDelivery words a delivery summary for a Telegram message. The
// same summary feeds the web page, so the two say the same thing.
func renderFleetDelivery(loc func(string, map[string]string) string, d fleetDelivery, detailsURL string) string {
	var lines []string

	if d.DiffKnown {
		lines = append(lines, loc("fleet_result_changes", map[string]string{
			"{files}": strconv.Itoa(d.Files + d.Untracked), "{ins}": strconv.Itoa(d.Insertions), "{del}": strconv.Itoa(d.Deletions),
		}))
	}

	passed, total := 0, len(d.Checks)
	for _, c := range d.Checks {
		if c.Passed {
			passed++
		}
	}
	counts := map[string]string{"{passed}": strconv.Itoa(passed), "{total}": strconv.Itoa(total), "{run}": strconv.Itoa(d.ChecksRun)}
	switch {
	case d.Verification == deliveryVerifyPassed || d.Verification == deliveryVerifyFailed:
		lines = append(lines, loc("fleet_dv_verify_"+d.Verification, counts))
	default:
		lines = append(lines, loc("fleet_dv_verify_"+d.Verification, nil))
	}
	if d.Verification == deliveryVerifyPassed || d.Verification == deliveryVerifyFailed {
		lines = append(lines, loc("fleet_dv_verify_source", nil))
	}
	if d.ChecksPrevious && total > 0 {
		lines = append(lines, loc("fleet_dv_verify_previous", counts))
	}
	for _, c := range d.Checks {
		mark := "✅"
		if !c.Passed {
			mark = "❌"
		}
		lines = append(lines, "  "+mark+" "+fleetClip(firstNonEmpty(c.Command, c.Name), 80))
	}

	if line := fleetItemsProgress(loc, d.Accept); line != "" {
		lines = append(lines, line)
	}

	if d.StopReason != "" {
		lines = append(lines, loc("fleet_dv_stop", map[string]string{"{reason}": fleetClip(firstLineOf(d.StopReason), 300)}))
	}
	if d.Note != "" {
		lines = append(lines, loc("fleet_dv_note", map[string]string{"{note}": fleetClip(d.Note, 700)}))
	}
	section := func(header string, items []fleetDeliveryItem) {
		if len(items) == 0 {
			return
		}
		lines = append(lines, loc(header, nil))
		for _, it := range items {
			lines = append(lines, "• "+loc("fleet_dv_item_"+it.Code, map[string]string{"{detail}": fleetClip(firstLineOf(it.Detail), 120)}))
		}
	}
	section("fleet_dv_completed", d.Completed)
	section("fleet_dv_pending", d.Pending)
	section("fleet_dv_limits", d.Limits)

	if d.PRURL != "" {
		lines = append(lines, "🔗 "+d.PRURL)
	}
	if detailsURL != "" {
		lines = append(lines, loc("fleet_dv_details", map[string]string{"{url}": detailsURL}))
	}
	if d.Next == deliveryNextDecideItems {
		lines = append(lines, fleetItemsNext(loc, d.TaskID, d.Accept, detailsURL))
	} else if d.Next != "" {
		lines = append(lines, loc("fleet_dv_next_"+d.Next, nil))
	}
	return strings.Join(lines, "\n")
}

// fleetItemsProgress says how many acceptance items are approved, or "" for a
// task without any.
func fleetItemsProgress(loc func(string, map[string]string) string, st acceptState) string {
	approved, total := st.Counts()
	if !st.Structured || total == 0 {
		return ""
	}
	return loc("fleet_dv_items_progress", map[string]string{
		"{approved}": strconv.Itoa(approved), "{total}": strconv.Itoa(total),
	})
}

// fleetItemsNext says that acceptance items hold the task back and where to
// decide them. They are decided on the dashboard; with no dashboard address
// configured it names the task to open there.
func fleetItemsNext(loc func(string, map[string]string) string, taskID string, st acceptState, detailsURL string) string {
	approved, total := st.Counts()
	where := loc("fleet_dv_items_where", map[string]string{"{id}": taskID})
	if detailsURL != "" {
		where = loc("fleet_dv_items_link", map[string]string{"{url}": detailsURL})
	}
	return loc("fleet_dv_next_decide_items", map[string]string{"{open}": strconv.Itoa(total - approved)}) + "\n" + where
}
