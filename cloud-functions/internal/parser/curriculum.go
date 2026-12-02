package parser

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"hash"
	"io"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/net/html"

	"xykcb-server/internal/model"
)

var (
	reParens               = regexp.MustCompile(`\(.*?\)|（.*?）`)
	reBrackets             = regexp.MustCompile(`【.*?】`)
	reBracketSec           = regexp.MustCompile(`\[[^\]]*\]`)
	reRange                = regexp.MustCompile(`^(\d+)\s*-\s*(\d+)$`)
	reDecimalInt           = regexp.MustCompile(`^\+?\d+$`)
	reSections             = regexp.MustCompile(`\[([0-9,，、;；\-～~—–\s]+)小?节\]`)
	reCalWeek              = regexp.MustCompile(`^(?:第\s*)?(\d+)\s*(?:周)?$`)
	reCalDateZH            = regexp.MustCompile(`(\d{4})年(\d{1,2})月(\d{1,2})日?`)
	reCalDateISO           = regexp.MustCompile(`(\d{4})[-/](\d{1,2})[-/](\d{1,2})`)
	replacerWeekSeparators = strings.NewReplacer("，", ",", "、", ",", ";", ",", "；", ",", "～", "-", "~", "-", "—", "-", "–", "-")
)

// ParseCompactClassTime parses Qiangzhi mobile classTime strings like "10102" into weekday and sections.
func ParseCompactClassTime(value string) (weekday int, sections []int) {
	v := strings.TrimSpace(value)
	if len(v) < 3 {
		return 0, nil
	}
	day, err := strconv.Atoi(v[:1])
	if err != nil || day < 1 || day > 7 {
		return 0, nil
	}
	for i := 1; i+1 < len(v); i += 2 {
		sec, err := strconv.Atoi(v[i : i+2])
		if err == nil && sec > 0 {
			sections = append(sections, sec)
		}
	}
	return day, UniqueSortedInts(sections)
}

// ParseWeekList parses comma-separated decimal week numbers (e.g. "1,2,3,4").
func ParseWeekList(raw string) []int {
	var out []int
	for _, part := range strings.Split(raw, ",") {
		trimmed := strings.TrimSpace(part)
		if !reDecimalInt.MatchString(trimmed) {
			continue
		}
		n, err := strconv.Atoi(trimmed)
		if err == nil && n > 0 && n <= 1000 {
			out = append(out, n)
		}
	}
	return UniqueSortedInts(out)
}

// ParseWeeks parses Qiangzhi week expressions like "1-5,7-11(单周)" or "1-5(周),7-11(单周)".
// Explicit unit markers reset group parity; right-to-left propagation applies parity only to ranges.
func ParseWeeks(raw string) []int {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil
	}
	s = reBracketSec.ReplaceAllString(s, "")
	s = reBrackets.ReplaceAllString(s, "")
	s = strings.ReplaceAll(s, "（", "(")
	s = strings.ReplaceAll(s, "）", ")")
	s = replacerWeekSeparators.Replace(s)

	type weekSeg struct {
		numbers []int
		isRange bool
		odd     bool
		even    bool
		hasUnit bool
	}

	rawParts := strings.Split(s, ",")
	parsed := make([]weekSeg, 0, len(rawParts))
	for _, part := range rawParts {
		seg := strings.TrimSpace(part)
		if seg == "" {
			continue
		}
		odd := strings.Contains(seg, "单")
		even := strings.Contains(seg, "双")
		hasUnit := odd || even || strings.Contains(seg, "周")

		numeric := reParens.ReplaceAllString(seg, "")
		numeric = strings.ReplaceAll(numeric, "第", "")
		numeric = strings.ReplaceAll(numeric, "周", "")
		numeric = strings.TrimSpace(numeric)

		if m := reRange.FindStringSubmatch(numeric); len(m) == 3 {
			start, _ := strconv.Atoi(m[1])
			end, _ := strconv.Atoi(m[2])
			var nums []int
			if start > 0 && end >= start && end-start <= 1000 {
				nums = make([]int, 0, end-start+1)
				for w := start; w <= end; w++ {
					nums = append(nums, w)
				}
			}
			parsed = append(parsed, weekSeg{
				numbers: nums,
				isRange: true,
				odd:     odd,
				even:    even,
				hasUnit: hasUnit,
			})
			continue
		}

		if reDecimalInt.MatchString(numeric) {
			n, err := strconv.Atoi(numeric)
			var nums []int
			if err == nil && n > 0 && n <= 1000 {
				nums = []int{n}
			}
			parsed = append(parsed, weekSeg{
				numbers: nums,
				isRange: false,
				odd:     odd,
				even:    even,
				hasUnit: hasUnit,
			})
		}
	}

	var weeks []int
	groupParity := 0 // 0=all, 1=odd, 2=even
	for i := len(parsed) - 1; i >= 0; i-- {
		item := parsed[i]
		if item.hasUnit {
			switch {
			case item.odd && !item.even:
				groupParity = 1
			case item.even && !item.odd:
				groupParity = 2
			default:
				groupParity = 0
			}
		}
		parity := 0
		if item.isRange {
			parity = groupParity
		}
		for _, w := range item.numbers {
			if parity == 1 && w%2 == 0 {
				continue
			}
			if parity == 2 && w%2 != 0 {
				continue
			}
			weeks = append(weeks, w)
		}
	}
	return UniqueSortedInts(weeks)
}

