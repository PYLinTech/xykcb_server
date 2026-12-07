package qzjsxsd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/html"

	"xykcb-server/internal/auth"
	"xykcb-server/internal/cache"
	"xykcb-server/internal/config"
	"xykcb-server/internal/httpclient"
	"xykcb-server/internal/model"
	"xykcb-server/internal/parser"
)

var (
	reTotalCredits = regexp.MustCompile(`所修总学分\s*[:：]\s*([0-9.]+)`)
	reAvgGPA       = regexp.MustCompile(`平均学分绩点\s*[:：]\s*([0-9.]+)`)
	reAvgScore     = regexp.MustCompile(`平均成绩\s*[:：]\s*([0-9.]+)`)
	reShowWeek     = regexp.MustCompile(`第\s*(\d+)\s*周(?:</[^>]+>)?\s*/\s*(\d+)\s*周`)
	reZhTerm       = regexp.MustCompile(`(\d{4})\s*年\s*([秋春夏])\s*季学期`)
	reLegendPair   = regexp.MustCompile(`\[([^\[\]]+)\]\s*([^\s,，;；\[]+)`)
	reDigitsRun          = regexp.MustCompile(`^\d+$`)
	reSectionPair        = regexp.MustCompile(`^(\d{2})(\d{2})节?$`)
	replacerLabelSpace   = strings.NewReplacer(" ", "", "\t", "", "　", "", "\u00a0", "")
	replacerSectionLabel = strings.NewReplacer("第", "", "小节", "", "节", "", " ", "", "\t", "")
	shanghaiLoc          = time.FixedZone("Asia/Shanghai", 8*3600)
)

func unsupportedCapabilityError(name string) error {
	return model.NewAPIError(http.StatusNotImplemented, "UNSUPPORTED_CAPABILITY", name+" endpoint is not supported for this school", nil)
}

func checkPageOK(res httpclient.Response, doc *html.Node) error {
	if res.Status == http.StatusUnauthorized {
		return model.NewAPIError(http.StatusUnauthorized, "SESSION_EXPIRED", "Upstream school session expired", nil)
	}
	if res.Status < 200 || res.Status >= 300 {
		return model.NewAPIError(http.StatusBadGateway, "UPSTREAM_ERROR", "Upstream school portal returned unexpected HTTP status", nil)
	}
	raw := res.Bytes
	if doc == nil {
		doc, _ = html.Parse(bytes.NewReader(raw))
	}
	if isLoginPage(res.URL, doc, raw) {
		return model.NewAPIError(http.StatusUnauthorized, "SESSION_EXPIRED", "Upstream school session expired", nil)
	}
	if bytes.Contains(raw, []byte("非法访问")) {
		return model.NewAPIError(http.StatusNotImplemented, "UNSUPPORTED_CAPABILITY", "This feature is not accessible on the school portal", nil)
	}
	if bytes.Contains(raw, []byte("操作系统过于频繁")) {
		return model.NewAPIError(http.StatusTooManyRequests, "RATE_LIMITED", "Upstream school portal rate-limited the request", nil)
	}
	return nil
}

// FetchProfile fetches student profile fields from /jsxsd/grxx/xsxx (#xjkpTable).
func (p *Provider) FetchProfile(ctx context.Context, spec config.SchoolSpec, claims auth.SessionClaims) (model.UserProfile, error) {
	if !spec.HasCapability("profile") {
		return model.UserProfile{}, unsupportedCapabilityError("Profile")
	}
	client, err := restoreClient(spec, claims)
	if err != nil {
		return model.UserProfile{}, err
	}
	prof, _, err := p.fetchProfileWithEnrollYear(ctx, client, spec, claims.Account)
	return prof, err
}

func (p *Provider) fetchProfileWithClient(ctx context.Context, client *httpclient.Client, spec config.SchoolSpec, fallbackAccount string) (model.UserProfile, error) {
	prof, _, err := p.fetchProfileWithEnrollYear(ctx, client, spec, fallbackAccount)
	return prof, err
}

func (p *Provider) fetchProfileWithEnrollYear(ctx context.Context, client *httpclient.Client, spec config.SchoolSpec, fallbackAccount string) (model.UserProfile, string, error) {
	res, err := client.Get(ctx, "/jsxsd/grxx/xsxx", nil)
	if err != nil {
		return model.UserProfile{}, "", err
	}
	doc, err := html.Parse(bytes.NewReader(res.Bytes))
	if err != nil {
		return model.UserProfile{}, "", model.NewAPIError(http.StatusBadGateway, "UPSTREAM_ERROR", "Failed to parse profile HTML", err)
	}
	if err := checkPageOK(res, doc); err != nil {
		return model.UserProfile{}, "", err
	}

	table := parser.FindElementByID(doc, "table", "xjkpTable")
	if table == nil {
		return model.UserProfile{
			School:    spec.ID,
			StudentID: fallbackAccount,
		}, "", nil
	}

	profile, enrollYear := parseXJCardProfile(table, spec.ID, fallbackAccount)
	return profile, enrollYear, nil
}

func splitInlineKV(txt string) (string, string, bool) {
	if idx := strings.Index(txt, "："); idx > 0 {
		k := strings.TrimSpace(txt[:idx])
		v := strings.TrimSpace(txt[idx+len("："):])
		return k, v, true
	}
	if idx := strings.Index(txt, ":"); idx > 0 {
		k := strings.TrimSpace(txt[:idx])
		v := strings.TrimSpace(txt[idx+1:])
		return k, v, true
	}
	return "", "", false
}

func parseCellSpan(cell *html.Node, attr string) int {
	n, err := strconv.Atoi(strings.TrimSpace(parser.Attr(cell, attr)))
	if err != nil || n < 1 {
		return 1
	}
	return n
}

func isAllTHCells(cells []*html.Node) bool {
	if len(cells) == 0 {
		return false
	}
	for _, c := range cells {
		if !strings.EqualFold(c.Data, "th") {
			return false
		}
	}
	return true
}

func isNonPersonalSection(raw string) bool {
	key := normalizeLabelKey(raw)
	if key == "" {
		return false
	}
	for _, kw := range []string{
		"家庭", "成员", "亲属", "社会关系", "紧急联系", "联系人",
		"简历", "经历", "奖惩", "异动", "变动",
	} {
		if strings.Contains(key, kw) {
			return true
		}
	}
	return false
}

func isPersonalSection(raw string) bool {
	key := normalizeLabelKey(raw)
	if key == "" {
		return false
	}
	for _, kw := range []string{"基本", "个人", "学籍", "入学", "在校"} {
		if strings.Contains(key, kw) {
			return true
		}
	}
	return false
}

func parseXJCardProfile(table *html.Node, schoolID, fallbackAccount string) (model.UserProfile, string) {
	profile := model.UserProfile{
		School:    schoolID,
		StudentID: fallbackAccount,
	}
	enrollYear := ""
	parsedStudentID := false
	inIgnoredSection := false
	ignoredRowsRemaining := 0

	for _, row := range parser.TableRows(table) {
		if ignoredRowsRemaining > 0 {
			ignoredRowsRemaining--
			continue
		}

		cells := parser.DirectChildren(row, "th", "td")
		if len(cells) == 0 {
			continue
		}

		// Full-width section banner row (e.g. <td colspan="6">家庭成员情况</td>).
		if len(cells) == 1 {
			banner := parser.TextContent(cells[0])
			if _, _, hasKV := splitInlineKV(banner); !hasKV {
				if isNonPersonalSection(banner) {
					inIgnoredSection = true
				} else if isPersonalSection(banner) {
					inIgnoredSection = false
				}
				continue
			}
		}

		// Left-side vertical category cell spanning multiple rows (e.g. <td rowspan="4">家庭成员</td>).
		if firstSpan := parseCellSpan(cells[0], "rowspan"); firstSpan > 1 {
			sectionTitle := parser.TextContent(cells[0])
			if isNonPersonalSection(sectionTitle) {
				ignoredRowsRemaining = firstSpan - 1
				continue
			}
			if isPersonalSection(sectionTitle) {
				inIgnoredSection = false
			}
		}

		if inIgnoredSection || isAllTHCells(cells) {
			continue
		}

		for i := 0; i < len(cells); i++ {
			txt := parser.TextContent(cells[i])
			if txt == "" {
				continue
			}
			// Inline "键：值" cells (row 2 header: 院系/专业/学制/班级/学号).
			if k, v, hasKV := splitInlineKV(txt); hasKV {
				if v != "" {
					assignProfileKV(&profile, &enrollYear, &parsedStudentID, k, v)
					continue
				}
				txt = k
			}
			// Adjacent label -> value cells (rows 3+: 姓名/性别/出生日期/入学日期).
			if i+1 < len(cells) {
				nextVal := parser.TextContent(cells[i+1])
				if assignProfileKV(&profile, &enrollYear, &parsedStudentID, txt, nextVal) {
					i++
				}
			}
		}
	}

	return profile, enrollYear
}

