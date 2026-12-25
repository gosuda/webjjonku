// Package scoreboard measures how well a person can find, understand, and safely change
// everything in the control panel. It writes docs/gui-scoreboard.md.
package scoreboard

import (
	"encoding/json"
	"flag"
	"fmt"
	"math"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
)

var rewrite = flag.Bool("update", false, "write the measured scores to docs/gui-scoreboard.md")

const (
	boardFile  = "../../../docs/gui-scoreboard.md"
	reviewFile = "../../../docs/gui-review.json"
)

// row is one line of the board. Its points are shared equally by its checks.
type row struct {
	id, title string
	points    float64
	what      string // what the checks do, for the reader of the board
	run       func(*scorer)
	review    string // the name in the review file, if a person decides
}

var areas = []struct {
	name string
	rows []row
}{
	{"A. Everything can be set", []row{
		{id: "A1", title: "Settings coverage", points: 14, run: rowSettings, what: "each value of config.json changes on the disk after an edit in the panel"},
		{id: "A2", title: "`config` commands", points: 6, run: rowConfigCommands, what: "each `webjjonku config` command has a control that works, and the panel shows what `config show` prints"},
		{id: "A3", title: "Other commands", points: 10, run: rowCommands, what: "`up`, `down`, `serve`, `status`, `rotate-link`, `revoke`, `doctor`, `failures`, and `update` have the same effect from the panel"},
	}},
	{"B. Things are easy to find", []row{
		{id: "B1", title: "Clicks", points: 8, run: rowClicks, what: "each setting is ready to use after at most 3 clicks from the first page"},
		{id: "B2", title: "Search by name", points: 7, run: rowSearchByName, what: "the English name, the Korean name, the command, and the config.json path find each setting"},
		{id: "B3", title: "Search by need", points: 5, run: rowSearchByNeed, what: "24 everyday phrases find the right setting"},
		{id: "B4", title: "Your review: finding", points: 5, review: "finding", what: "you say that you find what you look for"},
	}},
	{"C. The words are clear", []row{
		{id: "C1", title: "Label and help", points: 4, run: rowTexts, what: "each setting has a name and an explanation in both languages, and no sentence lacks Korean"},
		{id: "C2", title: "Plain words", points: 3, run: rowPlainWords, what: "names and explanations are short, and hold no term from the list of program terms"},
		{id: "C3", title: "Errors", points: 3, run: rowErrors, what: "each error says in both languages what to do next"},
		{id: "C4", title: "Your review: wording", points: 10, review: "wording", what: "you say that the words are clear"},
	}},
	{"D. Changes are safe", []row{
		{id: "D1", title: "Risk confirmation", points: 4, run: rowRisks, what: "each change that opens access asks first, and Cancel changes nothing"},
		{id: "D2", title: "Invalid input", points: 3, run: rowInvalid, what: "each bad value shows an error at its field and never reaches the disk"},
		{id: "D3", title: "Save feedback", points: 3, run: rowUndo, what: "each save says so, and Undo brings the earlier value back"},
		{id: "D4", title: "Restart notice", points: 3, run: rowRestart, what: "each change that needs a restart is listed, a restart applies it, and a restart that cannot work is refused"},
		{id: "D5", title: "Secrets hidden", points: 2, run: rowSecrets, what: "no secret is on the page before you ask for it"},
	}},
	{"E. It works for every person and computer", []row{
		{id: "E1", title: "Keyboard", points: 4, run: rowKeyboard, what: "the Tab key reaches every control, and each kind of control works without a mouse"},
		{id: "E2", title: "Names", points: 2, run: rowNames, what: "a screen reader can name every control in both languages (macOS and Windows)"},
		{id: "E3", title: "Sizes", points: 2, run: rowSizes, what: "each page and each dialog fits in a small, a medium, and a wide window that is low, in both languages"},
		{id: "E4", title: "Platforms", points: 2, run: rowPlatforms, what: "the program builds without cgo for Windows, macOS, Linux, and the browser"},
	}},
}

