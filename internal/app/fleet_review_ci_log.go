package app

import (
	"regexp"
	"strings"
)

// Reading a job log for "did this test run and pass" (issue #315).
//
// Only a line in which a test runner reports a result counts. A name that
// merely appears — in the echoed command, a file listing, a grep hit — is no
// evidence, and one failed or skipped report of the name outweighs every pass.
// A runner whose format is not listed here is read as "did not run". The
// formats are documented in docs/FLEET_REVIEW.md.

var (
	fleetCITimestampRE = regexp.MustCompile(`^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(\.\d+)?Z ?`)
	fleetCIAnsiRE      = regexp.MustCompile("\x1b\\[[0-9;]*[A-Za-z]")

	fleetCIGoRE       = regexp.MustCompile(`^\s*--- (PASS|FAIL|SKIP): (\S+)( \(\d+(\.\d+)?s\))?$`)
	fleetCIXCTestRE   = regexp.MustCompile(`^\s*Test Case '(?:-\[(\S+) (\w+)\]|([\w.]+))' (passed|failed|skipped)\b`)
	fleetCISwiftRE    = regexp.MustCompile(`^\s*\S+\s+Test (\w+\(\)|"[^"]+")\s+(?:with \d+ test cases )?(passed|failed|skipped)\b`)
	fleetCIPytestRE   = regexp.MustCompile(`^(?:\[gw\d+\]\s+\[\s*\d+%\]\s+)?(\S+::\S.*?) (PASSED|FAILED|SKIPPED|ERROR|XFAIL|XPASS)\b`)
	fleetCIPytestSum  = regexp.MustCompile(`^(?:\[gw\d+\]\s+\[\s*\d+%\]\s+)?(PASSED|FAILED|SKIPPED|ERROR|XFAIL|XPASS) (\S+::\S+)`)
	fleetCIUnittestRE = regexp.MustCompile(`^(test\w*) \(([\w.]+)\) \.\.\. (ok|FAIL|ERROR|skipped\b.*|expected failure|unexpected success)$`)
	fleetCITapRE      = regexp.MustCompile(`^\s*(not )?ok \d+ - (.*?)(\s+#\s*(?i:skip|todo)\b.*)?$`)
	fleetCICargoRE    = regexp.MustCompile(`^test (\S+)(?: - should panic)? \.\.\. (ok|FAILED|ignored\b.*)$`)
	fleetCIGradleRE   = regexp.MustCompile(`^\s*(\S+) > (.+?) (PASSED|FAILED|SKIPPED)$`)
	fleetCIMarkRE     = regexp.MustCompile(`^\s*([✓✔√✘✕✗×↓○❯])\s+(.+)$`)
	// Playwright's list reporter marks a skipped test with a dash.
	fleetCIDashRE     = regexp.MustCompile(`^\s*-\s+\d+\s+(.*›.*)$`)
	fleetCIDurationRE = regexp.MustCompile(`\s+(\(\d+(\.\d+)?\s*(ms|s|m)\)|\d+(\.\d+)?\s*(ms|s|m))$`)
	fleetCIFileRE     = regexp.MustCompile(`^(.*\S)\s+\((\d+) tests?( \|[^)]*)?\)$`)
	// A project's own script: "PASS name", "PASS name: details" and
	// "ok   35.5s  name", from the first column only.
	fleetCIScriptRE  = regexp.MustCompile(`^(PASS|FAIL|SKIP):?\s+(.+)$`)
	fleetCITimedOkRE = regexp.MustCompile(`^(ok|not ok|FAIL|SKIP)\s+\d+(\.\d+)?s\s+(.+)$`)
)

// fleetCIOutput is a job log without what is not output: timestamps, colours,
// and the commands and environment GitHub Actions echoes before each step.
func fleetCIOutput(logText string) []string {
	var out []string
	echo := false
	for _, line := range strings.Split(strings.TrimPrefix(logText, "\ufeff"), "\n") {
		line = fleetCITimestampRE.ReplaceAllString(strings.TrimRight(strings.TrimPrefix(line, "\ufeff"), "\r"), "")
		switch {
		case strings.HasPrefix(line, "##[group]Run "):
			echo = true
		case strings.HasPrefix(line, "##[endgroup]"):
			echo = false
		case echo, strings.HasPrefix(line, "\x1b[36;1m"):
		default:
			out = append(out, fleetCIAnsiRE.ReplaceAllString(line, ""))
		}
	}
	return out
}