func assignProfileKV(p *model.UserProfile, enrollYear *string, parsedStudentID *bool, key, val string) bool {
	if val == "" {
		return false
	}
	switch normalizeLabelKey(key) {
	case "学号":
		if parsedStudentID != nil && *parsedStudentID {
			return false
		}
		p.StudentID = val
		if parsedStudentID != nil {
			*parsedStudentID = true
		}
		return true
	case "姓名":
		if p.Name != "" {
			return false
		}
		p.Name = val
		return true
	case "性别":
		if p.Gender != "" {
			return false
		}
		p.Gender = val
		return true
	case "院系", "学院", "所在学院":
		if p.Academy != "" {
			return false
		}
		p.Academy = val
		return true
	case "专业":
		if p.Major != "" {
			return false
		}
		p.Major = val
		return true
	case "班级":
		if p.ClassName != "" {
			return false
		}
		p.ClassName = val
		return true
	case "出生日期":
		if p.BirthDate != "" {
			return false
		}
		p.BirthDate = val
		return true
	case "入学日期", "入学时间":
		if enrollYear != nil && *enrollYear == "" && len(val) >= 4 {
			if _, err := strconv.Atoi(val[:4]); err == nil {
				*enrollYear = val[:4]
				return true
			}
		}
		return false
	default:
		return false
	}
}

func normalizeLabelKey(raw string) string {
	s := parser.CleanText(raw)
	s = replacerLabelSpace.Replace(s)
	return strings.TrimRight(s, ":：")
}

// FetchGrades fetches normalized academic grades and GPA/credit totals from /jsxsd/kscj/cjcx_list.
func (p *Provider) FetchGrades(ctx context.Context, spec config.SchoolSpec, claims auth.SessionClaims, termID, mode string) (model.GradesResponse, error) {
	if !spec.HasCapability("grades") {
		return model.GradesResponse{}, unsupportedCapabilityError("Grades")
	}
	client, err := restoreClient(spec, claims)
	if err != nil {
		return model.GradesResponse{}, err
	}

	normalizedMode := "all"
	xsfs := "all"
	if strings.EqualFold(strings.TrimSpace(mode), "best") {
		normalizedMode = "best"
		xsfs = "max"
	}
	targetTerm := strings.TrimSpace(termID)

	subCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var (
		terms      []model.TermMeta
		qUnauthErr error
		listRes    httpclient.Response
		listErr    error
		wg         sync.WaitGroup
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		qRes, qErr := client.Get(subCtx, "/jsxsd/kscj/cjcx_query", nil)
		if qErr != nil {
			if isUnauthorizedErr(qErr) {
				qUnauthErr = qErr
				cancel()
			}
			return
		}
		qDoc, parseErr := html.Parse(bytes.NewReader(qRes.Bytes))
		if parseErr != nil {
			return
		}
		if chkErr := checkPageOK(qRes, qDoc); chkErr != nil {
			if isUnauthorizedErr(chkErr) {
				qUnauthErr = chkErr
				cancel()
			}
			return
		}
		terms, _ = extractTermOptions(qDoc, spec)
	}()
	go func() {
		defer wg.Done()
		fields := url.Values{}
		fields.Set("kksj", targetTerm)
		fields.Set("kcxz", "")
		fields.Set("kcmc", "")
		fields.Set("xsfs", xsfs)
		listRes, listErr = client.PostForm(subCtx, "/jsxsd/kscj/cjcx_list", fields, nil)
		if listErr != nil {
			cancel()
		}
	}()
	wg.Wait()

	if qUnauthErr != nil {
		return model.GradesResponse{}, qUnauthErr
	}
	if listErr != nil {
		return model.GradesResponse{}, listErr
	}
	doc, err := html.Parse(bytes.NewReader(listRes.Bytes))
	if err != nil {
		return model.GradesResponse{}, model.NewAPIError(http.StatusBadGateway, "UPSTREAM_ERROR", "Failed to parse grades HTML", err)
	}
	if err := checkPageOK(listRes, doc); err != nil {
		return model.GradesResponse{}, err
	}

	avgGPA := firstSubmatchBytes(reAvgGPA, listRes.Bytes)
	avgScore := firstSubmatchBytes(reAvgScore, listRes.Bytes)
	totalCreditsText := firstSubmatchBytes(reTotalCredits, listRes.Bytes)

	items := make([]model.GradeItem, 0)
	var calcCredits, calcGradePoints float64

	if tbl := parser.FindElementByID(doc, "table", "dataList"); tbl != nil {
		rows := parser.TableRows(tbl)
		if len(rows) > 0 {
			cols := buildHeaderIndex(parser.DirectChildren(rows[0], "th", "td"))
			for _, row := range rows[1:] {
				cells := parser.DirectChildren(row, "th", "td")
				if len(cells) < 4 || isNoDataRow(cells) {
					continue
				}
				rowTerm := NormalizeTermID(cellByHeader(cells, cols, "开课学期"))
				courseCode := cellByHeader(cells, cols, "课程编号")
				courseName := cellByHeader(cells, cols, "课程名称")
				score := cellByHeader(cells, cols, "成绩")
				scoreFlag := cellByHeader(cells, cols, "成绩标识")
				creditStr := cellByHeader(cells, cols, "学分")
				gpaStr := cellByHeader(cells, cols, "绩点")
				if courseName == "" && score == "" {
					continue
				}
				passStatus := computePassStatus(score, gpaStr)
				items = append(items, model.GradeItem{
					CourseCode:   courseCode,
					CourseName:   courseName,
					TermID:       rowTerm,
					Credit:       creditStr,
					Score:        score,
					GPA:          gpaStr,
					ScoreFlag:    scoreFlag,
					ExamMethod:   cellByHeader(cells, cols, "考核方式"),
					ExamNature:   cellByHeader(cells, cols, "考试性质"),
					CourseAttr:   cellByHeader(cells, cols, "课程属性"),
					CourseNature: cellByHeader(cells, cols, "课程性质"),
					PassStatus:   passStatus,
				})
				cr, crErr := strconv.ParseFloat(creditStr, 64)
				gp, gpErr := strconv.ParseFloat(gpaStr, 64)
				if crErr == nil && cr > 0 {
					if passStatus == "及格" {
						calcCredits += cr
					}
					if gpErr == nil && gp > 0 {
						calcGradePoints += cr * gp
					}
				}
			}
		}
	}

	if totalCreditsText == "" && calcCredits > 0 {
		totalCreditsText = formatCleanFloat(calcCredits)
	}
	totalGradePoints := ""
	if calcGradePoints > 0 {
		totalGradePoints = formatCleanFloat(calcGradePoints)
	}
	if terms == nil {
		terms = []model.TermMeta{}
	}

	return model.GradesResponse{
		TermID:           targetTerm,
		Mode:             normalizedMode,
		StudentID:        claims.Account,
		AvgGPA:           avgGPA,
		AvgScore:         avgScore,
		TotalCredits:     totalCreditsText,
		TotalGradePoints: totalGradePoints,
		Terms:            terms,
		Items:            items,
	}, nil
}