// scorer counts the checks of one row.
type scorer struct {
	t             *testing.T
	mu            sync.Mutex
	passed, total int
	failed        []string
}

// check runs one check together with the others. It passes only if nothing in it fails,
// including its cleanup, and if it is not skipped.
func (s *scorer) check(name string, run func(t *testing.T)) {
	s.t.Run(name, func(t *testing.T) {
		t.Parallel()
		t.Cleanup(func() {
			s.mu.Lock()
			defer s.mu.Unlock()
			s.total++
			if t.Failed() || t.Skipped() {
				s.failed = append(s.failed, name)
			} else {
				s.passed++
			}
		})
		run(t)
	})
}

// score rounds down to one decimal, so that a row is full only if every check passes.
func (s *scorer) score(points float64) float64 {
	if s.total == 0 {
		return 0
	}
	return math.Floor(points*float64(s.passed)/float64(s.total)*10) / 10
}

func TestScoreboard(t *testing.T) {
	results := map[string]*scorer{}
	t.Run("rows", func(t *testing.T) {
		for _, area := range areas {
			for _, r := range area.rows {
				if r.run == nil {
					continue
				}
				s := &scorer{}
				results[r.id] = s
				t.Run(r.id, func(t *testing.T) {
					t.Parallel()
					s.t = t
					r.run(s)
				})
			}
		}
	})
	if f := flag.Lookup("test.run"); f.Value.String() != "" || flag.Lookup("test.skip").Value.String() != "" {
		return // only a part of the rows ran
	}
	board := write(t, results)
	if *rewrite {
		if err := os.WriteFile(boardFile, []byte(board), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	saved, err := os.ReadFile(boardFile)
	if err != nil || strings.ReplaceAll(string(saved), "\r\n", "\n") != board {
		t.Errorf("docs/gui-scoreboard.md does not match the measurement (%v). Run: go test ./internal/scoreboard -update\n%s", err, board)
	}
}

func write(t *testing.T, results map[string]*scorer) string {
	t.Helper()
	var approved map[string]struct {
		Approved bool `json:"approved"`
	}
	if data, err := os.ReadFile(reviewFile); err != nil {
		t.Fatal(err)
	} else if err := json.Unmarshal(data, &approved); err != nil {
		t.Fatal(err)
	}
	var rows, open strings.Builder
	var measured, measurable, given, givable float64
	for _, area := range areas {
		fmt.Fprintf(&rows, "\n## %s\n\n| Row | Score | Checks | What is checked |\n| --- | --- | --- | --- |\n", area.name)
		for _, r := range area.rows {
			var got float64
			checks := "your decision"
			if r.review != "" {
				givable += r.points
				if approved[r.review].Approved {
					got = r.points
				}
				given += got
			} else {
				s := results[r.id]
				got, checks = s.score(r.points), fmt.Sprintf("%d of %d", s.passed, s.total)
				measurable += r.points
				measured += got
				slices.Sort(s.failed)
				for _, name := range s.failed {
					fmt.Fprintf(&open, "- %s %s: `%s`\n", r.id, r.title, name)
				}
			}
			fmt.Fprintf(&rows, "| %s %s | %g / %g | %s | %s |\n", r.id, r.title, got, r.points, checks, r.what)
		}
	}
	if open.Len() == 0 {
		open.WriteString("Every automatic check passes.\n")
	}
	return fmt.Sprintf(`# Control panel scoreboard

**%g of %g points.** Tests measured %g of %g. A person gave %g of %g.

This file is written by a test that uses the real panel with a real Hub and real files:
%s in the directory %s. Do not edit it by hand.
The points for your review change only in [gui-review.json](gui-review.json), and only after a person decided.
%s
## Checks that do not pass

%s`, measured+given, measurable+givable, measured, measurable, given, givable,
		"`go test ./internal/scoreboard -update`", "`gui`", rows.String(), open.String())
}
