package qzjsxsd

import (
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/html"

	"xykcb-server/internal/auth"
	"xykcb-server/internal/config"
	"xykcb-server/internal/model"
)

func TestEncodeSessionLoginUTF16(t *testing.T) {
	// Matches JavaScript String UTF-16 code unit indexing on multi-byte UTF-8 characters.
	got, err := EncodeSessionLogin("fixture", "中文", "123456789012345678901234567890#11111111111111111111")
	if err != nil {
		t.Fatal(err)
	}
	want := "f1i2x3t4u5r6e7%8%9%0中1文2"
	if got != want {
		t.Fatalf("EncodeSessionLogin UTF-16 = %q, want %q", got, want)
	}
}

func TestParseScheduleTableDOMEdgeCases(t *testing.T) {
	t.Run("HYNU banner nested table trailing remark leading code and comment", func(t *testing.T) {
		rawHTML := `<table><tr><td>
		<table id="timetable">
			<tr><th colspan="9">湖南某校课表</th></tr>
			<tr><th>节次</th><th>星期一</th><th>星期二</th><th>星期三</th><th>星期四</th><th>星期五</th><th>星期六</th><th>星期日</th><th>备注</th></tr>
			<tr>
				<th>第1-2节</th>
				<td><div class="kbcontent">
					<font title="通知单编号">通知单编号:202501</font><br/>
					课程&#x7532;<!-- comment --><script>alert(1)</script><br/>
					<font title="教师">教师甲</font><br/>
					<font title="周次(节次)">1-5(周),7-11(单周)[01-02-03-04节]</font><br/>
					<font title="教室">东一101(东区)</font>
					<font>备注:合班</font>
				</div></td>
				<td></td><td></td><td></td><td></td><td></td><td></td>
				<td><div class="kbcontent">忽略备注<br/><font title="教师">X</font><br/><font title="周次(节次)">1-2(周)[01-02节]</font></div></td>
			</tr>
		</table>
		</td></tr></table>`

		spec, _ := config.Lookup("hynu")
		doc, err := html.Parse(strings.NewReader(rawHTML))
		if err != nil {
			t.Fatal(err)
		}
		courses, err := ParseScheduleTableDOM(doc, spec, "2026-2027-1")
		if err != nil {
			t.Fatal(err)
		}
		if len(courses) != 1 {
			t.Fatalf("expected 1 course (remark column must be ignored), got %+v", courses)
		}
		c := courses[0]
		if c.CourseCode != "202501" || c.Name != "课程甲" || c.Teacher != "教师甲" || c.Location != "东一101" || c.Weekday != 1 {
			t.Fatalf("unexpected course fields: %+v", c)
		}
		if !reflect.DeepEqual(c.Sections, []int{1, 2, 3, 4}) {
			t.Fatalf("unexpected sections: %v", c.Sections)
		}
		if !reflect.DeepEqual(c.Weeks, []int{1, 2, 3, 4, 5, 7, 9, 11}) {
			t.Fatalf("unexpected weeks: %v", c.Weeks)
		}
	})

	t.Run("USC sunday-first rowspan prefix label 【campus】 and O/P suffix", func(t *testing.T) {
		rawHTML := `<table id="kbtable">
			<tr><th>时段</th><th>节次</th><th>星期日</th><th>星期一</th><th>星期二</th><th>星期三</th><th>星期四</th><th>星期五</th><th>星期六</th></tr>
			<tr>
				<td rowspan="2">上午</td>
				<td>第1大节(01-02小节)</td>
				<td></td><td></td><td></td><td></td><td></td><td></td><td></td>
			</tr>
			<tr>
				<td>第2大节(03-04小节)</td>
				<td>
					<div class="kbcontent">
						体育实验 O<br/><span title="老师">教师丁</span><br/><font title="周次(节次)">2-6,8-12(双周)</font><br/><font title="教室">操场【雨母校区】</font><a href="#">P</a>
						<br/>---------------------<br/>
						大学英语 P<br/><font title="老师">王老师</font><br/><font title="周次(节次)">1-2(周)[03-04节]</font><br/><font title="教室">南华楼201</font>
					</div>
				</td>
				<td></td><td></td><td></td><td></td><td></td><td></td>
			</tr>
		</table>`

		spec, _ := config.Lookup("usc")
		doc, err := html.Parse(strings.NewReader(rawHTML))
		if err != nil {
			t.Fatal(err)
		}
		courses, err := ParseScheduleTableDOM(doc, spec, "2026-2027-1")
		if err != nil {
			t.Fatal(err)
		}
		if len(courses) != 2 {
			t.Fatalf("expected 2 courses, got %+v", courses)
		}
		if courses[0].Name != "体育实验" || courses[0].Teacher != "教师丁" || courses[0].Location != "操场" || courses[0].Weekday != 7 {
			t.Fatalf("unexpected USC course[0]: %+v", courses[0])
		}
		if !reflect.DeepEqual(courses[0].Sections, []int{3, 4}) {
			t.Fatalf("expected fallback sections [3 4] without grabbing 2 from 第2大节, got %v", courses[0].Sections)
		}
		if !reflect.DeepEqual(courses[0].Weeks, []int{2, 4, 6, 8, 10, 12}) {
			t.Fatalf("unexpected USC course[0] weeks: %v", courses[0].Weeks)
		}
		if courses[1].Name != "大学英语" || courses[1].Weekday != 7 || !reflect.DeepEqual(courses[1].Sections, []int{3, 4}) {
			t.Fatalf("unexpected USC course[1]: %+v", courses[1])
		}
	})
}