// FetchSocialGrades fetches proficiency/rank test scores (e.g. CET-4/6) from /jsxsd/kscj/djkscj_list.
func (p *Provider) FetchSocialGrades(ctx context.Context, spec config.SchoolSpec, claims auth.SessionClaims, query string) (model.SocialGradesResponse, error) {
	if !spec.HasCapability("social_grades") {
		return model.SocialGradesResponse{}, unsupportedCapabilityError("Social grades")
	}
	client, err := restoreClient(spec, claims)
	if err != nil {
		return model.SocialGradesResponse{}, err
	}
	res, err := client.Get(ctx, "/jsxsd/kscj/djkscj_list", nil)
	if err != nil {
		return model.SocialGradesResponse{}, err
	}
	doc, err := html.Parse(bytes.NewReader(res.Bytes))
	if err != nil {
		return model.SocialGradesResponse{}, model.NewAPIError(http.StatusBadGateway, "UPSTREAM_ERROR", "Failed to parse social grades HTML", err)
	}
	if err := checkPageOK(res, doc); err != nil {
		return model.SocialGradesResponse{}, err
	}

	qLower := strings.ToLower(strings.TrimSpace(query))
	items := make([]model.SocialGradeItem, 0)
	if tbl := parser.FindElementByID(doc, "table", "dataList"); tbl != nil {
		grid := parser.ExpandTableGrid(tbl)
		if len(grid) > 2 {
			topRow := grid[0]
			subRow := grid[1]
			var (
				idCol, courseCol, dateCol                = -1, -1, -1
				wScoreCol, pScoreCol, oScoreCol, nPctCol = -1, -1, -1, -1
				wGradeCol, pGradeCol, oGradeCol          = -1, -1, -1
			)
			for c := 0; c < len(topRow) && c < len(subRow); c++ {
				top := normalizeLabelKey(topRow[c])
				sub := normalizeLabelKey(subRow[c])
				switch {
				case idCol < 0 && strings.Contains(top, "序号"):
					idCol = c
				case courseCol < 0 && strings.Contains(top, "考级课程"):
					courseCol = c
				case dateCol < 0 && (strings.Contains(top, "考级时间") || strings.Contains(top, "考级日期") || strings.Contains(top, "考试时间") || strings.Contains(top, "开始时间")):
					dateCol = c
				case strings.Contains(top, "分数"):
					switch {
					case wScoreCol < 0 && strings.Contains(sub, "笔试"):
						wScoreCol = c
					case pScoreCol < 0 && strings.Contains(sub, "机试"):
						pScoreCol = c
					case oScoreCol < 0 && strings.Contains(sub, "总成绩"):
						oScoreCol = c
					case nPctCol < 0 && strings.Contains(sub, "非百分"):
						nPctCol = c
					}
				case strings.Contains(top, "等级") && c != courseCol:
					switch {
					case wGradeCol < 0 && strings.Contains(sub, "笔试"):
						wGradeCol = c
					case pGradeCol < 0 && strings.Contains(sub, "机试"):
						pGradeCol = c
					case oGradeCol < 0 && strings.Contains(sub, "总成绩"):
						oGradeCol = c
					}
				}
			}
			cellAt := func(row []string, col int) string {
				if col >= 0 && col < len(row) {
					return strings.TrimSpace(row[col])
				}
				return ""
			}
			for _, row := range grid[2:] {
				if len(row) < 5 {
					continue
				}
				if isNoDataText(row[0]) {
					continue
				}
				idVal := cellAt(row, idCol)
				courseName := cellAt(row, courseCol)
				if isNoDataText(courseName) {
					continue
				}
				written := firstNonEmpty(cellAt(row, wScoreCol), cellAt(row, wGradeCol))
				practice := firstNonEmpty(cellAt(row, pScoreCol), cellAt(row, pGradeCol))
				overall := firstNonEmpty(cellAt(row, oScoreCol), cellAt(row, nPctCol), cellAt(row, oGradeCol))
				gradeName := firstNonEmpty(cellAt(row, oGradeCol), cellAt(row, nPctCol))
				if courseName == "" && overall == "" && gradeName == "" && written == "" && practice == "" {
					continue
				}
				if qLower != "" && !strings.Contains(strings.ToLower(courseName), qLower) {
					continue
				}
				items = append(items, model.SocialGradeItem{
					ID:            idVal,
					CourseName:    courseName,
					GradeName:     gradeName,
					ExamDate:      cellAt(row, dateCol),
					OverallScore:  overall,
					WrittenScore:  written,
					PracticeScore: practice,
				})
			}
		}
	}
	return model.SocialGradesResponse{Items: items}, nil
}

// FetchExams fetches exam arrangements from /jsxsd/xsks/xsksap_list.
func (p *Provider) FetchExams(ctx context.Context, spec config.SchoolSpec, claims auth.SessionClaims, termID, query string) (model.ExamsResponse, error) {
	if !spec.HasCapability("exams") {
		return model.ExamsResponse{}, unsupportedCapabilityError("Exams")
	}
	client, err := restoreClient(spec, claims)
	if err != nil {
		return model.ExamsResponse{}, err
	}
	targetTerm := strings.TrimSpace(termID)
	if targetTerm == "" {
		if tid, ok := p.getCachedCurrentTerm(ctx, spec.BaseURL); ok && tid != "" {
			targetTerm = tid
		} else {
			qRes, qErr := client.Get(ctx, "/jsxsd/xsks/xsksap_query", nil)
			if qErr != nil {
				if isUnauthorizedErr(qErr) {
					return model.ExamsResponse{}, qErr
				}
			} else {
				qDoc, pErr := html.Parse(bytes.NewReader(qRes.Bytes))
				if pErr == nil {
					if chkErr := checkPageOK(qRes, qDoc); chkErr != nil {
						if isUnauthorizedErr(chkErr) {
							return model.ExamsResponse{}, chkErr
						}
					} else {
						_, targetTerm = extractTermOptions(qDoc, spec)
						p.setCachedCurrentTerm(spec.BaseURL, targetTerm)
					}
				}
			}
		}
	}

	fields := url.Values{}
	if targetTerm != "" {
		fields.Set("xnxqid", targetTerm)
	}
	fields.Set("xqlb", "")
	fields.Set("xqlbmc", "")
	res, err := client.PostForm(ctx, "/jsxsd/xsks/xsksap_list", fields, nil)
	if err != nil {
		return model.ExamsResponse{}, err
	}
	doc, err := html.Parse(bytes.NewReader(res.Bytes))
	if err != nil {
		return model.ExamsResponse{}, model.NewAPIError(http.StatusBadGateway, "UPSTREAM_ERROR", "Failed to parse exam arrangement HTML", err)
	}
	if err := checkPageOK(res, doc); err != nil {
		return model.ExamsResponse{}, err
	}

	qLower := strings.ToLower(strings.TrimSpace(query))
	items := make([]model.ExamItem, 0)
	if tbl := parser.FindElementByID(doc, "table", "dataList"); tbl != nil {
		rows := parser.TableRows(tbl)
		if len(rows) > 0 {
			cols := buildHeaderIndex(parser.DirectChildren(rows[0], "th", "td"))
			for _, row := range rows[1:] {
				cells := parser.DirectChildren(row, "th", "td")
				if len(cells) < 4 || isNoDataRow(cells) {
					continue
				}
				code := cellByHeader(cells, cols, "课程编号")
				name := cellByHeader(cells, cols, "课程名称")
				if qLower != "" && !strings.Contains(strings.ToLower(name+code), qLower) {
					continue
				}
				locParts := compactNonEmpty(
					cellByHeader(cells, cols, "校区"),
					firstNonEmpty(cellByHeader(cells, cols, "考试地点"), cellByHeader(cells, cols, "考场")),
				)
				if seat := cellByHeader(cells, cols, "座位号"); seat != "" {
					locParts = append(locParts, "座位"+seat)
				}
				timeText := strings.Join(compactNonEmpty(
					cellByHeader(cells, cols, "考试周次"),
					cellByHeader(cells, cols, "考试星期"),
					cellByHeader(cells, cols, "考试时间"),
				), " ")
				items = append(items, model.ExamItem{
					CourseCode: code,
					CourseName: name,
					Location:   strings.Join(locParts, " "),
					Time:       timeText,
				})
			}
		}
	}
	return model.ExamsResponse{TermID: targetTerm, Items: items}, nil
}

// FetchTrainingPlan fetches guidance (/jsxsd/pyfa/topyfamx) or execution (/jsxsd/pyfa/pyfa_query) curriculum plans.
func (p *Provider) FetchTrainingPlan(ctx context.Context, spec config.SchoolSpec, claims auth.SessionClaims, source, termID, nature, attr, query string) (model.TrainingPlanResponse, error) {
	if !spec.HasCapability("training_plan") {
		return model.TrainingPlanResponse{}, unsupportedCapabilityError("Training plan")
	}
	client, err := restoreClient(spec, claims)
	if err != nil {
		return model.TrainingPlanResponse{}, err
	}

	normSource := "guidance"
	if strings.EqualFold(strings.TrimSpace(source), "execution") {
		normSource = "execution"
	}

	var items []model.TrainingPlanItem
	if normSource == "execution" {
		items, err = p.fetchExecutionPlan(ctx, client)
	} else {
		items, err = p.fetchGuidancePlan(ctx, client)
	}
	if err != nil {
		return model.TrainingPlanResponse{}, err
	}

	termFilter := ""
	if normSource == "execution" {
		termFilter = strings.TrimSpace(termID)
	}
	natFilter := strings.TrimSpace(nature)
	attrFilter := strings.TrimSpace(attr)
	qLower := strings.ToLower(strings.TrimSpace(query))

	filtered := make([]model.TrainingPlanItem, 0, len(items))
	for _, it := range items {
		if termFilter != "" && strings.TrimSpace(it.OpenSemester) != termFilter {
			continue
		}
		if natFilter != "" && !strings.Contains(it.CourseNature, natFilter) {
			continue
		}
		if attrFilter != "" && !strings.Contains(it.CourseAttr, attrFilter) {
			continue
		}
		if qLower != "" && !strings.Contains(strings.ToLower(it.CourseName+it.CourseCode+it.Department+it.CourseSystem), qLower) {
			continue
		}
		filtered = append(filtered, it)
	}
	return model.TrainingPlanResponse{
		Source: normSource,
		TermID: termFilter,
		Items:  filtered,
	}, nil
}

