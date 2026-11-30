package repo

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// gapCategories are docs/gaps.md's "Why it is open" categories, in the
// order of its Counts table's columns after Gaps.
var gapCategories = []string{"not built yet", "no emulator support", "not documented by Google", "needs live GCP"}

// gapCategory is the category a row's "Why open" cell starts with: the
// category's words, then the cell's end or a space, colon, semicolon or
// comma before the row's own detail. -1 is none.
func gapCategory(why string) int {
	for i, c := range gapCategories {
		if why == c {
			return i
		}
		if strings.HasPrefix(why, c) && strings.ContainsRune(" :;,", rune(why[len(c)])) {
			return i
		}
	}
	return -1
}

// gapCells splits a Markdown table row into its trimmed cells (an escaped
// \| stays in its cell).
func gapCells(row string) []string {
	row = strings.TrimSpace(row)
	row = strings.TrimSuffix(strings.TrimPrefix(row, "|"), "|")
	var cells []string
	var b strings.Builder
	for i := 0; i < len(row); i++ {
		if row[i] == '\\' && i+1 < len(row) && row[i+1] == '|' {
			b.WriteString(`\|`)
			i++
			continue
		}
		if row[i] == '|' {
			cells = append(cells, strings.TrimSpace(b.String()))
			b.Reset()
			continue
		}
		b.WriteByte(row[i])
	}
	return append(cells, strings.TrimSpace(b.String()))
}

// TestGapCountsMatchTheirSections: docs/gaps.md's Counts table has a row
// for every section, in the sections' order, whose counts are that
// section's gap rows, by the category their "Why open" cell starts with,
// and a Total row that adds them up. Every gap row's "Why open" starts
// with one of the page's four categories, and every row of a section is in
// its gap table (a blank line once cut a Cloud Tasks row out of it, leaving
// it under Pub/Sub as a paragraph). The Counts table was kept by
// hand and drifted (Landing 173: BigQuery listed 27 gaps where its section
// had 29, AlloyDB 12 where it had 14, and Database Migration Service had
// no row).
func TestGapCountsMatchTheirSections(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "docs", "gaps.md"))
	if err != nil {
		t.Fatal(err)
	}
	type counts struct {
		name string
		n    [5]int // gaps, then one per category
	}
	var sections []*counts
	summary := map[string][5]int{}
	var summaryOrder []string
	var total *[5]int
	var cur *counts
	inCounts, inGapTable := false, false
	num := regexp.MustCompile(`^\**(\d+)\**$`)
	for i, line := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(line, "## ") {
			name := strings.TrimPrefix(line, "## ")
			inCounts, inGapTable, cur = name == "Counts", false, nil
			if name != "Counts" && name != "Excluded on purpose" {
				cur = &counts{name: name}
				sections = append(sections, cur)
			}
			continue
		}
		if !strings.HasPrefix(line, "|") {
			inGapTable = false
			continue
		}
		cells := gapCells(line)
		if strings.HasPrefix(line, "|---") || cells[0] == "Service" {
			continue
		}
		if inCounts {
			if len(cells) != 6 {
				t.Errorf("gaps.md:%d: a Counts row has %d cells; want 6", i+1, len(cells))
				continue
			}
			var n [5]int
			for j := 1; j < 6; j++ {
				m := num.FindStringSubmatch(cells[j])
				if m == nil {
					t.Errorf("gaps.md:%d: %q is not a count", i+1, cells[j])
					continue
				}
				fmt.Sscan(m[1], &n[j-1])
			}
			if strings.Trim(cells[0], "*") == "Total" {
				total = &n
				continue
			}
			summary[cells[0]] = n
			summaryOrder = append(summaryOrder, cells[0])
			continue
		}
		if cur == nil {
			continue
		}
		if len(cells) == 3 && cells[0] == "Gap" && cells[1] == "Why open" {
			inGapTable = true
			continue
		}
		if !inGapTable {
			// A row a blank line has cut from its table, which Markdown
			// shows as a paragraph, not a gap.
			t.Errorf("gaps.md:%d (%s): a table row outside a Gap | Why open | Size table", i+1, cur.name)
			continue
		}
		c := gapCategory(cells[len(cells)-2])
		if c < 0 {
			t.Errorf("gaps.md:%d (%s): its Why open, %q, starts with none of %q", i+1, cur.name, cells[len(cells)-2], gapCategories)
			continue
		}
		cur.n[0]++
		cur.n[c+1]++
	}
	var want [5]int
	var order []string
	for _, s := range sections {
		order = append(order, s.name)
		for j := range want {
			want[j] += s.n[j]
		}
		got, ok := summary[s.name]
		if !ok {
			t.Errorf("gaps.md's Counts table has no row for the section %q; want | %s | %d | %d | %d | %d | %d |", s.name, s.name, s.n[0], s.n[1], s.n[2], s.n[3], s.n[4])
			continue
		}
		if got != s.n {
			t.Errorf("gaps.md's Counts row for %q is %v; its section's rows count %v", s.name, got, s.n)
		}
	}
	for _, n := range summaryOrder {
		if !strings.Contains("\x00"+strings.Join(order, "\x00")+"\x00", "\x00"+n+"\x00") {
			t.Errorf("gaps.md's Counts table has a row for %q, which is no section", n)
		}
	}
	if strings.Join(summaryOrder, "\x00") != strings.Join(order, "\x00") && len(summaryOrder) == len(order) {
		t.Errorf("gaps.md's Counts rows are in the order %q; want the sections' %q", summaryOrder, order)
	}
	if total == nil {
		t.Error("gaps.md's Counts table has no Total row")
	} else if *total != want {
		t.Errorf("gaps.md's Total is %v; the sections add up to %v", *total, want)
	}
}