// fleetCIResult reads one line: the names it reports a result for, and
// whether that result is a pass. No names means the line reports nothing.
func fleetCIResult(line string) (names []string, passed bool) {
	if m := fleetCIGoRE.FindStringSubmatch(line); m != nil {
		if m[1] == "PASS" {
			if m[3] == "" {
				return nil, false
			}
			return []string{m[2]}, true
		}
		// A subtest that failed or was skipped taints its parents too.
		for name := m[2]; ; {
			names = append(names, name)
			i := strings.LastIndex(name, "/")
			if i < 0 {
				return names, false
			}
			name = name[:i]
		}
	}
	if m := fleetCIXCTestRE.FindStringSubmatch(line); m != nil {
		class, method := m[1], m[2]
		if m[3] != "" { // Linux: 'Class.method'
			i := strings.LastIndex(m[3], ".")
			if i < 0 {
				return nil, false
			}
			class, method = m[3][:i], m[3][i+1:]
		}
		short := class[strings.LastIndex(class, ".")+1:]
		return []string{method, short + "." + method, class + "." + method}, m[4] == "passed"
	}
	if m := fleetCISwiftRE.FindStringSubmatch(line); m != nil {
		name := strings.Trim(m[1], `"`)
		return []string{name, strings.TrimSuffix(name, "()")}, m[2] == "passed"
	}
	pytest := func(id, result string) ([]string, bool) {
		ids := []string{id}
		// A failed or skipped case taints the parametrized test as a whole.
		if base, _, ok := strings.Cut(id, "["); ok && result != "PASSED" {
			ids = append(ids, base)
		}
		for _, n := range ids {
			names = append(names, n, n[strings.LastIndex(n, "::")+2:])
		}
		return names, result == "PASSED"
	}
	if m := fleetCIPytestRE.FindStringSubmatch(line); m != nil {
		return pytest(m[1], m[2])
	}
	if m := fleetCIPytestSum.FindStringSubmatch(line); m != nil {
		return pytest(m[2], m[1])
	}
	if m := fleetCIUnittestRE.FindStringSubmatch(line); m != nil {
		full := m[2]
		if !strings.HasSuffix(full, "."+m[1]) {
			full += "." + m[1]
		}
		return []string{m[1], full}, m[3] == "ok"
	}
	if m := fleetCITapRE.FindStringSubmatch(line); m != nil {
		return []string{m[2]}, m[1] == "" && m[3] == ""
	}
	if m := fleetCICargoRE.FindStringSubmatch(line); m != nil {
		names = []string{m[1]}
		if i := strings.LastIndex(m[1], "::"); i >= 0 {
			names = append(names, m[1][i+2:])
		}
		return names, m[2] == "ok"
	}
	if m := fleetCIGradleRE.FindStringSubmatch(line); m != nil {
		method := strings.TrimSuffix(m[2], "()")
		return []string{m[2], method, m[1] + "." + method, m[1] + " > " + m[2]}, m[3] == "PASSED"
	}
	// titled is a "suite > test" or "file › test" line: the whole title or
	// the test's own.
	titled := func(title string) []string {
		title = fleetCIDurationRE.ReplaceAllString(strings.TrimSpace(title), "")
		out := []string{title}
		for _, sep := range []string{" > ", " › "} {
			if i := strings.LastIndex(title, sep); i >= 0 {
				out = append(out, title[i+len(sep):])
			}
		}
		return out
	}
	if m := fleetCIMarkRE.FindStringSubmatch(line); m != nil {
		passed = strings.Contains("✓✔√", m[1])
		title := fleetCIDurationRE.ReplaceAllString(strings.TrimSpace(m[2]), "")
		// Vitest's line for a whole file: it passes only if nothing in it
		// was skipped or failed.
		if f := fleetCIFileRE.FindStringSubmatch(title); f != nil {
			return []string{f[1]}, passed && f[2] != "0" && f[3] == ""
		}
		return titled(title), passed
	}
	if m := fleetCIDashRE.FindStringSubmatch(line); m != nil {
		return titled(m[1]), false
	}
	if m := fleetCITimedOkRE.FindStringSubmatch(line); m != nil {
		return []string{m[3]}, m[1] == "ok"
	}
	if m := fleetCIScriptRE.FindStringSubmatch(line); m != nil {
		head, _, _ := strings.Cut(m[2], ": ")
		return []string{m[2], head}, m[1] == "PASS"
	}
	return nil, false
}

// fleetCITestRan reports whether a successful job shows test as run and
// passed: a test runner says so in the log, or the job has a successful step
// of exactly that name. Either way the log must not report it failed or
// skipped. A step counts only for a descriptive name of several words: a
// test's identifier needs the runner's own report, and "Run <command>", the
// name GitHub gives an unnamed step, is only the command.
func fleetCITestRan(test string, steps []fleetCIStep, logText string) bool {
	test = strings.TrimSpace(test)
	if test == "" {
		return false
	}
	reported := false
	for _, line := range fleetCIOutput(logText) {
		names, passed := fleetCIResult(line)
		for _, n := range names {
			if n != test {
				continue
			}
			if !passed {
				return false
			}
			reported = true
		}
	}
	named := false
	if strings.Contains(test, " ") && !strings.HasPrefix(test, "Run ") {
		for _, s := range steps {
			if s.Name != test {
				continue
			}
			if s.Conclusion != "success" {
				return false
			}
			named = true
		}
	}
	return reported || named
}