func (p *Provider) fetchGuidancePlan(ctx context.Context, client *httpclient.Client) ([]model.TrainingPlanItem, error) {
	res, err := client.Get(ctx, "/jsxsd/pyfa/topyfamx", nil)
	if err != nil {
		return nil, err
	}
	doc, err := html.Parse(bytes.NewReader(res.Bytes))
	if err != nil {
		return nil, model.NewAPIError(http.StatusBadGateway, "UPSTREAM_ERROR", "Failed to parse guidance training plan HTML", err)
	}
	if err := checkPageOK(res, doc); err != nil {
		return nil, err
	}

	tbl := parser.FindElementByID(doc, "table", "mxh")
	if tbl == nil {
		return []model.TrainingPlanItem{}, nil
	}
	grid := parser.ExpandTableGrid(tbl)
	if len(grid) <= 2 {
		return []model.TrainingPlanItem{}, nil
	}

	// Row 0/1 contain headers: 课程体系(0), 选课组(1), ..., 学分, 学时分类(subcols...), 总学时, 开设学期.
	hRow0 := grid[0]
	hRow1 := grid[1]
	effectiveHeaders := make([]string, len(hRow0))
	var hourLabels []string
	seenHour := map[string]bool{}
	for i := range hRow0 {
		h0 := parser.CleanText(hRow0[i])
		h1 := parser.CleanText(hRow1[i])
		if h1 != "" && h1 != h0 {
			effectiveHeaders[i] = h1
			if strings.Contains(h0, "学时") && !strings.Contains(h1, "总学时") && !seenHour[h1] {
				seenHour[h1] = true
				hourLabels = append(hourLabels, h1)
			}
		} else {
			effectiveHeaders[i] = h0
		}
	}
	colMap := buildHeaderIndexFromStrings(effectiveHeaders)

	items := make([]model.TrainingPlanItem, 0, len(grid)-2)
	for _, row := range grid[2:] {
		code := strByHeader(row, colMap, "课程编号")
		name := strByHeader(row, colMap, "课程名称")
		if code == "" && name == "" {
			continue
		}
		var breakdown []model.HourBreakdownItem
		for _, hl := range hourLabels {
			if hrs := strByHeader(row, colMap, hl); hrs != "" && hrs != "0" {
				breakdown = append(breakdown, model.HourBreakdownItem{
					Name:  hl,
					Hours: hrs,
				})
			}
		}
		items = append(items, model.TrainingPlanItem{
			CourseCode:    code,
			CourseName:    name,
			Credit:        strByHeader(row, colMap, "学分"),
			TotalHours:    strByHeader(row, colMap, "总学时"),
			OpenSemester:  parser.NormalizeOpenSemester(NormalizeTermID(strByHeader(row, colMap, "开设学期"))),
			CourseAttr:    strByHeader(row, colMap, "课程属性"),
			CourseNature:  strByHeader(row, colMap, "课程性质"),
			CourseSystem:  strByHeader(row, colMap, "课程体系"),
			WhetherToTest: strByHeader(row, colMap, "完成情况"),
			HourBreakdown: breakdown,
		})
	}
	return items, nil
}

func (p *Provider) fetchExecutionPlan(ctx context.Context, client *httpclient.Client) ([]model.TrainingPlanItem, error) {
	res, err := client.Get(ctx, "/jsxsd/pyfa/pyfa_query", nil)
	if err != nil {
		return nil, err
	}
	doc, err := html.Parse(bytes.NewReader(res.Bytes))
	if err != nil {
		return nil, model.NewAPIError(http.StatusBadGateway, "UPSTREAM_ERROR", "Failed to parse execution plan HTML", err)
	}
	if err := checkPageOK(res, doc); err != nil {
		return nil, err
	}
	tbl := parser.FindElementByID(doc, "table", "dataList")
	if tbl == nil {
		return []model.TrainingPlanItem{}, nil
	}
	rows := parser.TableRows(tbl)
	if len(rows) <= 1 {
		return []model.TrainingPlanItem{}, nil
	}
	cols := buildHeaderIndex(parser.DirectChildren(rows[0], "th", "td"))
	items := make([]model.TrainingPlanItem, 0, len(rows)-1)
	for _, row := range rows[1:] {
		cells := parser.DirectChildren(row, "th", "td")
		if len(cells) < 4 || isNoDataRow(cells) {
			continue
		}
		items = append(items, model.TrainingPlanItem{
			CourseCode:    cellByHeader(cells, cols, "课程编号"),
			CourseName:    cellByHeader(cells, cols, "课程名称"),
			Credit:        cellByHeader(cells, cols, "学分"),
			TotalHours:    cellByHeader(cells, cols, "总学时"),
			OpenSemester:  NormalizeTermID(cellByHeader(cells, cols, "开课学期")),
			CourseAttr:    cellByHeader(cells, cols, "课程属性"),
			CourseNature:  cellByHeader(cells, cols, "课程性质"),
			EvalMethod:    cellByHeader(cells, cols, "考核方式"),
			Department:    cellByHeader(cells, cols, "开课单位"),
			WhetherToTest: cellByHeader(cells, cols, "是否考试"),
		})
	}
	return items, nil
}

// FetchTeachingProgress fetches weekly teaching schedule progress from /jsxsd/pyfa/pyfajc_query.
func (p *Provider) FetchTeachingProgress(ctx context.Context, spec config.SchoolSpec, claims auth.SessionClaims, termID string) (model.TeachingProgressResponse, error) {
	if !spec.HasCapability("teaching_progress") {
		return model.TeachingProgressResponse{}, unsupportedCapabilityError("Teaching progress")
	}
	client, err := restoreClient(spec, claims)
	if err != nil {
		return model.TeachingProgressResponse{}, err
	}

	targetTerm := strings.TrimSpace(termID)
	baseKey := strings.TrimRight(strings.TrimSpace(spec.BaseURL), "/")
	hwCached, hasHW := p.homeWeekCache.GetWithContext(ctx, "homeWeek|"+baseKey)
	ctCached, hasCT := p.getCachedCurrentTerm(ctx, spec.BaseURL)

	curWeek := 0
	if hasHW {
		curWeek = hwCached.CurrentWeek
	}
	currentTerm := ""
	if hasCT {
		currentTerm = ctCached
		if targetTerm == "" {
			targetTerm = currentTerm
		}
	}

	subCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var (
		res       httpclient.Response
		doc       *html.Node
		pageErr   error
		hwErr     error
		termsErr  error
		termsRes  model.TermsResponse
		needTerms = !hasCT && (targetTerm == "" || (hasHW && curWeek > 0))
		wg        sync.WaitGroup
	)
	wg.Add(1)
	go func() {
		defer wg.Done()
		var getErr error
		res, getErr = client.Get(subCtx, "/jsxsd/pyfa/pyfajc_query", nil)
		if getErr != nil {
			pageErr = getErr
			cancel()
			return
		}
		parsedDoc, parseErr := html.Parse(bytes.NewReader(res.Bytes))
		if parseErr != nil {
			pageErr = model.NewAPIError(http.StatusBadGateway, "UPSTREAM_ERROR", "Failed to parse teaching progress HTML", parseErr)
			cancel()
			return
		}
		if chkErr := checkPageOK(res, parsedDoc); chkErr != nil {
			pageErr = chkErr
			cancel()
			return
		}
		doc = parsedDoc
	}()

	if !hasHW {
		wg.Add(1)
		go func() {
			defer wg.Done()
			hw, hErr := p.getHomeCurrentWeek(subCtx, client, spec)
			if hErr != nil {
				hwErr = hErr
				if isUnauthorizedErr(hErr) {
					cancel()
				}
				return
			}
			curWeek = hw.CurrentWeek
			if targetTerm != "" && !hasCT && curWeek > 0 {
				var tErr error
				termsRes, tErr = p.fetchTermsWithClient(subCtx, client, spec)
				if tErr != nil {
					termsErr = tErr
					if isUnauthorizedErr(tErr) {
						cancel()
					}
				}
			}
		}()
	}

	if needTerms {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var tErr error
			termsRes, tErr = p.fetchTermsWithClient(subCtx, client, spec)
			if tErr != nil {
				termsErr = tErr
				if isUnauthorizedErr(tErr) {
					cancel()
				}
			}
		}()
	}
	wg.Wait()

	if isUnauthorizedErr(pageErr) {
		return model.TeachingProgressResponse{}, pageErr
	}
	if isUnauthorizedErr(hwErr) {
		return model.TeachingProgressResponse{}, hwErr
	}
	if isUnauthorizedErr(termsErr) {
		return model.TeachingProgressResponse{}, termsErr
	}
	if pageErr != nil {
		return model.TeachingProgressResponse{}, pageErr
	}
	if !hasCT && termsErr == nil && termsRes.CurrentTermID != "" {
		currentTerm = termsRes.CurrentTermID
		if targetTerm == "" {
			targetTerm = currentTerm
		}
	}

	legend := parseProgressLegend(res.Bytes)
	items := make([]model.TeachingProgressItem, 0)

	if tbl := parser.FindElementByID(doc, "table", "dataList"); tbl != nil {
		rows := parser.TableRows(tbl)
		var weekHeaders []string
		weekHeaderRowIdx := -1
		for idx, row := range rows {
			cells := parser.DirectChildren(row, "th", "td")
			if len(cells) >= 10 && reDigitsRun.MatchString(parser.TextContent(cells[0])) {
				weekHeaders = make([]string, len(cells))
				for i, c := range cells {
					weekHeaders[i] = parser.TextContent(c)
				}
				weekHeaderRowIdx = idx
				break
			}
		}

		// Data rows have col0="+", col1="YYYY年[秋|春|夏]季学期" (or YYYY-YYYY-N), col2..N=weekly symbols.
		var fallbackRow []*html.Node
		for idx, row := range rows {
			if idx == weekHeaderRowIdx {
				continue
			}
			cells := parser.DirectChildren(row, "th", "td")
			if len(cells) < 6 || isNoDataRow(cells) {
				continue
			}
			rowTerm := NormalizeTermID(parser.TextContent(cells[1]))
			if !reTermCode.MatchString(rowTerm) {
				continue
			}
			if fallbackRow == nil {
				fallbackRow = cells
			}
			if targetTerm != "" && rowTerm != targetTerm {
				continue
			}
			if targetTerm == "" {
				targetTerm = rowTerm
			}
			items = buildProgressItems(cells, weekHeaders, legend, currentTerm == targetTerm, curWeek)
			break
		}
		if len(items) == 0 && len(fallbackRow) > 0 && targetTerm == "" {
			targetTerm = NormalizeTermID(parser.TextContent(fallbackRow[1]))
			items = buildProgressItems(fallbackRow, weekHeaders, legend, currentTerm == targetTerm, curWeek)
		}
	}

	return model.TeachingProgressResponse{
		TermID: targetTerm,
		Items:  items,
	}, nil
}