// ParseSections extracts section numbers from "[01-04节]", "[01-02-03节]", or "[01-02,05-06节]".
func ParseSections(raw string, fallback []int) []int {
	m := reSections.FindStringSubmatch(raw)
	if len(m) < 2 {
		return UniqueSortedInts(fallback)
	}
	nums := ExpandSectionExpr(m[1])
	if len(nums) == 0 {
		return UniqueSortedInts(fallback)
	}
	return nums
}

// ExpandSectionExpr parses section ranges or explicit hyphen/comma lists (e.g. "01-04" or "01-02-03-04").
func ExpandSectionExpr(expr string) []int {
	normalized := replacerWeekSeparators.Replace(expr)
	var nums []int
	for _, seg := range strings.Split(normalized, ",") {
		seg = strings.TrimSpace(seg)
		if seg == "" {
			continue
		}
		parts := strings.Split(seg, "-")
		segNums := make([]int, 0, len(parts))
		valid := true
		for _, p := range parts {
			p = strings.TrimSpace(p)
			if p == "" {
				continue
			}
			if !reDecimalInt.MatchString(p) {
				valid = false
				break
			}
			n, err := strconv.Atoi(p)
			if err != nil || n <= 0 || n > 30 {
				valid = false
				break
			}
			segNums = append(segNums, n)
		}
		if !valid || len(segNums) == 0 {
			continue
		}
		if len(segNums) == 2 && segNums[1] >= segNums[0] && segNums[1]-segNums[0] <= 24 {
			for s := segNums[0]; s <= segNums[1]; s++ {
				nums = append(nums, s)
			}
		} else {
			nums = append(nums, segNums...)
		}
	}
	return UniqueSortedInts(nums)
}

// CleanLocation strips trailing building/campus parenthetical annotations when clean.
func CleanLocation(raw string) string {
	s := reBrackets.ReplaceAllString(raw, "")
	s = reParens.ReplaceAllString(s, "")
	return CleanText(s)
}

// CleanText collapses whitespace and trims NBSP/control runs.
func CleanText(raw string) string {
	if raw == "" {
		return ""
	}
	clean := true
	prevSpace := true
	for i := 0; i < len(raw); {
		b := raw[i]
		if b < 0x80 {
			if b == ' ' {
				if prevSpace {
					clean = false
					break
				}
				prevSpace = true
			} else if b == '\t' || b == '\n' || b == '\r' || b == '\f' || b == '\v' {
				clean = false
				break
			} else {
				prevSpace = false
			}
			i++
			continue
		}
		r, w := utf8.DecodeRuneInString(raw[i:])
		if unicode.IsSpace(r) {
			clean = false
			break
		}
		prevSpace = false
		i += w
	}
	if clean && !prevSpace {
		return raw
	}

	var b strings.Builder
	inSpace := false
	wrote := false
	for _, r := range raw {
		if unicode.IsSpace(r) {
			if wrote {
				inSpace = true
			}
			continue
		}
		if !wrote {
			b.Grow(len(raw))
		}
		if inSpace {
			b.WriteByte(' ')
			inSpace = false
		}
		b.WriteRune(r)
		wrote = true
	}
	if !wrote {
		return ""
	}
	return b.String()
}