func TestNormalizeTermID(t *testing.T) {
	cases := map[string]string{
		"2026-2027-1": "2026-2027-1",
		"2026年秋季学期":   "2026-2027-1",
		"2026年春季学期":   "2025-2026-2",
		"2026年夏季学期":   "2025-2026-3",
		"第4学期":        "第4学期",
	}
	for in, want := range cases {
		if got := NormalizeTermID(in); got != want {
			t.Errorf("NormalizeTermID(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestParseRemarkCoursesDOM(t *testing.T) {
	rawHTML := `<table id="kbtable">
		<tr><th>节次</th><th>星期日</th><th>星期一</th></tr>
		<tr><th>备注:</th><td colspan="2">形势与政策（3） 郑重 3,5周; 大学体育（三） 张三,李四 1-16周;</td></tr>
	</table>`
	doc, err := html.Parse(strings.NewReader(rawHTML))
	if err != nil {
		t.Fatal(err)
	}
	spec, _ := config.Lookup("usc")
	items := ParseRemarkCoursesDOM(doc, spec, "2026-2027-1")
	if len(items) != 2 {
		t.Fatalf("expected 2 remark courses, got %+v", items)
	}
	if items[0].Name != "形势与政策（3）" || items[0].Teacher != "郑重" || items[0].WeeksText != "3,5周" || items[0].TermID != "2026-2027-1" {
		t.Fatalf("unexpected remark item[0]: %+v", items[0])
	}
	if items[1].Name != "大学体育（三）" || items[1].Teacher != "张三,李四" || items[1].WeeksText != "1-16周" {
		t.Fatalf("unexpected remark item[1]: %+v", items[1])
	}
}

func TestComputePassStatus(t *testing.T) {
	if got := computePassStatus("92", "4.2"); got != "及格" {
		t.Fatalf("score 92 -> %q, want 及格", got)
	}
	if got := computePassStatus("59.5", "0"); got != "不及格" {
		t.Fatalf("score 59.5 -> %q, want 不及格", got)
	}
	if got := computePassStatus("良好", "3.0"); got != "及格" {
		t.Fatalf("score 良好 -> %q, want 及格", got)
	}
	if got := computePassStatus("不及格", "0"); got != "不及格" {
		t.Fatalf("score 不及格 -> %q, want 不及格", got)
	}
	if got := computePassStatus("缺考", ""); got != "不及格" {
		t.Fatalf("score 缺考 -> %q, want 不及格", got)
	}
}

func TestExtractIdleRoomsFromGrid(t *testing.T) {
	rawHTML := `<table id="kbtable">
		<tr><th rowspan="2">教室</th><th colspan="2">星期日</th><th colspan="2">星期一</th></tr>
		<tr><th>0102</th><th>0304</th><th>0102</th><th>0304</th></tr>
		<tr><td>雨母101</td><td></td><td>高等数学</td><td>大学物理</td><td></td></tr>
		<tr><td>雨母102</td><td>英语</td><td></td><td></td><td></td></tr>
	</table>`
	doc, err := html.Parse(strings.NewReader(rawHTML))
	if err != nil {
		t.Fatal(err)
	}
	sunMorning := extractIdleRoomsFromGrid(doc, 7, 1, 2)
	if len(sunMorning) != 1 || sunMorning[0].Name != "雨母101" {
		t.Fatalf("Sunday 1-2 idle = %+v, want [雨母101]", sunMorning)
	}
	monMorning := extractIdleRoomsFromGrid(doc, 1, 1, 2)
	if len(monMorning) != 1 || monMorning[0].Name != "雨母102" {
		t.Fatalf("Monday 1-2 idle = %+v, want [雨母102]", monMorning)
	}
}

func TestHYNUWrappedCourseTitleAndTimetableGrid(t *testing.T) {
	rawHTML := `<table id="timetable">
		<tr><th>节次</th><th>星期一</th><th>星期二</th></tr>
		<tr>
			<th>第三大节 (05,06小节)</th>
			<td><div class="kbcontent">大学体育Ⅲ<br/>(体育赛事推广)<br/><font title="教师">邹老师</font><br/><font title="周次(节次)">2-4(周)[05-06节]</font><font name="xsks" style="display:none;">(实践:32)<br/></font></div></td>
			<td></td>
		</tr>
	</table>`
	spec, _ := config.Lookup("hynu")
	doc, err := html.Parse(strings.NewReader(rawHTML))
	if err != nil {
		t.Fatal(err)
	}
	courses, err := ParseScheduleTableDOM(doc, spec, "2026-2027-1")
	if err != nil || len(courses) != 1 {
		t.Fatalf("expected 1 HYNU wrapped course, got err=%v courses=%+v", err, courses)
	}
	if courses[0].Name != "大学体育Ⅲ (体育赛事推广)" {
		t.Fatalf("unexpected wrapped course name: %q", courses[0].Name)
	}

	gridHTML := `<table><tr><td>ignore</td></tr></table><table id="timetable">
		<tr><th>&nbsp;</th><th>星期一</th><th>星期二</th></tr>
		<tr><th>教室\节次</th><th>0102</th><th>0102</th></tr>
		<tr><td>东实训楼402</td><td>&nbsp;</td><td>三笔字</td></tr>
	</table>`
	gDoc, err := html.Parse(strings.NewReader(gridHTML))
	if err != nil {
		t.Fatal(err)
	}
	idle := extractIdleRoomsFromGrid(gDoc, 1, 1, 2)
	if len(idle) != 1 || idle[0].Name != "东实训楼402" {
		t.Fatalf("HYNU #timetable idle rooms = %+v, want [东实训楼402]", idle)
	}
}

func TestUnsupportedCapabilityCheck(t *testing.T) {
	p := New(auth.NewCodec("test-secret-32-chars-minimum-ok"))
	limited := config.SchoolSpec{
		ID:           "limited",
		Driver:       config.DriverQZJXSXD,
		BaseURL:      "https://example.invalid",
		Capabilities: []string{"terms", "schedule"},
	}
	_, err := p.FetchGrades(context.Background(), limited, auth.SessionClaims{School: "limited", Account: "1"}, "", "")
	apiErr, ok := err.(*model.APIError)
	if !ok || apiErr.HTTPStatus != http.StatusNotImplemented || apiErr.Code != "UNSUPPORTED_CAPABILITY" {
		t.Fatalf("expected 501 UNSUPPORTED_CAPABILITY, got %#v", err)
	}
}

func TestMergeAdjacentCoursesPreservesDisjointMeetings(t *testing.T) {
	items := []model.CourseItem{
		{TermID: "2026-2027-1", Name: "高等数学", Teacher: "张老师", Location: "A101", Weekday: 1, Sections: []int{1, 2}, Weeks: []int{1, 2}},
		{TermID: "2026-2027-1", Name: "高等数学", Teacher: "张老师", Location: "A101", Weekday: 1, Sections: []int{3, 4}, Weeks: []int{1, 2}},
		{TermID: "2026-2027-1", Name: "高等数学", Teacher: "张老师", Location: "A101", Weekday: 1, Sections: []int{5, 6}, Weeks: []int{1, 2}},
		{TermID: "2026-2027-1", Name: "高等数学", Teacher: "张老师", Location: "A101", Weekday: 1, Sections: []int{9, 10}, Weeks: []int{1, 2}},
	}
	got := mergeAdjacentCourses(items)
	if len(got) != 2 {
		t.Fatalf("expected 2 disjoint course meetings ([1..6] and [9..10]), got %+v", got)
	}
	if !reflect.DeepEqual(got[0].Sections, []int{1, 2, 3, 4, 5, 6}) {
		t.Fatalf("unexpected merged morning/afternoon contiguous sections: %v", got[0].Sections)
	}
	if !reflect.DeepEqual(got[1].Sections, []int{9, 10}) {
		t.Fatalf("expected evening meeting [9 10] preserved separately, got %v", got[1].Sections)
	}
}

func TestWeekOfDateInTermSundayVsMondayFirst(t *testing.T) {
	// USC (Sunday-first): week 1 = Sun 2026-09-06..Sat 2026-09-12; week 2 = Sun 2026-09-13..Sat 2026-09-19.
	sun1, _ := time.Parse("2006-01-02", "2026-09-06")
	sun2, _ := time.Parse("2006-01-02", "2026-09-13")
	if wk, ok := weekOfDateInTerm(sun1, "2026-09-07", "2027-01-16", 19, true); !ok || wk != 1 {
		t.Fatalf("USC Sun 2026-09-06 -> (%d, %t), want (1, true)", wk, ok)
	}
	if wk, ok := weekOfDateInTerm(sun2, "2026-09-07", "2027-01-16", 19, true); !ok || wk != 2 {
		t.Fatalf("USC Sun 2026-09-13 -> (%d, %t), want (2, true)", wk, ok)
	}

	// HYNU (Monday-first): week 1 = Mon 2026-08-31..Sun 2026-09-06; week 2 = Mon 2026-09-07..Sun 2026-09-13.
	if wk, ok := weekOfDateInTerm(sun1, "2026-08-31", "2027-01-16", 20, false); !ok || wk != 1 {
		t.Fatalf("HYNU Sun 2026-09-06 -> (%d, %t), want (1, true)", wk, ok)
	}
	if wk, ok := weekOfDateInTerm(sun2, "2026-08-31", "2027-01-16", 20, false); !ok || wk != 2 {
		t.Fatalf("HYNU Sun 2026-09-13 -> (%d, %t), want (2, true)", wk, ok)
	}
	mon2, _ := time.Parse("2006-01-02", "2026-09-07")
	if wk, ok := weekOfDateInTerm(mon2, "2026-08-31", "2027-01-16", 20, false); !ok || wk != 2 {
		t.Fatalf("HYNU Mon 2026-09-07 -> (%d, %t), want (2, true)", wk, ok)
	}
}

func TestParseRemarkCoursesEnrichedByDataTables(t *testing.T) {
	rawHTML := `<table id="timetable">
		<tr><th>节次</th><th>星期一</th></tr>
		<tr><th>备注:</th><td>色彩风景写生 黄国和 2-5周；毕业创作 李老师 10-16周</td></tr>
	</table>
	<table id="dataTables">
		<tr><th colspan="5">无课表课程</th></tr>
		<tr><th>序号</th><th>课程编号</th><th>课程名称</th><th>授课教师</th></tr>
		<tr><td>1</td><td>23412ZJ1101</td><td>色彩风景写生</td><td>黄国和</td></tr>
		<tr><td>2</td><td>23412ZJ9999</td><td>专业实习</td><td>周老师</td></tr>
	</table>`
	doc, err := html.Parse(strings.NewReader(rawHTML))
	if err != nil {
		t.Fatal(err)
	}
	spec, _ := config.Lookup("hynu")
	items := ParseRemarkCoursesDOM(doc, spec, "2026-2027-1")
	if len(items) != 3 {
		t.Fatalf("expected 3 unscheduled courses (2 remarks + 1 extra dataTables), got %+v", items)
	}
	if items[0].CourseCode != "23412ZJ1101" || items[0].WeeksText != "2-5周" {
		t.Fatalf("expected #dataTables enrichment on items[0], got %+v", items[0])
	}
	if items[1].Name != "毕业创作" || items[2].CourseCode != "23412ZJ9999" {
		t.Fatalf("unexpected remaining unscheduled items: %+v", items[1:])
	}
}

func TestApplySlotClockTimes(t *testing.T) {
	spec, _ := config.Lookup("hynu")
	courses := []model.CourseItem{
		{Name: "测试课", Sections: []int{1, 2, 3, 4}},
		{Name: "晚间课", Sections: []int{11, 12}},
	}
	applySlotClockTimes(courses, spec.TimeSlots)
	if courses[0].StartTime != "08:30" || courses[0].EndTime != "12:10" {
		t.Fatalf("unexpected sections 1-4 clock times: %+v", courses[0])
	}
	if courses[1].StartTime != "21:20" || courses[1].EndTime != "23:00" {
		t.Fatalf("unexpected sections 11-12 clock times: %+v", courses[1])
	}
}

func TestTeachingProgressEmptyTableSkipsNumericWeekHeader(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/jsxsd/framework/main_index_loadkb.jsp":
			w.WriteHeader(http.StatusOK)
		case "/jsxsd/xskb/xskb_list.do":
			_, _ = w.Write([]byte(`<select id="xnxq01id"></select>`))
		case "/jsxsd/pyfa/pyfajc_query":
			_, _ = w.Write([]byte(`<table id="dataList">
				<tr><th rowspan="2">序号</th><th rowspan="2">学年学期</th><th colspan="12">周次</th></tr>
				<tr><td>1</td><td>2</td><td>3</td><td>4</td><td>5</td><td>6</td><td>7</td><td>8</td><td>9</td><td>10</td><td>11</td><td>12</td></tr>
				<tr><td colspan="14">未查询到数据</td></tr>
			</table>`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	p := New(auth.NewCodec("test-secret-32-chars-minimum-ok"))
	spec := config.SchoolSpec{
		ID:              "mock",
		Driver:          config.DriverQZJXSXD,
		BaseURL:         srv.URL,
		SchedulePath:    "/jsxsd/xskb/xskb_list.do",
		ScheduleTableID: "timetable",
		Capabilities:    []string{"teaching_progress"},
	}
	claims := auth.SessionClaims{
		School:  "mock",
		Account: "1",
		Cookies: []auth.SerializedCookie{{Name: "JSESSIONID", Value: "OK", Path: "/"}},
	}
	res, err := p.FetchTeachingProgress(context.Background(), spec, claims, "")
	if err != nil {
		t.Fatalf("FetchTeachingProgress returned unexpected error: %v", err)
	}
	if len(res.Items) != 0 || res.TermID != "" {
		t.Fatalf("expected empty items and empty TermID on empty progress table, got %+v", res)
	}
}

func TestLoginRejectsNon2xxStatusEvenWithExistingCookies(t *testing.T) {
	sessStatus := http.StatusOK
	loginStatus := http.StatusForbidden
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path + "?" + r.URL.RawQuery {
		case "/Logon.do?method=logon&flag=sess":
			http.SetCookie(w, &http.Cookie{Name: "JSESSIONID", Value: "PREAUTH", Path: "/"})
			w.WriteHeader(sessStatus)
			_, _ = w.Write([]byte("1234567890#11111111111111111111"))
		case "/Logon.do?method=logon":
			http.SetCookie(w, &http.Cookie{Name: "SERVERID", Value: "WAF", Path: "/"})
			w.WriteHeader(loginStatus)
			_, _ = w.Write([]byte("<html><body>Access Denied</body></html>"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	p := New(auth.NewCodec("test-secret-32-chars-minimum-ok"))
	spec := config.SchoolSpec{
		ID:           "mock",
		Driver:       config.DriverQZJXSXD,
		BaseURL:      srv.URL,
		LoginPath:    "/Logon.do?method=logon",
		EncodedLogin: true,
	}

	claims, _, err := p.Login(context.Background(), spec, model.LoginRequest{Account: "test", Password: "pw"})
	apiErr, ok := err.(*model.APIError)
	if !ok || apiErr.HTTPStatus != http.StatusBadGateway || apiErr.Code != "UPSTREAM_ERROR" {
		t.Fatalf("expected 502 UPSTREAM_ERROR on 403 logon response, got claims=%+v err=%#v", claims, err)
	}
	if len(claims.Cookies) != 0 {
		t.Fatalf("expected no session cookies returned on failed logon, got %+v", claims.Cookies)
	}

	sessStatus = http.StatusServiceUnavailable
	claims, _, err = p.Login(context.Background(), spec, model.LoginRequest{Account: "test", Password: "pw"})
	apiErr, ok = err.(*model.APIError)
	if !ok || apiErr.HTTPStatus != http.StatusBadGateway || apiErr.Code != "UPSTREAM_ERROR" {
		t.Fatalf("expected 502 UPSTREAM_ERROR on 503 handshake response, got claims=%+v err=%#v", claims, err)
	}
}

func TestProfileSpacedLabelsAndTrailingColon(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/jsxsd/grxx/xsxx" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte(`<table id="xjkpTable">
			<tr><td>学　号：</td><td>20260001</td><td>姓  名:</td><td>测试学生</td></tr>
			<tr><td>所在学院：</td><td>计算机学院</td><td>专 业：</td><td>软件工程</td></tr>
			<tr><td>班 级：</td><td>软工1班</td><td>入 学 时 间：</td><td>2026-09-01</td></tr>
		</table>`))
	}))
	defer srv.Close()

	p := New(auth.NewCodec("test-secret-32-chars-minimum-ok"))
	spec := config.SchoolSpec{
		ID:           "mock",
		Driver:       config.DriverQZJXSXD,
		BaseURL:      srv.URL,
		Capabilities: []string{"profile"},
	}
	claims := auth.SessionClaims{
		School:  "mock",
		Account: "20260001",
		Cookies: []auth.SerializedCookie{{Name: "JSESSIONID", Value: "OK", Path: "/"}},
	}

	cli, err := restoreClient(spec, claims)
	if err != nil {
		t.Fatalf("restoreClient failed: %v", err)
	}
	prof, enrollYear, err := p.fetchProfileWithEnrollYear(context.Background(), cli, spec, claims.Account)
	if err != nil {
		t.Fatalf("FetchProfile returned unexpected error: %v", err)
	}
	if prof.StudentID != "20260001" || prof.Name != "测试学生" || prof.Academy != "计算机学院" || prof.Major != "软件工程" || prof.ClassName != "软工1班" || enrollYear != "2026" {
		t.Fatalf("unexpected profile parsed from spaced/colon labels: %+v (enrollYear=%q)", prof, enrollYear)
	}

	hMap := buildHeaderIndexFromStrings([]string{" 课 程 名 称 ： ", "Lecture Hours"})
	if hMap["课程名称"] != 0 || hMap["Lecture Hours"] != 1 {
		t.Fatalf("unexpected normalized header index: %+v", hMap)
	}
}

func TestComputePassStatusEdgeCases(t *testing.T) {
	cases := []struct {
		score string
		gpa   string
		want  string
	}{
		{"中", "", "及格"},
		{"中等", "", "及格"},
		{"优", "", "及格"},
		{"通过", "", "及格"},
		{"P", "", "及格"},
		{"pass", "", "及格"},
		{"请评教", "", "请评教"},
		{"未评教", "", "请评教"},
		{"审核中", "", "审核中"},
		{"待审核", "", "待审核"},
		{"缓考", "", "缓考"},
		{"未录入", "", "未录入"},
		{"F", "", "不及格"},
	}
	for _, tc := range cases {
		if got := computePassStatus(tc.score, tc.gpa); got != tc.want {
			t.Errorf("computePassStatus(%q, %q) = %q, want %q", tc.score, tc.gpa, got, tc.want)
		}
	}
}

func TestExtractIdleRoomsBannerAndFlexibleSections(t *testing.T) {
	rawHTML := `<table id="kbtable">
		<tr><td colspan="5">2026-09-07 星期一 空闲教室</td></tr>
		<tr><th rowspan="2">教室</th><th colspan="2">星期一</th><th colspan="2">星期二</th></tr>
		<tr><th>01～02节</th><th>3-4节</th><th>01-02</th><th>5</th></tr>
		<tr><td>雨母201</td><td>高等数学</td><td></td><td></td><td></td></tr>
		<tr><td>雨母202</td><td></td><td>大学英语</td><td></td><td>大学体育</td></tr>
		<tr><td colspan="5">没有找到数据</td></tr>
	</table>`
	doc, err := html.Parse(strings.NewReader(rawHTML))
	if err != nil {
		t.Fatal(err)
	}
	s12 := extractIdleRoomsFromGrid(doc, 1, 1, 2)
	if len(s12) != 1 || s12[0].Name != "雨母202" {
		t.Fatalf("Monday 1-2 idle = %+v, want [雨母202]", s12)
	}
	s34 := extractIdleRoomsFromGrid(doc, 1, 3, 4)
	if len(s34) != 1 || s34[0].Name != "雨母201" {
		t.Fatalf("Monday 3-4 idle = %+v, want [雨母201]", s34)
	}
	tue56 := extractIdleRoomsFromGrid(doc, 2, 5, 6)
	if len(tue56) != 1 || tue56[0].Name != "雨母201" {
		t.Fatalf("Tuesday 5-6 idle = %+v, want [雨母201]", tue56)
	}
}

func TestTextbooksPropagatesSessionExpiredFromQR(t *testing.T) {
	htmlRedirect := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/jsxsd/nxsjc/xsjczm":
			_, _ = w.Write([]byte(`<table><tr><th>课程</th><th>教材名称</th></tr></table>`))
		case "/jsxsd/nxsjc/xsjcqr":
			if htmlRedirect {
				_, _ = w.Write([]byte(`<html><head><title>统一身份认证登录</title></head><body><form id="loginForm"><input id="userAccount"/></form></body></html>`))
				return
			}
			w.WriteHeader(http.StatusUnauthorized)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	p := New(auth.NewCodec("test-secret-32-chars-minimum-ok"))
	spec := config.SchoolSpec{
		ID:                 "mock",
		Driver:             config.DriverQZJXSXD,
		BaseURL:            srv.URL,
		Capabilities:       []string{"textbooks"},
		TextbookPathPrefix: "/jsxsd/nxsjc",
	}
	claims := auth.SessionClaims{
		School:  "mock",
		Account: "1",
		Cookies: []auth.SerializedCookie{{Name: "JSESSIONID", Value: "OK", Path: "/"}},
	}

	if _, err := p.FetchTextbooks(context.Background(), spec, claims, "2026-2027-1", "", ""); err == nil {
		t.Fatal("expected error when /xsjcqr returns 401")
	} else if apiErr, ok := err.(*model.APIError); !ok || apiErr.HTTPStatus != http.StatusUnauthorized || apiErr.Code != "SESSION_EXPIRED" {
		t.Fatalf("expected 401 SESSION_EXPIRED on /xsjcqr 401, got %#v", err)
	}

	htmlRedirect = true
	if _, err := p.FetchTextbooks(context.Background(), spec, claims, "2026-2027-1", "", ""); err == nil {
		t.Fatal("expected error when /xsjcqr returns login HTML")
	} else if apiErr, ok := err.(*model.APIError); !ok || apiErr.HTTPStatus != http.StatusUnauthorized || apiErr.Code != "SESSION_EXPIRED" {
		t.Fatalf("expected 401 SESSION_EXPIRED on /xsjcqr login HTML, got %#v", err)
	}
}

func TestFetchProfileStructuralSectionsAndHeaders(t *testing.T) {
	htmlWithBannerSection := `<html><body>
	<table id="xjkpTable">
		<tr><td>院系：信息学院</td><td>专业：软件工程</td><td>班级：软工2301</td><td>学号：20230001</td></tr>
		<tr><td>姓名</td><td>张三</td><td>性别</td><td>男</td><td>出生日期</td><td>2005-03-15</td><td>入学日期</td><td>20230901</td></tr>
		<tr><td colspan="8">家庭成员情况</td></tr>
		<tr><td>姓名</td><td>与本人关系</td><td>性别</td><td>工作单位</td><td>出生日期</td><td>联系电话</td><td>职务</td><td>备注</td></tr>
		<tr><td>张大明</td><td>父子</td><td>男</td><td>某公司</td><td>1978-01-01</td><td>13800000000</td><td>工程师</td><td></td></tr>
	</table>
	</body></html>`

	htmlEmptyNameBeforeBanner := `<html><body>
	<table id="xjkpTable">
		<tr><td>学号：20230002</td></tr>
		<tr><td>姓名</td><td></td><td>性别</td><td>女</td></tr>
		<tr><td colspan="4">家庭成员情况</td></tr>
		<tr><td>姓名</td><td>与本人关系</td><td>工作单位</td><td>联系电话</td></tr>
	</table>
	</body></html>`

	htmlWithRowspanAndResumedSection := `<html><body>
	<table id="xjkpTable">
		<tr><td colspan="6">个人基本信息</td></tr>
		<tr><td>学号</td><td>20240003</td><td>姓名</td><td></td><td>性别</td><td>女</td></tr>
		<tr><td rowspan="3">家庭成员</td><td>姓名</td><td>与本人关系</td><td>工作单位</td><td>出生日期</td><td>联系电话</td></tr>
		<tr><td>李四</td><td>母女</td><td>某医院</td><td>1979-05-01</td><td>13900000000</td></tr>
		<tr><td>李三</td><td>父女</td><td>某学校</td><td>1977-08-02</td><td>13700000000</td></tr>
		<tr><td colspan="6">入学信息</td></tr>
		<tr><td>入学日期</td><td>20240901</td><td>班级</td><td>软工2402</td><td></td><td></td></tr>
	</table>
	</body></html>`

	htmlWithPureTHHeader := `<html><body>
	<table id="xjkpTable">
		<tr><th>姓名</th><th>与本人关系</th></tr>
		<tr><td>姓名</td><td>王五</td></tr>
	</table>
	</body></html>`

	var body string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()

	p := New(auth.NewCodec("test-secret-32-chars-minimum-ok"))
	spec := config.SchoolSpec{
		ID:           "mock",
		Driver:       config.DriverQZJXSXD,
		BaseURL:      srv.URL,
		Capabilities: []string{"profile"},
	}
	claims := auth.SessionClaims{
		School:  "mock",
		Account: "20230001",
		Cookies: []auth.SerializedCookie{{Name: "JSESSIONID", Value: "OK", Path: "/"}},
	}
	cli, err := restoreClient(spec, claims)
	if err != nil {
		t.Fatalf("restoreClient failed: %v", err)
	}

	body = htmlWithBannerSection
	prof, enrollYear, err := p.fetchProfileWithEnrollYear(context.Background(), cli, spec, claims.Account)
	if err != nil {
		t.Fatalf("fetchProfileWithEnrollYear (banner) failed: %v", err)
	}
	if prof.Name != "张三" || prof.Gender != "男" || prof.BirthDate != "2005-03-15" || enrollYear != "2023" {
		t.Fatalf("expected top personal info preserved, got %+v (enrollYear=%q)", prof, enrollYear)
	}

	body = htmlEmptyNameBeforeBanner
	prof2, _, err := p.fetchProfileWithEnrollYear(context.Background(), cli, spec, "20230002")
	if err != nil {
		t.Fatalf("fetchProfileWithEnrollYear (empty name + banner) failed: %v", err)
	}
	if prof2.Name != "" {
		t.Fatalf("expected family section skipped structurally, got Name=%q", prof2.Name)
	}

	body = htmlWithRowspanAndResumedSection
	prof3, enrollYear3, err := p.fetchProfileWithEnrollYear(context.Background(), cli, spec, "20240003")
	if err != nil {
		t.Fatalf("fetchProfileWithEnrollYear (rowspan + resumed) failed: %v", err)
	}
	if prof3.Name != "" || prof3.ClassName != "软工2402" || enrollYear3 != "2024" {
		t.Fatalf("expected rowspan family block skipped and resumed personal info parsed, got %+v (enrollYear=%q)", prof3, enrollYear3)
	}

	body = htmlWithPureTHHeader
	prof4, _, err := p.fetchProfileWithEnrollYear(context.Background(), cli, spec, "20240004")
	if err != nil {
		t.Fatalf("fetchProfileWithEnrollYear (TH header) failed: %v", err)
	}
	if prof4.Name != "王五" {
		t.Fatalf("expected pure <th> header skipped, got Name=%q", prof4.Name)
	}
}