func buildProgressItems(cells []*html.Node, weekHeaders []string, legend map[string]string, isCurrentTerm bool, curWeek int) []model.TeachingProgressItem {
	items := make([]model.TeachingProgressItem, 0, len(cells)-2)
	for i := 2; i < len(cells); i++ {
		sym := parser.TextContent(cells[i])
		if sym == "" {
			continue
		}
		wkStr := strconv.Itoa(i - 1)
		if i-2 < len(weekHeaders) && weekHeaders[i-2] != "" {
			wkStr = weekHeaders[i-2]
		}
		wkNum, _ := strconv.Atoi(wkStr)
		label := expandProgressSymbol(sym, legend)
		items = append(items, model.TeachingProgressItem{
			Week:         wkStr,
			ProgressName: label,
			IsCurrent:    isCurrentTerm && curWeek > 0 && wkNum == curWeek,
		})
	}
	return items
}

func parseProgressLegend(rawHTML []byte) map[string]string {
	m := map[string]string{
		"★": "军训",
		"L": "理论教学",
		"K": "考试",
		"@": "课程设计",
		"⊥": "金工实习",
		"～": "毕业设计",
		"&": "毕业实习",
		"☆": "补课复习周",
		"◆": "临床实习",
		"文": "毕业论文",
		"》": "认识实习",
		"习": "实习",
		"×": "生产实习",
		"※": "电工电子实习",
		"#": "毕业答辩",
		"$": "待成立",
	}
	for _, sub := range reLegendPair.FindAllSubmatch(rawHTML, -1) {
		k := strings.TrimSpace(string(sub[1]))
		v := strings.TrimSpace(string(sub[2]))
		if k != "" && v != "" {
			m[k] = v
		}
	}
	return m
}

func expandProgressSymbol(sym string, legend map[string]string) string {
	if label, ok := legend[sym]; ok {
		return label
	}
	var names []string
	for _, r := range sym {
		rs := string(r)
		if strings.TrimSpace(rs) == "" {
			continue
		}
		if label, ok := legend[rs]; ok {
			names = append(names, label)
		} else {
			names = append(names, rs)
		}
	}
	if len(names) > 0 {
		return strings.Join(names, "/")
	}
	return sym
}

// FetchAcademicWarnings fetches student academic warning records from /jsxsd/xsxj/xsyjxx.do.
func (p *Provider) FetchAcademicWarnings(ctx context.Context, spec config.SchoolSpec, claims auth.SessionClaims) (model.AcademicWarningsResponse, error) {
	if !spec.HasCapability("academic_warnings") {
		return model.AcademicWarningsResponse{}, unsupportedCapabilityError("Academic warnings")
	}
	client, err := restoreClient(spec, claims)
	if err != nil {
		return model.AcademicWarningsResponse{}, err
	}
	res, err := client.Get(ctx, "/jsxsd/xsxj/xsyjxx.do", nil)
	if err != nil {
		return model.AcademicWarningsResponse{}, err
	}
	doc, err := html.Parse(bytes.NewReader(res.Bytes))
	if err != nil {
		return model.AcademicWarningsResponse{}, model.NewAPIError(http.StatusBadGateway, "UPSTREAM_ERROR", "Failed to parse academic warnings HTML", err)
	}
	if err := checkPageOK(res, doc); err != nil {
		return model.AcademicWarningsResponse{}, err
	}

	items := make([]model.AcademicWarningItem, 0)
	for _, tbl := range parser.FindElements(doc, "table", "") {
		rows := parser.TableRows(tbl)
		if len(rows) <= 1 {
			continue
		}
		cols := buildHeaderIndex(parser.DirectChildren(rows[0], "th", "td"))
		if _, ok := cols["预警名称"]; !ok {
			continue
		}
		for _, row := range rows[1:] {
			cells := parser.DirectChildren(row, "th", "td")
			if len(cells) < 4 || isNoDataRow(cells) {
				continue
			}
			cond := cellByHeader(cells, cols, "预警条件")
			objName := cellByHeader(cells, cols, "对象名称")
			actualVal := cellByHeader(cells, cols, "实际值")
			detail := strings.Join(compactNonEmpty(objName, actualVal), ":")
			items = append(items, model.AcademicWarningItem{
				ID:          cellByHeader(cells, cols, "序号"),
				TermID:      NormalizeTermID(cellByHeader(cells, cols, "预警学期")),
				MajorName:   firstNonEmpty(cond, detail),
				WarningName: cellByHeader(cells, cols, "预警名称"),
				ResultName:  firstNonEmpty(cellByHeader(cells, cols, "处理结果"), cellByHeader(cells, cols, "提示信息")),
			})
		}
		break
	}
	return model.AcademicWarningsResponse{Items: items}, nil
}