// ComputeCourseID generates a deterministic 12-hex identifier for a normalized course entry.
func ComputeCourseID(termID, courseCode, name, location, teacher string, weekday int, sections, weeks []int) string {
	h := sha256.New()
	nul := [1]byte{0}
	comma := [1]byte{','}
	var numBuf [24]byte

	_, _ = io.WriteString(h, termID)
	_, _ = h.Write(nul[:])
	_, _ = io.WriteString(h, courseCode)
	_, _ = h.Write(nul[:])
	_, _ = io.WriteString(h, name)
	_, _ = h.Write(nul[:])
	_, _ = io.WriteString(h, location)
	_, _ = h.Write(nul[:])
	_, _ = io.WriteString(h, teacher)
	_, _ = h.Write(nul[:])
	_, _ = h.Write(strconv.AppendInt(numBuf[:0], int64(weekday), 10))
	_, _ = h.Write(nul[:])
	writeHashInts(h, &numBuf, comma[:], sections)
	_, _ = h.Write(nul[:])
	writeHashInts(h, &numBuf, comma[:], weeks)

	var sum [sha256.Size]byte
	h.Sum(sum[:0])
	return hex.EncodeToString(sum[:6])
}

func writeHashInts(h hash.Hash, numBuf *[24]byte, comma []byte, in []int) {
	for i, v := range in {
		if i > 0 {
			_, _ = h.Write(comma)
		}
		_, _ = h.Write(strconv.AppendInt(numBuf[:0], int64(v), 10))
	}
}

// DeduplicateAndSortCourses ensures stable ordering and removes exact duplicate occurrences.
func DeduplicateAndSortCourses(items []model.CourseItem) []model.CourseItem {
	seen := make(map[string]bool, len(items))
	out := make([]model.CourseItem, 0, len(items))
	for _, item := range items {
		if item.ID == "" {
			item.ID = ComputeCourseID(item.TermID, item.CourseCode, item.Name, item.Location, item.Teacher, item.Weekday, item.Sections, item.Weeks)
		}
		if seen[item.ID] {
			continue
		}
		seen[item.ID] = true
		out = append(out, item)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].TermID != out[j].TermID {
			return out[i].TermID < out[j].TermID
		}
		if out[i].Weekday != out[j].Weekday {
			return out[i].Weekday < out[j].Weekday
		}
		si, sj := 0, 0
		if len(out[i].Sections) > 0 {
			si = out[i].Sections[0]
		}
		if len(out[j].Sections) > 0 {
			sj = out[j].Sections[0]
		}
		if si != sj {
			return si < sj
		}
		return out[i].Name < out[j].Name
	})
	return out
}

// MaxWeek returns the maximum of defaultWeeks and any week number appearing in courses.
func MaxWeek(courses []model.CourseItem, defaultWeeks int) int {
	maxW := defaultWeeks
	for _, c := range courses {
		for _, w := range c.Weeks {
			if w > maxW {
				maxW = w
			}
		}
	}
	return maxW
}

// UniqueSortedInts returns deduplicated positive integers in ascending order.
func UniqueSortedInts(in []int) []int {
	if len(in) == 0 {
		return nil
	}
	out := make([]int, 0, len(in))
	for _, v := range in {
		if v > 0 {
			out = append(out, v)
		}
	}
	if len(out) == 0 {
		return nil
	}
	sort.Ints(out)
	n := 1
	for i := 1; i < len(out); i++ {
		if out[i] != out[n-1] {
			out[n] = out[i]
			n++
		}
	}
	return out[:n]
}

// ---- HTML DOM Helpers (golang.org/x/net/html) ----

