package parser

import (
	"crypto/sha256"
	"encoding/hex"
	"reflect"
	"strings"
	"testing"

	"golang.org/x/net/html"

	"xykcb-server/internal/model"
)

func TestParseCompactClassTime(t *testing.T) {
	day, secs := ParseCompactClassTime("10102")
	if day != 1 || !reflect.DeepEqual(secs, []int{1, 2}) {
		t.Fatalf("got day=%d secs=%v, want day=1 secs=[1 2]", day, secs)
	}
	day, secs = ParseCompactClassTime("7091011")
	if day != 7 || !reflect.DeepEqual(secs, []int{9, 10, 11}) {
		t.Fatalf("got day=%d secs=%v, want day=7 secs=[9 10 11]", day, secs)
	}
	if d, s := ParseCompactClassTime("x1"); d != 0 || len(s) != 0 {
		t.Fatalf("expected invalid classTime to return 0, nil; got %d, %v", d, s)
	}
}

func TestParseWeeks(t *testing.T) {
	cases := []struct {
		in   string
		want []int
	}{
		{"1-4", []int{1, 2, 3, 4}},
		{"1-5,7-9(单周)", []int{1, 3, 5, 7, 9}},
		{"1-5(周),7-11(单周)[01-02节]", []int{1, 2, 3, 4, 5, 7, 9, 11}},
		{"1-4(单),5-8(双)", []int{1, 3, 6, 8}},
		{"1,3-7(双)", []int{1, 4, 6}},
		{"第2,4,6-8周[01-02节]", []int{2, 4, 6, 7, 8}},
		{"1～5(周),7~9(单周),10—12,13–14", []int{1, 2, 3, 4, 5, 7, 9, 10, 11, 12, 13, 14}},
		{"1, +2,3,1e1,0x10,2.0,0,-1", []int{1, 2, 3}},
	}
	for _, tc := range cases {
		got := ParseWeeks(tc.in)
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("ParseWeeks(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}
}

func TestParseSections(t *testing.T) {
	if got := ParseSections("1-16(周)[01-04节]", nil); !reflect.DeepEqual(got, []int{1, 2, 3, 4}) {
		t.Fatalf("got %v, want [1 2 3 4]", got)
	}
	if got := ParseSections("1～16(周)[01–04节]", nil); !reflect.DeepEqual(got, []int{1, 2, 3, 4}) {
		t.Fatalf("got %v, want [1 2 3 4]", got)
	}
	if got := ParseSections("1-16(周)[01-02-03节]", nil); !reflect.DeepEqual(got, []int{1, 2, 3}) {
		t.Fatalf("got %v, want [1 2 3]", got)
	}
	if got := ParseSections("1-16(周)[01-02,05-06小节]", nil); !reflect.DeepEqual(got, []int{1, 2, 5, 6}) {
		t.Fatalf("got %v, want [1 2 5 6]", got)
	}
	if got := ParseSections("1-16(周)", []int{5, 6}); !reflect.DeepEqual(got, []int{5, 6}) {
		t.Fatalf("got %v, want [5 6]", got)
	}
}

func TestFirstWeekMondayFromCalendarDOM(t *testing.T) {
	cases := []struct {
		name string
		html string
		want string
	}{
		{
			name: "tuesday date in week 1",
			html: `<html><body><table>
				<thead><tr><th>周次</th><th>星期日</th><th>星期一</th><th>星期二</th></tr></thead>
				<tbody>
					<tr><td>1</td><td></td><td></td><td title="2026年09月08">8</td></tr>
					<tr><td>2</td><td title="2026年09月13">13</td><td title="2026年09月14">14</td><td>15</td></tr>
				</tbody>
			</table></body></html>`,
			want: "2026-09-07",
		},
		{
			name: "th week label and sunday-only first row",
			html: `<table>
				<tr><th>周次</th><th>星期日</th><th>星期一</th></tr>
				<tr><th>第1周</th><td title="2025年08月31">31</td><td></td></tr>
			</table>`,
			want: "2025-09-01",
		},
		{
			name: "monday-first sunday falls back -6 and skips invalid date",
			html: `<table>
				<tr><td>周次</td><td>星期一</td><td>星期日</td></tr>
				<tr><td>1</td><td title="2026年02月30">bad</td><td title="2026年09月13">13</td></tr>
			</table>`,
			want: "2026-09-07",
		},
	}

	for _, tc := range cases {
		doc, err := html.Parse(strings.NewReader(tc.html))
		if err != nil {
			t.Fatalf("%s parse err: %v", tc.name, err)
		}
		if got := FirstWeekMondayFromCalendarDOM(doc); got != tc.want {
			t.Errorf("%s: FirstWeekMondayFromCalendarDOM = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestTextContentSkipsScriptAndStyle(t *testing.T) {
	doc, err := html.Parse(strings.NewReader(`<div>高等<script>var x=1;</script><style>.a{}</style>数学<!-- c --><br/>第1周</div>`))
	if err != nil {
		t.Fatal(err)
	}
	if got := TextContent(doc); got != "高等数学 第1周" {
		t.Fatalf("TextContent = %q, want %q", got, "高等数学 第1周")
	}
}

func TestDeduplicateAndSortCourses(t *testing.T) {
	items := []model.CourseItem{
		{TermID: "2026-2027-1", Name: "B", Weekday: 2, Sections: []int{3, 4}, Weeks: []int{1, 2}},
		{TermID: "2026-2027-1", Name: "A", Weekday: 1, Sections: []int{1, 2}, Weeks: []int{1, 2}},
		{TermID: "2026-2027-1", Name: "A", Weekday: 1, Sections: []int{1, 2}, Weeks: []int{1, 2}},
	}
	got := DeduplicateAndSortCourses(items)
	if len(got) != 2 || got[0].Name != "A" || got[1].Name != "B" {
		t.Fatalf("unexpected deduplicated/sorted output: %+v", got)
	}
}

func TestCalendarBoundsFromDOM(t *testing.T) {
	rawHTML := `<table>
		<tr><th>周次</th><th>星期日</th><th>星期一</th><th>星期二</th><th>星期三</th><th>星期四</th><th>星期五</th><th>星期六</th></tr>
		<tr><th>1</th><td title="2026年09月06">6</td><td title="2026年09月07">7</td><td></td><td></td><td></td><td></td><td title="2026年09月12">12</td></tr>
		<tr><th>19</th><td title="2027年01月10">10</td><td></td><td></td><td></td><td></td><td></td><td title="2027年01月16">16</td></tr>
	</table>`
	doc, err := html.Parse(strings.NewReader(rawHTML))
	if err != nil {
		t.Fatal(err)
	}
	start, end, maxWk := CalendarBoundsFromDOM(doc, true)
	if start != "2026-09-07" || end != "2027-01-16" || maxWk != 19 {
		t.Fatalf("CalendarBoundsFromDOM = (%q, %q, %d), want (%q, %q, %d)", start, end, maxWk, "2026-09-07", "2027-01-16", 19)
	}
}

func TestExpandTableGrid(t *testing.T) {
	rawHTML := `<table id="mxh">
		<tr><th rowspan="2">课程体系</th><th rowspan="2">课程名称</th><th colspan="2">学时分类</th></tr>
		<tr><th>理论课时</th><th>实验课时</th></tr>
		<tr><td rowspan="2">专业核心</td><td>数据结构</td><td>48</td><td>16</td></tr>
		<tr><td>操作系统</td><td>32</td><td>16</td></tr>
	</table>`
	doc, err := html.Parse(strings.NewReader(rawHTML))
	if err != nil {
		t.Fatal(err)
	}
	tbl := FindElementByID(doc, "table", "mxh")
	grid := ExpandTableGrid(tbl)
	if len(grid) != 4 {
		t.Fatalf("expected 4 expanded rows, got %d: %+v", len(grid), grid)
	}
	wantRow1 := []string{"课程体系", "课程名称", "理论课时", "实验课时"}
	wantRow3 := []string{"专业核心", "操作系统", "32", "16"}
	if !reflect.DeepEqual(grid[1], wantRow1) {
		t.Fatalf("grid[1] = %v, want %v", grid[1], wantRow1)
	}
	if !reflect.DeepEqual(grid[3], wantRow3) {
		t.Fatalf("grid[3] = %v, want %v", grid[3], wantRow3)
	}
}

func TestDOMHelpersNilSafety(t *testing.T) {
	if FindElementByID(nil, "table", "x") != nil ||
		FindElements(nil, "div", "c") != nil ||
		DirectChildren(nil, "td") != nil ||
		TableRows(nil) != nil ||
		Attr(nil, "id") != "" ||
		HasAttr(nil, "selected") ||
		TextContent(nil) != "" ||
		ExpandTableGrid(nil) != nil {
		t.Fatal("nil DOM node helper returned unexpected non-zero value")
	}
}

func TestCleanTextUniqueSortedIntsAndComputeCourseIDParity(t *testing.T) {
	cleanCases := map[string]string{
		"":                       "",
		"   \t\n\u00a0 ":        "",
		"高等数学":                   "高等数学",
		"高等数学 1":                 "高等数学 1",
		" \u00a0高等\t\n数学  A \r\n": "高等 数学 A",
		"东一101　202":              "东一101 202",
	}
	for in, want := range cleanCases {
		if got := CleanText(in); got != want {
			t.Errorf("CleanText(%q) = %q, want %q", in, got, want)
		}
	}

	if got := UniqueSortedInts([]int{0, -3, 5, 2, 5, 1, 2}); !reflect.DeepEqual(got, []int{1, 2, 5}) {
		t.Fatalf("UniqueSortedInts got %v, want [1 2 5]", got)
	}
	if got := UniqueSortedInts([]int{0, -1}); got != nil {
		t.Fatalf("UniqueSortedInts(non-positive) = %v, want nil", got)
	}

	gotID := ComputeCourseID("2026-2027-1", "CS101", "数据结构", "东一101", "张老师", 3, []int{1, 2, 3}, []int{1, 3, 5, 7})
	refRaw := "2026-2027-1\x00CS101\x00数据结构\x00东一101\x00张老师\x003\x001,2,3\x001,3,5,7"
	refSum := sha256.Sum256([]byte(refRaw))
	wantID := hex.EncodeToString(refSum[:6])
	if gotID != wantID {
		t.Fatalf("ComputeCourseID = %q, want %q", gotID, wantID)
	}
}