// FetchTextbooks fetches textbooks by merging /jsxsd/nxsjcByNhdx/xsjczm and xsjcqr.
func (p *Provider) FetchTextbooks(ctx context.Context, spec config.SchoolSpec, claims auth.SessionClaims, termID, query, course string) (model.TextbooksResponse, error) {
	if !spec.HasCapability("textbooks") {
		return model.TextbooksResponse{}, unsupportedCapabilityError("Textbooks")
	}
	client, err := restoreClient(spec, claims)
	if err != nil {
		return model.TextbooksResponse{}, err
	}

	targetTerm := strings.TrimSpace(termID)
	if targetTerm == "" {
		if tid, ok := p.getCachedCurrentTerm(ctx, spec.BaseURL); ok && tid != "" {
			targetTerm = tid
		} else {
			termsRes, tErr := p.fetchTermsWithClient(ctx, client, spec)
			if tErr != nil {
				return model.TextbooksResponse{}, tErr
			}
			targetTerm = termsRes.CurrentTermID
		}
	}
	yearParam := targetTerm
	if len(yearParam) >= 9 {
		yearParam = yearParam[:9]
	}

	prefix := strings.TrimRight(firstNonEmpty(spec.TextbookPathPrefix, "/jsxsd/nxsjc"), "/")

	subCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var (
		zmRes, qrRes httpclient.Response
		zmErr, qrErr error
		wg           sync.WaitGroup
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		zmRes, zmErr = client.PostForm(subCtx, prefix+"/xsjczm", url.Values{"xnxqid": {yearParam}}, nil)
		if isUnauthorizedErr(zmErr) {
			cancel()
		}
	}()
	go func() {
		defer wg.Done()
		qrRes, qrErr = client.PostForm(subCtx, prefix+"/xsjcqr", url.Values{"xnxqid": {targetTerm}}, nil)
		if isUnauthorizedErr(qrErr) {
			cancel()
		}
	}()
	wg.Wait()

	if isUnauthorizedErr(zmErr) {
		return model.TextbooksResponse{}, zmErr
	}
	if isUnauthorizedErr(qrErr) {
		return model.TextbooksResponse{}, qrErr
	}
	if zmErr != nil && qrErr != nil {
		return model.TextbooksResponse{}, zmErr
	}

	merged := map[string]*model.TextbookItem{}
	order := []string{}
	addItem := func(it model.TextbookItem) {
		if it.TextbookName == "" && it.CourseName == "" {
			return
		}
		key := it.ISBN + "\x00" + it.TextbookName + "\x00" + it.CourseName
		if cur, ok := merged[key]; ok {
			cur.Author = firstNonEmpty(cur.Author, it.Author)
			cur.Publisher = firstNonEmpty(cur.Publisher, it.Publisher)
			cur.Edition = firstNonEmpty(cur.Edition, it.Edition)
			cur.UnitPrice = firstNonEmpty(cur.UnitPrice, it.UnitPrice)
			return
		}
		cp := it
		merged[key] = &cp
		order = append(order, key)
	}

	parseZM := func(res httpclient.Response) (int, error) {
		zmDoc, pErr := html.Parse(bytes.NewReader(res.Bytes))
		if pErr != nil {
			return 0, model.NewAPIError(http.StatusBadGateway, "UPSTREAM_ERROR", "Failed to parse textbooks proof HTML", pErr)
		}
		if err := checkPageOK(res, zmDoc); err != nil {
			return 0, err
		}
		count := 0
		for _, tbl := range parser.FindElements(zmDoc, "table", "") {
			rows := parser.TableRows(tbl)
			if len(rows) <= 1 {
				continue
			}
			cols := buildHeaderIndex(parser.DirectChildren(rows[0], "th", "td"))
			if _, ok := cols["教材名称"]; !ok {
				continue
			}
			for _, row := range rows[1:] {
				cells := parser.DirectChildren(row, "th", "td")
				if len(cells) < 4 || isNoDataRow(cells) {
					continue
				}
				rowTerm := NormalizeTermID(cellByHeader(cells, cols, "学年学期"))
				if targetTerm != "" && rowTerm != "" && rowTerm != targetTerm {
					continue
				}
				addItem(model.TextbookItem{
					CourseName:   firstNonEmpty(cellByHeader(cells, cols, "课程"), cellByHeader(cells, cols, "课程名称")),
					TextbookName: cellByHeader(cells, cols, "教材名称"),
					Author:       cellByHeader(cells, cols, "作者"),
					ISBN:         cellByHeader(cells, cols, "ISBN书号"),
					Publisher:    cellByHeader(cells, cols, "出版社"),
					Edition:      firstNonEmpty(cellByHeader(cells, cols, "版次"), cellByHeader(cells, cols, "版本")),
					UnitPrice:    cellByHeader(cells, cols, "教材定价"),
				})
				count++
			}
		}
		return count, nil
	}

	if zmErr == nil {
		zmCount, err := parseZM(zmRes)
		if err != nil {
			return model.TextbooksResponse{}, err
		}
		if zmCount == 0 && prefix == "/jsxsd/nxsjc" && targetTerm != "" && yearParam != targetTerm {
			retryRes, rErr := client.PostForm(ctx, prefix+"/xsjczm", url.Values{"xnxqid": {targetTerm}}, nil)
			if rErr != nil {
				if isUnauthorizedErr(rErr) {
					return model.TextbooksResponse{}, rErr
				}
			} else if _, err := parseZM(retryRes); err != nil {
				if isUnauthorizedErr(err) {
					return model.TextbooksResponse{}, err
				}
			}
		}
	}

	if qrErr == nil {
		qrDoc, qParseErr := html.Parse(bytes.NewReader(qrRes.Bytes))
		if qParseErr == nil {
			if err := checkPageOK(qrRes, qrDoc); err != nil {
				if isUnauthorizedErr(err) {
					return model.TextbooksResponse{}, err
				}
			} else {
				for _, tbl := range parser.FindElements(qrDoc, "table", "") {
					rows := parser.TableRows(tbl)
					if len(rows) <= 1 {
						continue
					}
					cols := buildHeaderIndex(parser.DirectChildren(rows[0], "th", "td"))
					if _, ok := cols["教材名称"]; !ok {
						continue
					}
					for _, row := range rows[1:] {
						cells := parser.DirectChildren(row, "th", "td")
						if len(cells) < 4 || isNoDataRow(cells) {
							continue
						}
						addItem(model.TextbookItem{
							CourseName:   firstNonEmpty(cellByHeader(cells, cols, "课程名称"), cellByHeader(cells, cols, "课程")),
							TextbookName: cellByHeader(cells, cols, "教材名称"),
							ISBN:         cellByHeader(cells, cols, "ISBN书号"),
							Publisher:    cellByHeader(cells, cols, "出版社"),
							Edition:      firstNonEmpty(cellByHeader(cells, cols, "版次"), cellByHeader(cells, cols, "版本")),
							UnitPrice:    firstNonEmpty(cellByHeader(cells, cols, "定价"), cellByHeader(cells, cols, "教材定价")),
						})
					}
				}
			}
		}
	}

	qLower := strings.ToLower(strings.TrimSpace(query))
	courseLower := strings.ToLower(strings.TrimSpace(course))
	items := make([]model.TextbookItem, 0, len(order))
	for _, k := range order {
		it := *merged[k]
		if qLower != "" && !strings.Contains(strings.ToLower(it.TextbookName+it.Author+it.ISBN+it.Publisher), qLower) {
			continue
		}
		if courseLower != "" && !strings.Contains(strings.ToLower(it.CourseName), courseLower) {
			continue
		}
		items = append(items, it)
	}
	return model.TextbooksResponse{TermID: targetTerm, Items: items}, nil
}

func (p *Provider) fetchClassroomFormPage(ctx context.Context, client *httpclient.Client, spec config.SchoolSpec) (classroomFormMeta, error) {
	res, err := client.Get(ctx, "/jsxsd/kbcx/kbxx_classroom", nil)
	if err != nil {
		return classroomFormMeta{}, err
	}
	doc, err := html.Parse(bytes.NewReader(res.Bytes))
	if err != nil {
		return classroomFormMeta{}, model.NewAPIError(http.StatusBadGateway, "UPSTREAM_ERROR", "Failed to parse classroom query HTML", err)
	}
	if err := checkPageOK(res, doc); err != nil {
		return classroomFormMeta{}, err
	}
	campuses := extractSelectNamedOptions(doc, "xqid")
	allTerms, selectedTerm := extractTermOptions(doc, spec)
	kbjcmsid := firstNonEmpty(selectedOptionValue(doc, "kbjcmsid"), "09C5B51490E34AF5BED276F080E47CEA")
	if len(campuses) == 0 && len(allTerms) == 0 {
		return classroomFormMeta{}, errors.New("empty classroom form metadata")
	}
	p.setCachedCurrentTerm(spec.BaseURL, selectedTerm)
	return classroomFormMeta{
		Campuses:     campuses,
		AllTerms:     allTerms,
		SelectedTerm: selectedTerm,
		KbjcmsID:     kbjcmsid,
	}, nil
}

func (p *Provider) getClassroomFormMeta(ctx context.Context, client *httpclient.Client, spec config.SchoolSpec) (classroomFormMeta, error) {
	key := "cform|" + strings.TrimRight(strings.TrimSpace(spec.BaseURL), "/")
	return p.classFormCache.GetOrFetch(ctx, key, classroomFormMetaTTL, func(fetchCtx context.Context) (classroomFormMeta, error) {
		return p.fetchClassroomFormPage(fetchCtx, client, spec)
	})
}

// FetchClassroomMeta fetches campuses, buildings, and term calendar bounds from /jsxsd/kbcx/kbxx_classroom.
func (p *Provider) FetchClassroomMeta(ctx context.Context, spec config.SchoolSpec, claims auth.SessionClaims, campusID, termID string) (model.ClassroomMetaResponse, error) {
	if !spec.HasCapability("classrooms") {
		return model.ClassroomMetaResponse{}, unsupportedCapabilityError("Classroom metadata")
	}
	client, err := restoreClient(spec, claims)
	if err != nil {
		return model.ClassroomMetaResponse{}, err
	}

	meta, err := p.getClassroomFormMeta(ctx, client, spec)
	if err != nil {
		return model.ClassroomMetaResponse{}, err
	}

	if reqCampus := strings.TrimSpace(campusID); reqCampus != "" && !cache.IsForceRefresh(ctx) {
		found := false
		for _, cOpt := range meta.Campuses {
			if cOpt.ID == reqCampus {
				found = true
				break
			}
		}
		if !found {
			baseKey := strings.TrimRight(strings.TrimSpace(spec.BaseURL), "/")
			p.classFormCache.Delete("cform|" + baseKey)
			if freshMeta, fErr := p.getClassroomFormMeta(cache.WithForceRefresh(ctx), client, spec); fErr == nil {
				meta = freshMeta
			} else if isUnauthorizedErr(fErr) {
				return model.ClassroomMetaResponse{}, fErr
			}
		}
	}

	campuses := append([]model.NamedOption(nil), meta.Campuses...)
	targetTerm := firstNonEmpty(strings.TrimSpace(termID), meta.SelectedTerm)

	targetCampus := strings.TrimSpace(campusID)
	if targetCampus == "" && len(campuses) > 0 {
		targetCampus = campuses[0].ID
	}

	if targetCampus == "" {
		// Ensure upstream session is verified live even when no campus triggers getJxlByAjax.
		if _, liveErr := p.fetchClassroomFormPage(ctx, client, spec); liveErr != nil {
			return model.ClassroomMetaResponse{}, liveErr
		}
	}

	subCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var (
		buildings []model.NamedOption
		startDate string
		endDate   string
		bldgErr   error
		calErr    error
		wg        sync.WaitGroup
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		if targetCampus == "" {
			return
		}
		bRes, bErr := client.PostForm(subCtx, "/jsxsd/kbcx/getJxlByAjax", url.Values{"xqid": {targetCampus}}, map[string]string{
			"X-Requested-With": "XMLHttpRequest",
		})
		if bErr != nil {
			bldgErr = bErr
			if isUnauthorizedErr(bErr) {
				cancel()
			}
			return
		}
		if bRes.Status < 200 || bRes.Status >= 300 {
			bldgErr = checkPageOK(bRes, nil)
			if isUnauthorizedErr(bldgErr) {
				cancel()
			}
			return
		}
		var rows []struct {
			ID   string `json:"dm"`
			Name string `json:"dmmc"`
		}
		if json.Unmarshal(bRes.Bytes, &rows) == nil {
			for _, r := range rows {
				if strings.TrimSpace(r.ID) != "" {
					buildings = append(buildings, model.NamedOption{ID: strings.TrimSpace(r.ID), Name: strings.TrimSpace(r.Name)})
				}
			}
			return
		}
		if pErr := checkPageOK(bRes, nil); pErr != nil {
			bldgErr = pErr
			if isUnauthorizedErr(pErr) {
				cancel()
			}
		}
	}()
	go func() {
		defer wg.Done()
		if targetTerm == "" {
			return
		}
		bounds, cErr := p.fetchCalendarBounds(subCtx, client, spec, targetTerm)
		if cErr != nil {
			calErr = cErr
			if isUnauthorizedErr(cErr) {
				cancel()
			}
			return
		}
		startDate = bounds.StartDate
		endDate = bounds.EndDate
	}()
	wg.Wait()

	if isUnauthorizedErr(bldgErr) {
		return model.ClassroomMetaResponse{}, bldgErr
	}
	if isUnauthorizedErr(calErr) {
		return model.ClassroomMetaResponse{}, calErr
	}

	return model.ClassroomMetaResponse{
		TermID:       targetTerm,
		CampusID:     targetCampus,
		StartDate:    normalizeTermStartDate(startDate, spec.DefaultSunday0),
		EndDate:      endDate,
		WeekStartDay: spec.WeekStartDay(),
		Campuses:     nonNilNamed(campuses),
		Buildings: nonNilNamed(buildings),
		TimeSlots: append([]model.TimeSlot(nil), spec.TimeSlots...),
	}, nil
}