// FindElementByID returns the first element matching tag (optional if empty) and id attribute.
func FindElementByID(root *html.Node, tag, id string) *html.Node {
	if root == nil {
		return nil
	}
	var found *html.Node
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if found != nil {
			return
		}
		if n.Type == html.ElementNode && (tag == "" || strings.EqualFold(n.Data, tag)) && Attr(n, "id") == id {
			found = n
			return
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(root)
	return found
}

// FindElements collects all descendant elements matching tag and optional class name.
func FindElements(root *html.Node, tag, className string) []*html.Node {
	if root == nil {
		return nil
	}
	var out []*html.Node
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode && strings.EqualFold(n.Data, tag) {
			if className == "" || HasClass(Attr(n, "class"), className) {
				out = append(out, n)
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(root)
	return out
}

// DirectChildren returns immediate element children matching tag (e.g. tr -> td/th).
func DirectChildren(parent *html.Node, tags ...string) []*html.Node {
	if parent == nil {
		return nil
	}
	var out []*html.Node
	for c := parent.FirstChild; c != nil; c = c.NextSibling {
		if c.Type != html.ElementNode {
			continue
		}
		if len(tags) == 0 {
			out = append(out, c)
			continue
		}
		for _, t := range tags {
			if strings.EqualFold(c.Data, t) {
				out = append(out, c)
				break
			}
		}
	}
	return out
}

// TableRows collects all <tr> nodes belonging to a <table>, traversing <thead>/<tbody>/<tfoot>
// while stopping at nested <table> elements.
func TableRows(table *html.Node) []*html.Node {
	if table == nil {
		return nil
	}
	var out []*html.Node
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n != table && n.Type == html.ElementNode && strings.EqualFold(n.Data, "table") {
			return
		}
		if n.Type == html.ElementNode && strings.EqualFold(n.Data, "tr") {
			out = append(out, n)
			return
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(table)
	return out
}

// Attr reads an attribute value case-insensitively on an ElementNode.
func Attr(n *html.Node, key string) string {
	if n == nil {
		return ""
	}
	for _, a := range n.Attr {
		if strings.EqualFold(a.Key, key) {
			return a.Val
		}
	}
	return ""
}

// HasAttr reports whether an attribute exists on an ElementNode.
func HasAttr(n *html.Node, key string) bool {
	if n == nil {
		return false
	}
	for _, a := range n.Attr {
		if strings.EqualFold(a.Key, key) {
			return true
		}
	}
	return false
}

// HasClass reports whether classAttr contains className as a whitespace-separated token.
func HasClass(classAttr, className string) bool {
	for _, token := range strings.Fields(classAttr) {
		if token == className {
			return true
		}
	}
	return false
}

// TextContent extracts cleaned visible text beneath n, converting <br> into spaces and skipping scripts/styles.
func TextContent(n *html.Node) string {
	if n == nil {
		return ""
	}
	var b strings.Builder
	var walk func(*html.Node)
	walk = func(cur *html.Node) {
		switch cur.Type {
		case html.TextNode:
			b.WriteString(cur.Data)
		case html.ElementNode:
			if strings.EqualFold(cur.Data, "script") || strings.EqualFold(cur.Data, "style") {
				return
			}
			if strings.EqualFold(cur.Data, "br") {
				b.WriteByte(' ')
				return
			}
			for c := cur.FirstChild; c != nil; c = c.NextSibling {
				walk(c)
			}
		case html.DocumentNode:
			for c := cur.FirstChild; c != nil; c = c.NextSibling {
				walk(c)
			}
		}
	}
	walk(n)
	return CleanText(b.String())
}

// FirstWeekMondayFromCalendarDOM extracts the Monday date (YYYY-MM-DD) of week 1 from Qiangzhi jxzl_query HTML.
// Uses actual calendar weekday calculation rather than brittle table column indices.
func FirstWeekMondayFromCalendarDOM(doc *html.Node, defaultSundayFirst ...bool) string {
	startDate, _, _ := CalendarBoundsFromDOM(doc, defaultSundayFirst...)
	return startDate
}

// CalendarBoundsFromDOM extracts week-1 Monday (YYYY-MM-DD), final calendar date, and max week number from jxzl_query HTML.
func CalendarBoundsFromDOM(doc *html.Node, defaultSundayFirst ...bool) (startDate, endDate string, maxWeek int) {
	fallbackSundayFirst := len(defaultSundayFirst) > 0 && defaultSundayFirst[0]

	for _, table := range FindElements(doc, "table", "") {
		rows := TableRows(table)
		sundayFirst := fallbackSundayFirst
		for _, row := range rows {
			headers := DirectChildren(row, "th", "td")
			sunIdx, monIdx := -1, -1
			for idx, cell := range headers {
				txt := TextContent(cell)
				if sunIdx < 0 && (strings.Contains(txt, "星期日") || strings.Contains(txt, "星期天") || txt == "周日" || txt == "周天" || txt == "日") {
					sunIdx = idx
				}
				if monIdx < 0 && (strings.Contains(txt, "星期一") || txt == "周一" || txt == "一") {
					monIdx = idx
				}
			}
			if sunIdx >= 0 && monIdx >= 0 {
				sundayFirst = sunIdx < monIdx
				break
			}
		}

		var latestDate time.Time
		for _, row := range rows {
			cells := DirectChildren(row, "th", "td")
			if len(cells) < 2 {
				continue
			}
			wm := reCalWeek.FindStringSubmatch(TextContent(cells[0]))
			if len(wm) < 2 {
				continue
			}
			weekNo, err := strconv.Atoi(wm[1])
			if err != nil || weekNo <= 0 || weekNo > 60 {
				continue
			}
			if weekNo > maxWeek {
				maxWeek = weekNo
			}

			var dates []time.Time
			for _, cell := range cells[1:] {
				if t, ok := extractCalendarDate(cell); ok {
					dates = append(dates, t)
					if latestDate.IsZero() || t.After(latestDate) {
						latestDate = t
					}
				}
			}
			if len(dates) == 0 || startDate != "" {
				continue
			}

			picked := dates[0]
			foundExact := false
			for _, d := range dates {
				if d.Weekday() == time.Monday {
					picked = d
					foundExact = true
					break
				}
			}
			if !foundExact {
				for _, d := range dates {
					if d.Weekday() != time.Sunday {
						picked = d
						break
					}
				}
			}

			wd := picked.Weekday()
			var offset int
			if wd == time.Sunday {
				if sundayFirst {
					offset = 1
				} else {
					offset = -6
				}
			} else {
				offset = -(int(wd) - int(time.Monday))
			}
			startDate = picked.AddDate(0, 0, offset-7*(weekNo-1)).Format("2006-01-02")
		}
		if startDate != "" {
			if !latestDate.IsZero() {
				endDate = latestDate.Format("2006-01-02")
			}
			return startDate, endDate, maxWeek
		}
	}
	return "", "", 0
}

// ExpandTableGrid flattens an HTML <table> into a dense 2D string grid,
// expanding both colspan and rowspan cells uniformly.
func ExpandTableGrid(table *html.Node) [][]string {
	if table == nil {
		return nil
	}
	rows := TableRows(table)
	if len(rows) == 0 {
		return nil
	}
	type spanCell struct {
		text string
	}
	occupied := make(map[[2]int]spanCell)
	grid := make([][]string, len(rows))
	maxCols := 0

	for rIdx, tr := range rows {
		cells := DirectChildren(tr, "th", "td")
		rowOut := []string{}
		cIdx := 0
		advanceOccupied := func() {
			for {
				if sc, ok := occupied[[2]int{rIdx, cIdx}]; ok {
					rowOut = append(rowOut, sc.text)
					delete(occupied, [2]int{rIdx, cIdx})
					cIdx++
					continue
				}
				break
			}
		}

		for _, cell := range cells {
			advanceOccupied()
			text := TextContent(cell)
			cs, _ := strconv.Atoi(strings.TrimSpace(Attr(cell, "colspan")))
			rs, _ := strconv.Atoi(strings.TrimSpace(Attr(cell, "rowspan")))
			if cs < 1 {
				cs = 1
			}
			if rs < 1 {
				rs = 1
			}
			if cs > 64 {
				cs = 64
			}
			if rs > 200 {
				rs = 200
			}
			for dc := 0; dc < cs; dc++ {
				rowOut = append(rowOut, text)
				for dr := 1; dr < rs; dr++ {
					occupied[[2]int{rIdx + dr, cIdx + dc}] = spanCell{text: text}
				}
			}
			cIdx += cs
		}
		advanceOccupied()
		grid[rIdx] = rowOut
		if len(rowOut) > maxCols {
			maxCols = len(rowOut)
		}
	}
	for i := range grid {
		for len(grid[i]) < maxCols {
			grid[i] = append(grid[i], "")
		}
	}
	return grid
}

func extractCalendarDate(cell *html.Node) (time.Time, bool) {
	var found time.Time
	var ok bool
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if ok {
			return
		}
		if n.Type == html.ElementNode {
			title := CleanText(Attr(n, "title"))
			for _, re := range []*regexp.Regexp{reCalDateZH, reCalDateISO} {
				if m := re.FindStringSubmatch(title); len(m) == 4 {
					y, _ := strconv.Atoi(m[1])
					mo, _ := strconv.Atoi(m[2])
					d, _ := strconv.Atoi(m[3])
					iso := fmt.Sprintf("%04d-%02d-%02d", y, mo, d)
					if t, err := time.Parse("2006-01-02", iso); err == nil {
						found = t
						ok = true
						return
					}
				}
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(cell)
	return found, ok
}

// NormalizeOpenSemester sorts and deduplicates comma/separator-delimited numeric semester lists (e.g. "2,1,3,4" -> "1,2,3,4").
// Academic term codes (e.g. "2026-2027-1") or free-form strings are returned trimmed unchanged.
func NormalizeOpenSemester(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.Contains(trimmed, "-") {
		return trimmed
	}
	parts := strings.FieldsFunc(trimmed, func(r rune) bool {
		return r == ',' || r == '，' || r == '、' || unicode.IsSpace(r)
	})
	if len(parts) == 0 {
		return trimmed
	}
	nums := make([]int, 0, len(parts))
	seen := make(map[int]bool, len(parts))
	for _, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n <= 0 {
			return trimmed
		}
		if !seen[n] {
			seen[n] = true
			nums = append(nums, n)
		}
	}
	sort.Ints(nums)
	out := make([]string, len(nums))
	for i, n := range nums {
		out[i] = strconv.Itoa(n)
	}
	return strings.Join(out, ",")
}