// FetchIdleClassrooms resolves a date to term/week/weekday and queries /jsxsd/kbcx/kbxx_classroom_ifr.
func (p *Provider) FetchIdleClassrooms(ctx context.Context, spec config.SchoolSpec, claims auth.SessionClaims, termID, date, startNode, endNode, campusID, buildingID string) (model.IdleClassroomsResponse, error) {
	if !spec.HasCapability("classrooms") {
		return model.IdleClassroomsResponse{}, unsupportedCapabilityError("Idle classrooms")
	}
	targetDate, err := time.Parse("2006-01-02", strings.TrimSpace(date))
	if err != nil {
		return model.IdleClassroomsResponse{}, model.NewAPIError(http.StatusBadRequest, "BAD_REQUEST", "Invalid date format; expected YYYY-MM-DD", err)
	}
	sNum, sErr := strconv.Atoi(strings.TrimSpace(startNode))
	eNum, eErr := strconv.Atoi(strings.TrimSpace(endNode))
	if sErr != nil || eErr != nil || sNum < 1 || eNum < sNum || eNum > 12 {
		return model.IdleClassroomsResponse{}, model.NewAPIError(http.StatusBadRequest, "BAD_REQUEST", "Invalid startNode or endNode (expected 1..12)", nil)
	}

	client, err := restoreClient(spec, claims)
	if err != nil {
		return model.IdleClassroomsResponse{}, err
	}

	meta, err := p.getClassroomFormMeta(ctx, client, spec)
	if err != nil {
		return model.IdleClassroomsResponse{}, err
	}

	targetCampus := strings.TrimSpace(campusID)
	if targetCampus == "" && len(meta.Campuses) > 0 {
		targetCampus = meta.Campuses[0].ID
	}
	if targetCampus == "" {
		targetCampus = "1"
	}

	reqTerm := strings.TrimSpace(termID)
	resolvedTerm, weekNo, err := p.resolveDateToWeek(ctx, client, spec, targetDate, reqTerm, meta.SelectedTerm, meta.AllTerms)
	if err != nil {
		var apiErr *model.APIError
		if errors.As(err, &apiErr) && apiErr.Code == "BAD_REQUEST" && !cache.IsForceRefresh(ctx) {
			baseKey := strings.TrimRight(strings.TrimSpace(spec.BaseURL), "/")
			p.classFormCache.Delete("cform|" + baseKey)
			p.calCache.DeletePrefix("cal|" + baseKey + "|")
			forceCtx := cache.WithForceRefresh(ctx)
			freshMeta, mErr := p.getClassroomFormMeta(forceCtx, client, spec)
			if mErr != nil {
				return model.IdleClassroomsResponse{}, mErr
			}
			meta = freshMeta
			targetCampus = strings.TrimSpace(campusID)
			if targetCampus == "" && len(meta.Campuses) > 0 {
				targetCampus = meta.Campuses[0].ID
			}
			if targetCampus == "" {
				targetCampus = "1"
			}
			resolvedTerm, weekNo, err = p.resolveDateToWeek(forceCtx, client, spec, targetDate, reqTerm, meta.SelectedTerm, meta.AllTerms)
		}
		if err != nil {
			return model.IdleClassroomsResponse{}, err
		}
	}

	skxq := int(targetDate.Weekday())
	if skxq == 0 {
		skxq = 7
	}
	wkStr := strconv.Itoa(weekNo)
	skxqStr := strconv.Itoa(skxq)
	sNode := fmt.Sprintf("%02d", sNum)
	eNode := fmt.Sprintf("%02d", eNum)

	form := url.Values{}
	form.Set("xnxqh", resolvedTerm)
	form.Set("kbjcmsid", meta.KbjcmsID)
	form.Set("xqid", targetCampus)
	form.Set("jzwid", strings.TrimSpace(buildingID))
	form.Set("zc1", wkStr)
	form.Set("zc2", wkStr)
	form.Set("skxq1", skxqStr)
	form.Set("skxq2", skxqStr)
	form.Set("jc1", sNode)
	form.Set("jc2", eNode)

	ifrRes, err := client.PostForm(ctx, "/jsxsd/kbcx/kbxx_classroom_ifr", form, nil)
	if err != nil {
		return model.IdleClassroomsResponse{}, err
	}
	ifrDoc, err := html.Parse(bytes.NewReader(ifrRes.Bytes))
	if err != nil {
		return model.IdleClassroomsResponse{}, model.NewAPIError(http.StatusBadGateway, "UPSTREAM_ERROR", "Failed to parse classroom schedule grid", err)
	}
	if err := checkPageOK(ifrRes, ifrDoc); err != nil {
		return model.IdleClassroomsResponse{}, err
	}

	items := extractIdleRoomsFromGrid(ifrDoc, skxq, sNum, eNum)
	return model.IdleClassroomsResponse{
		Date:       targetDate.Format("2006-01-02"),
		StartNode:  sNode,
		EndNode:    eNode,
		CampusID:   targetCampus,
		BuildingID: strings.TrimSpace(buildingID),
		Items:      items,
	}, nil
}

func (p *Provider) resolveDateToWeek(ctx context.Context, client *httpclient.Client, spec config.SchoolSpec, targetDate time.Time, preferredTerm, selectedTerm string, allTerms []model.TermMeta) (string, int, error) {
	candidates := []string{}
	seen := map[string]bool{}
	addCand := func(tid string) {
		tid = strings.TrimSpace(tid)
		if tid != "" && !seen[tid] {
			seen[tid] = true
			candidates = append(candidates, tid)
		}
	}
	addCand(preferredTerm)
	addCand(selectedTerm)
	y := targetDate.Year()
	for _, t := range allTerms {
		if strings.Contains(t.TermID, strconv.Itoa(y)) {
			addCand(t.TermID)
		}
	}

	for i, tid := range candidates {
		if i >= 12 {
			break
		}
		bounds, err := p.fetchCalendarBounds(ctx, client, spec, tid)
		if err != nil {
			if isUnauthorizedErr(err) {
				return "", 0, err
			}
			continue
		}
		if wk, ok := weekOfDateInTerm(targetDate, bounds.StartDate, bounds.EndDate, bounds.MaxWeeks, spec.DefaultSunday0); ok {
			return tid, wk, nil
		}
	}
	return "", 0, model.NewAPIError(http.StatusBadRequest, "BAD_REQUEST", "Requested date falls outside available academic calendars", nil)
}

func extractIdleRoomsFromGrid(doc *html.Node, targetWeekday, reqStart, reqEnd int) []model.IdleClassroomItem {
	tbl := parser.FindElementByID(doc, "table", "kbtable")
	if tbl == nil {
		tbl = parser.FindElementByID(doc, "table", "timetable")
	}
	if tbl == nil {
		tbs := parser.FindElements(doc, "table", "")
		if len(tbs) > 0 {
			tbl = tbs[0]
		}
	}
	if tbl == nil {
		return []model.IdleClassroomItem{}
	}
	grid := parser.ExpandTableGrid(tbl)
	dayRowIdx := -1
	for r := 0; r < len(grid)-1; r++ {
		if len(grid[r]) < 2 {
			continue
		}
		allSame := true
		for col := 1; col < len(grid[r]); col++ {
			if strings.TrimSpace(grid[r][col]) != strings.TrimSpace(grid[r][0]) {
				allSame = false
				break
			}
		}
		if allSame {
			continue
		}
		for col := 1; col < len(grid[r]); col++ {
			if parseChineseWeekday(strings.TrimSpace(grid[r][col])) > 0 {
				dayRowIdx = r
				break
			}
		}
		if dayRowIdx >= 0 {
			break
		}
	}
	if dayRowIdx < 0 || dayRowIdx+2 >= len(grid) {
		return []model.IdleClassroomItem{}
	}

	dayRow := grid[dayRowIdx]
	secRow := grid[dayRowIdx+1]
	targetCols := make([]int, 0, 6)
	for col := 1; col < len(dayRow) && col < len(secRow); col++ {
		if parseChineseWeekday(strings.TrimSpace(dayRow[col])) != targetWeekday {
			continue
		}
		if secPairOverlaps(secRow[col], reqStart, reqEnd) {
			targetCols = append(targetCols, col)
		}
	}
	if len(targetCols) == 0 {
		return []model.IdleClassroomItem{}
	}

	items := make([]model.IdleClassroomItem, 0, len(grid)-(dayRowIdx+2))
	for _, row := range grid[dayRowIdx+2:] {
		if len(row) == 0 {
			continue
		}
		roomName := strings.TrimSpace(row[0])
		if roomName == "" || isNoDataText(roomName) {
			continue
		}
		occupied := false
		for _, col := range targetCols {
			if col < len(row) && strings.TrimSpace(row[col]) != "" {
				occupied = true
				break
			}
		}
		if !occupied {
			items = append(items, model.IdleClassroomItem{Name: roomName})
		}
	}
	return items
}

func secPairOverlaps(label string, reqStart, reqEnd int) bool {
	cleaned := strings.TrimSpace(label)
	if cleaned == "" {
		return false
	}
	if m := reSectionPair.FindStringSubmatch(cleaned); len(m) == 3 {
		s, err1 := strconv.Atoi(m[1])
		e, err2 := strconv.Atoi(m[2])
		if err1 == nil && err2 == nil && e >= s {
			return s <= reqEnd && e >= reqStart
		}
	}
	expr := replacerSectionLabel.Replace(cleaned)
	for _, sec := range parser.ExpandSectionExpr(expr) {
		if sec >= reqStart && sec <= reqEnd {
			return true
		}
	}
	return false
}

func (p *Provider) fetchHomeCurrentWeek(ctx context.Context, client *httpclient.Client) (currentWeek, totalWeeks int, err error) {
	today := time.Now().In(shanghaiLoc).Format("2006-01-02")
	res, err := client.PostForm(ctx, "/jsxsd/framework/main_index_loadkb.jsp", url.Values{"rq": {today}}, nil)
	if err != nil {
		return 0, 0, err
	}
	if res.Status == http.StatusUnauthorized {
		return 0, 0, model.NewAPIError(http.StatusUnauthorized, "SESSION_EXPIRED", "Upstream school session expired", nil)
	}
	if res.Status < 200 || res.Status >= 300 {
		return 0, 0, model.NewAPIError(http.StatusBadGateway, "UPSTREAM_ERROR", "Upstream home week endpoint returned unexpected HTTP status", nil)
	}
	doc, _ := html.Parse(bytes.NewReader(res.Bytes))
	if isLoginPage(res.URL, doc, res.Bytes) {
		return 0, 0, model.NewAPIError(http.StatusUnauthorized, "SESSION_EXPIRED", "Upstream school session expired", nil)
	}
	if m := reShowWeek.FindSubmatch(res.Bytes); len(m) == 3 {
		cw, _ := strconv.Atoi(string(m[1]))
		tw, _ := strconv.Atoi(string(m[2]))
		return cw, tw, nil
	}
	return 0, 0, nil
}

// NormalizeTermID normalizes semester text such as "2026年春季学期" -> "2025-2026-2" or preserves "YYYY-YYYY-N".
func NormalizeTermID(raw string) string {
	s := strings.TrimSpace(raw)
	if reTermCode.MatchString(s) {
		return s
	}
	if m := reZhTerm.FindStringSubmatch(s); len(m) == 3 {
		y, err := strconv.Atoi(m[1])
		if err != nil {
			return s
		}
		switch m[2] {
		case "秋":
			return fmt.Sprintf("%04d-%04d-1", y, y+1)
		case "春":
			return fmt.Sprintf("%04d-%04d-2", y-1, y)
		case "夏":
			return fmt.Sprintf("%04d-%04d-3", y-1, y)
		}
	}
	return s
}

func buildHeaderIndex(cells []*html.Node) map[string]int {
	headers := make([]string, len(cells))
	for i, c := range cells {
		headers[i] = parser.TextContent(c)
	}
	return buildHeaderIndexFromStrings(headers)
}

func buildHeaderIndexFromStrings(headers []string) map[string]int {
	idx := make(map[string]int, len(headers)*2)
	for i, h := range headers {
		key := parser.CleanText(h)
		if key != "" {
			if _, exists := idx[key]; !exists {
				idx[key] = i
			}
		}
		norm := normalizeLabelKey(h)
		if norm != "" && norm != key {
			if _, exists := idx[norm]; !exists {
				idx[norm] = i
			}
		}
	}
	return idx
}

func cellByHeader(cells []*html.Node, headerMap map[string]int, name string) string {
	if i, ok := headerMap[name]; ok && i >= 0 && i < len(cells) {
		return parser.TextContent(cells[i])
	}
	return ""
}

func strByHeader(row []string, headerMap map[string]int, name string) string {
	if i, ok := headerMap[name]; ok && i >= 0 && i < len(row) {
		return strings.TrimSpace(row[i])
	}
	return ""
}

func isNoDataRow(cells []*html.Node) bool {
	if len(cells) == 0 {
		return true
	}
	return isNoDataText(parser.TextContent(cells[0]))
}

func isNoDataText(txt string) bool {
	return strings.Contains(txt, "未查询到") || strings.Contains(txt, "没有找到") || strings.Contains(txt, "暂无")
}

func isUnauthorizedErr(err error) bool {
	var apiErr *model.APIError
	return errors.As(err, &apiErr) && apiErr.HTTPStatus == http.StatusUnauthorized
}

func extractSelectNamedOptions(doc *html.Node, selectID string) []model.NamedOption {
	sel := parser.FindElementByID(doc, "select", selectID)
	if sel == nil {
		return nil
	}
	out := []model.NamedOption{}
	for _, opt := range parser.FindElements(sel, "option", "") {
		val := strings.TrimSpace(parser.Attr(opt, "value"))
		if val == "" {
			continue
		}
		out = append(out, model.NamedOption{
			ID:   val,
			Name: firstNonEmpty(parser.TextContent(opt), val),
		})
	}
	return out
}

func computePassStatus(score, gpa string) string {
	trimmed := strings.TrimSpace(score)
	if trimmed == "" {
		return ""
	}
	if strings.Contains(trimmed, "请评教") || strings.Contains(trimmed, "未评教") {
		return "请评教"
	}
	if strings.Contains(trimmed, "缓考") || strings.Contains(trimmed, "审核中") ||
		strings.Contains(trimmed, "待审核") || strings.Contains(trimmed, "未录入") ||
		strings.Contains(trimmed, "未出") {
		return trimmed
	}
	if strings.Contains(trimmed, "不及格") || strings.Contains(trimmed, "不合格") || strings.Contains(trimmed, "不通过") ||
		strings.Contains(trimmed, "缺考") || strings.Contains(trimmed, "作弊") || strings.Contains(trimmed, "违纪") ||
		strings.Contains(trimmed, "旷考") || strings.Contains(trimmed, "取消") ||
		strings.EqualFold(trimmed, "F") {
		return "不及格"
	}
	if n, err := strconv.ParseFloat(trimmed, 64); err == nil {
		if n >= 60 {
			return "及格"
		}
		return "不及格"
	}
	if gp, err := strconv.ParseFloat(strings.TrimSpace(gpa), 64); err == nil && gp > 0 {
		return "及格"
	}
	switch strings.ToUpper(trimmed) {
	case "及格", "合格", "通过", "免修", "优", "优秀", "良", "良好", "中", "中等", "P", "PASS":
		return "及格"
	default:
		return "不及格"
	}
}

func formatCleanFloat(v float64) string {
	s := strconv.FormatFloat(v, 'f', 2, 64)
	s = strings.TrimRight(s, "0")
	s = strings.TrimRight(s, ".")
	return s
}

func firstSubmatchBytes(re *regexp.Regexp, raw []byte) string {
	if m := re.FindSubmatch(raw); len(m) == 2 {
		return strings.TrimSpace(string(m[1]))
	}
	return ""
}

func compactNonEmpty(parts ...string) []string {
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if t := strings.TrimSpace(p); t != "" {
			out = append(out, t)
		}
	}
	return out
}

func nonNilNamed(in []model.NamedOption) []model.NamedOption {
	if in == nil {
		return []model.NamedOption{}
	}
	return in
}
