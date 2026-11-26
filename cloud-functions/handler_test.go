package handler

import (
	"bytes"
	"crypto/aes"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"xykcb-server/internal/api"
	"xykcb-server/internal/auth"
	"xykcb-server/internal/config"
	"xykcb-server/internal/model"
	"xykcb-server/internal/providers"
	"xykcb-server/internal/providers/qzjsxsd"
	"xykcb-server/internal/providers/qznjwhd"
)

func decryptHNitPassword(t *testing.T, doubleB64 string) string {
	t.Helper()
	b1, err := base64.StdEncoding.DecodeString(doubleB64)
	if err != nil {
		t.Fatalf("outer base64 decode failed: %v", err)
	}
	cipherBytes, err := base64.StdEncoding.DecodeString(string(b1))
	if err != nil {
		t.Fatalf("inner base64 decode failed: %v", err)
	}
	block, err := aes.NewCipher([]byte("qzkj1kjghd=876&*"))
	if err != nil {
		t.Fatal(err)
	}
	bs := block.BlockSize()
	plain := make([]byte, len(cipherBytes))
	for off := 0; off < len(cipherBytes); off += bs {
		block.Decrypt(plain[off:off+bs], cipherBytes[off:off+bs])
	}
	pad := int(plain[len(plain)-1])
	plain = plain[:len(plain)-pad]
	var out string
	if err := json.Unmarshal(plain, &out); err != nil {
		t.Fatalf("unmarshal decrypted password failed: %v (raw=%q)", err, string(plain))
	}
	return out
}

func makeTestPNG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 10, 10))
	img.Set(1, 1, color.RGBA{R: 255, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func newMockTestHandler(t *testing.T, hnitURL, hynuURL, uscURL string) http.Handler {
	t.Helper()
	codec := auth.NewCodec("integration-test-secret")
	reg := providers.NewRegistry(map[config.DriverType]providers.Provider{
		config.DriverQZNJWHD: qznjwhd.New(codec),
		config.DriverQZJXSXD: qzjsxsd.New(codec),
	})
	lookup := func(id string) (config.SchoolSpec, bool) {
		spec, ok := config.Lookup(id)
		if !ok {
			return spec, false
		}
		switch spec.ID {
		case "hnit":
			spec.BaseURL = hnitURL
		case "hynu":
			spec.BaseURL = hynuURL
		case "usc":
			spec.BaseURL = uscURL
		}
		return spec, true
	}
	return api.NewHandler(api.Dependencies{
		Codec:        codec,
		LookupSchool: lookup,
		ListSchools:  config.ListSummaries,
		Registry:     reg,
	})
}

func doJSONReq(t *testing.T, h http.Handler, method, target, bearer string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			t.Fatal(err)
		}
	}
	req := httptest.NewRequest(method, target, &buf)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	return rr
}

func TestHNitEndToEnd(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/njwhd/login", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Fatalf("expected POST /login, got %s", r.Method)
		}
		userNo := r.URL.Query().Get("userNo")
		pwd := decryptHNitPassword(t, r.URL.Query().Get("pwd"))
		if userNo == "20240001" && pwd == `pass"123` {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": "1",
				"Msg":  "登录成功",
				"data": map[string]any{"token": "hnit-tok-123", "userType": "2"},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"code": "0", "Msg": "密码错误"})
	})
	mux.HandleFunc("/njwhd/student/my", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("token") != "hnit-tok-123" {
			_ = json.NewEncoder(w).Encode(map[string]any{"code": "0", "Msg": "token失效"})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": "1",
			"data": []map[string]any{{
				"school":    "湖南工学院",
				"academy":   "计算机学院",
				"className": "计科2401",
				"inGrade":   "2024",
				"name":      "李明",
				"gender":    "男",
				"studentID": "20240001",
			}},
		})
	})
	mux.HandleFunc("/njwhd/getXnxqList", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode([]map[string]any{
			{"xnxq01id": "2026-2027-1", "xqmc": "2026-2027-1"},
			{"xnxq01id": "2025-2026-2", "xqmc": "2025-2026-2"},
		})
	})
	mux.HandleFunc("/njwhd/currentTerm", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": "1",
			"data": []map[string]any{{"semesterId": "2026-2027-1", "semesterName": "2026-2027-1"}},
		})
	})
	mux.HandleFunc("/njwhd/Get_sjkbms", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 1,
			"data": []map[string]any{{"kbjcmsid": "MODE1", "kbjcmsmc": "标准模式", "mrms": "1"}},
		})
	})
	mux.HandleFunc("/njwhd/teachingWeek", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code":      "1",
			"isNowWeek": "1",
			"nowWeek":   "13",
			"data":      []map[string]any{{"week": "2"}, {"week": "19"}},
		})
	})
	mux.HandleFunc("/njwhd/student/curriculum", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("token") != "hnit-tok-123" {
			_ = json.NewEncoder(w).Encode(map[string]any{"code": "0", "Msg": "token失效"})
			return
		}
		week := r.URL.Query().Get("week")
		if week == "2" {
			// Reproduce live HNit quirk: data[0].week holds integer current week (13) while nowWeek holds "2".
			// Also place Sunday (xqid=0) before Monday (xqid=1) to verify Monday preference.
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code":    "1",
				"nowWeek": "2",
				"data": []map[string]any{{
					"week": 13,
					"date": []map[string]any{
						{"xqid": 0, "xqmc": "日", "mxrq": "2026-09-13"},
						{"xqid": 1, "xqmc": "一", "mxrq": "2026-09-14"},
					},
					"item": []any{},
				}},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": "1",
			"jcdatalist": []map[string]any{
				{"DJMC": "第01节", "XJMC": "08:30\n09:15"},
				{"DJMC": "第02节", "XJMC": "09:20\n10:05"},
			},
			"nkbList": []map[string]any{
				{"kch": "PRJ01", "kcmc": "生产实习", "jgxm": "周老师", "zc": "2-5", "tzdlb": "2"},
			},
			"data": []map[string]any{{
				"week": "all",
				"item": []map[string]any{
					{
						"kch":              "CS101",
						"jx0408id":         "PLAN-1",
						"courseName":       "数据结构",
						"teacherName":      "王老师",
						"location":         "信息楼301(本部)",
						"classTime":        "10102",
						"classWeek":        "1-16",
						"classWeekDetails": ",1,2,3,21,",
						"startTime":        "08:30",
						"endTIme":          "10:05",
					},
					// Duplicate item must be deduplicated cleanly.
					{
						"kch":              "CS101",
						"jx0408id":         "PLAN-1",
						"courseName":       "数据结构",
						"teacherName":      "王老师",
						"location":         "信息楼301(本部)",
						"classTime":        "10102",
						"classWeek":        "1-16",
						"classWeekDetails": ",1,2,3,21,",
						"startTime":        "08:30",
						"endTIme":          "10:05",
					},
				},
			}},
		})
	})
	mux.HandleFunc("/njwhd/semesterList", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": "1",
			"data": []map[string]any{{"semesterId": "2026-2027-1", "semesterName": "2026-2027-1"}},
		})
	})
	mux.HandleFunc("/njwhd/student/termGPA", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": "1",
			"data": []map[string]any{{
				"name":      "李明",
				"studentID": "20240001",
				"inGrade":   "2024",
				"pjxfjd":    "3.85",
				"yxzxf":     "120",
				"zxfjd":     "462",
				"achievement": []map[string]any{{
					"kcbh":                 "CS101",
					"courseName":           "数据结构",
					"kkxq":                 "2026-2027-1",
					"credit":               4,
					"fraction":             "92",
					"jd":                   "4.2",
					"examName":             "考试",
					"curriculumAttributes": "必修",
					"courseNature":         "学科基础",
					"examinationNature":    "正常考试",
					"sfjg":                 "合格",
				}},
			}},
		})
	})
	mux.HandleFunc("/njwhd/student/socialTestScores", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": "1",
			"data": []map[string]any{{
				"skcjid":                     "CET-1",
				"courseName":                 "全国大学英语等级考试",
				"socialExaminationGradeName": "CET4",
				"date":                       "2025-06-14",
				"overallResult":              "510",
			}},
		})
	})
	mux.HandleFunc("/njwhd/student/examinationArrangement", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": "1",
			"data": []map[string]any{{
				"courseNumber":     "CS101",
				"courseName":       "数据结构",
				"examinationPlace": "一教102",
				"time":             "2027-01-10 09:00-11:00",
			}},
		})
	})
	mux.HandleFunc("/njwhd/student/guidanceTeaching", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": "1",
			"data": []map[string]any{{
				"courseCode":      "CS101",
				"courseName":      "数据结构",
				"credit":          "4",
				"totalHours":      "64",
				"openSemester":    "3",
				"courseAttribute": "必修",
			}},
		})
	})
	mux.HandleFunc("/njwhd/student/executionPlan", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": "1",
			"data": []map[string]any{{
				"COURSECODE":      "CS202",
				"COURSENAME":      "操作系统",
				"CREDIT":          3,
				"TOTALHOURS":      48,
				"OPENSEMESTER":    "2026-2027-1",
				"COURSEATTRIBUTE": "必修",
			}},
		})
	})
	mux.HandleFunc("/njwhd/student/teachingProgress", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": "1",
			"data": []map[string]any{{"Week": "第13周", "ProgressName": "理论教学", "CurrentZc": "1"}},
		})
	})
	mux.HandleFunc("/njwhd/student/statueWaring", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code":       "1",
			"dqxnxqdata": map[string]any{"xnxq01id": "2026-2027-1"},
			"data":       []map[string]any{{"warningId": "W1", "semester": "2025-2026-1", "warningName": "预警测试", "resultName": "正常"}},
		})
	})
	mux.HandleFunc("/njwhd/student/teachingMaterial", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": "1",
			"data": []map[string]any{{"courseName": "数据结构", "teachingMaterialName": "数据结构教材", "isbn": "9787000000001"}},
		})
	})
	mux.HandleFunc("/njwhd/campusList", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"code": "1", "data": []map[string]any{{"campusId": "00002", "campusName": "酃湖校区"}}})
	})
	mux.HandleFunc("/njwhd/tchBuildingList", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"code": "1", "data": []map[string]any{{"buildingId": "00003", "buildingName": "信息楼"}}})
	})
	mux.HandleFunc("/njwhd/resource/findZzd", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"code": "1", "data": []map[string]any{{"value": "01", "text": "一般教室"}}})
	})
	mux.HandleFunc("/njwhd/getGgjxzlDate", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("semester") != "2026-2027-1" {
			t.Fatalf("expected semester=2026-2027-1, got %q", r.URL.Query().Get("semester"))
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"code": "1", "data": []map[string]any{{"startDate": "2026,11,26", "endDate": "2027,01,17"}}})
	})
	mux.HandleFunc("/njwhd/student/getIdleClassroom", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("nodeId") != "0102" {
			t.Fatalf("expected nodeId=0102, got %q", r.URL.Query().Get("nodeId"))
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": "1",
			"data": []map[string]any{{"classroomname": "2605", "seatnumber": "100", "lc": "0", "zyjc": ""}},
		})
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()
	h := newMockTestHandler(t, srv.URL+"/njwhd", "", "")

	// Wrong credentials -> 401 INVALID_CREDENTIALS
	badRR := doJSONReq(t, h, http.MethodPost, "/api/v1/auth/login", "", model.LoginRequest{
		School: "hnit", Account: "20240001", Password: "wrong",
	})
	if badRR.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d (%s)", badRR.Code, badRR.Body.String())
	}

	// Valid login -> 200 with sessionToken
	loginRR := doJSONReq(t, h, http.MethodPost, "/api/v1/auth/login", "", model.LoginRequest{
		School: "hnit", Account: "20240001", Password: `pass"123`,
	})
	if loginRR.Code != http.StatusOK {
		t.Fatalf("login failed: %d %s", loginRR.Code, loginRR.Body.String())
	}
	var loginEnv struct {
		Code string              `json:"code"`
		Data model.LoginResponse `json:"data"`
	}
	_ = json.Unmarshal(loginRR.Body.Bytes(), &loginEnv)
	if loginEnv.Data.SessionToken == "" || loginEnv.Data.User == nil || loginEnv.Data.User.Name != "李明" {
		t.Fatalf("unexpected login response: %+v", loginEnv)
	}
	tok := loginEnv.Data.SessionToken

	// Schedule -> 200 normalized JSON
	schedRR := doJSONReq(t, h, http.MethodGet, "/api/v1/schedule", tok, nil)
	if schedRR.Code != http.StatusOK {
		t.Fatalf("schedule failed: %d %s", schedRR.Code, schedRR.Body.String())
	}
	var schedEnv struct {
		Code string                 `json:"code"`
		Data model.ScheduleResponse `json:"data"`
	}
	_ = json.Unmarshal(schedRR.Body.Bytes(), &schedEnv)
	if schedEnv.Data.CurrentTermID != "2026-2027-1" || len(schedEnv.Data.Courses) != 1 || len(schedEnv.Data.Terms) != 1 || len(schedEnv.Data.UnscheduledCourses) != 1 {
		t.Fatalf("unexpected schedule response: %+v", schedEnv.Data)
	}
	if schedEnv.Data.Terms[0].StartDate != "2026-09-07" || schedEnv.Data.Terms[0].TotalWeeks != 21 || schedEnv.Data.Terms[0].CurrentWeek != 13 {
		t.Fatalf("unexpected term metadata: %+v", schedEnv.Data.Terms[0])
	}
	if len(schedEnv.Data.Terms[0].TimeSlots) != 2 || schedEnv.Data.Terms[0].TimeSlots[0].Start != "08:30" {
		t.Fatalf("expected jcdatalist timeSlots, got %+v", schedEnv.Data.Terms[0].TimeSlots)
	}
	if !reflect.DeepEqual(schedEnv.Data.Courses[0].Weeks, []int{1, 2, 3, 21}) || schedEnv.Data.Courses[0].StartTime != "08:30" {
		t.Fatalf("unexpected course fields: %+v", schedEnv.Data.Courses[0])
	}

	// Grades, Social Grades, Exams, Plans, Progress, Warnings, Textbooks, Classrooms -> 200
	gradesRR := doJSONReq(t, h, http.MethodGet, "/api/v1/grades?mode=best", tok, nil)
	if gradesRR.Code != http.StatusOK || !strings.Contains(gradesRR.Body.String(), `"avgGpa":"3.85"`) || !strings.Contains(gradesRR.Body.String(), `"totalCredits":"120"`) {
		t.Fatalf("unexpected grades response: %d %s", gradesRR.Code, gradesRR.Body.String())
	}
	socialRR := doJSONReq(t, h, http.MethodGet, "/api/v1/social-grades", tok, nil)
	if socialRR.Code != http.StatusOK || !strings.Contains(socialRR.Body.String(), `"overallScore":"510"`) {
		t.Fatalf("unexpected social-grades response: %d %s", socialRR.Code, socialRR.Body.String())
	}
	examsRR := doJSONReq(t, h, http.MethodGet, "/api/v1/exams", tok, nil)
	if examsRR.Code != http.StatusOK || !strings.Contains(examsRR.Body.String(), `"location":"一教102"`) {
		t.Fatalf("unexpected exams response: %d %s", examsRR.Code, examsRR.Body.String())
	}
	planRR := doJSONReq(t, h, http.MethodGet, "/api/v1/training-plan", tok, nil)
	if planRR.Code != http.StatusOK || !strings.Contains(planRR.Body.String(), `"courseName":"数据结构"`) {
		t.Fatalf("unexpected plan response: %d %s", planRR.Code, planRR.Body.String())
	}
	execPlanRR := doJSONReq(t, h, http.MethodGet, "/api/v1/training-plan?source=execution", tok, nil)
	if execPlanRR.Code != http.StatusOK || !strings.Contains(execPlanRR.Body.String(), `"courseName":"操作系统"`) {
		t.Fatalf("unexpected execution plan response: %d %s", execPlanRR.Code, execPlanRR.Body.String())
	}
	progRR := doJSONReq(t, h, http.MethodGet, "/api/v1/teaching-progress", tok, nil)
	if progRR.Code != http.StatusOK || !strings.Contains(progRR.Body.String(), `"isCurrent":true`) {
		t.Fatalf("unexpected teaching-progress response: %d %s", progRR.Code, progRR.Body.String())
	}
	warnRR := doJSONReq(t, h, http.MethodGet, "/api/v1/academic-warnings", tok, nil)
	if warnRR.Code != http.StatusOK || !strings.Contains(warnRR.Body.String(), `"warningName":"预警测试"`) {
		t.Fatalf("unexpected academic-warnings response: %d %s", warnRR.Code, warnRR.Body.String())
	}
	bookRR := doJSONReq(t, h, http.MethodGet, "/api/v1/textbooks", tok, nil)
	if bookRR.Code != http.StatusOK || !strings.Contains(bookRR.Body.String(), `"textbookName":"数据结构教材"`) {
		t.Fatalf("unexpected textbooks response: %d %s", bookRR.Code, bookRR.Body.String())
	}
	metaRR := doJSONReq(t, h, http.MethodGet, "/api/v1/classrooms/meta?campusId=00002", tok, nil)
	if metaRR.Code != http.StatusOK || !strings.Contains(metaRR.Body.String(), `"termId":"2026-2027-1"`) || !strings.Contains(metaRR.Body.String(), `"startDate":"2026-11-26"`) || !strings.Contains(metaRR.Body.String(), `"endDate":"2027-01-17"`) {
		t.Fatalf("unexpected classrooms/meta response: %d %s", metaRR.Code, metaRR.Body.String())
	}
	idleRR := doJSONReq(t, h, http.MethodGet, "/api/v1/classrooms/idle?date=2026-11-26&startNode=1&endNode=2&campusId=00002&buildingId=00003", tok, nil)
	if idleRR.Code != http.StatusOK || !strings.Contains(idleRR.Body.String(), `"name":"2605"`) {
		t.Fatalf("unexpected classrooms/idle response: %d %s", idleRR.Code, idleRR.Body.String())
	}
	// Invalid date or reversed node range must be rejected centrally with 400 BAD_REQUEST on HNIT as well
	badDateRR := doJSONReq(t, h, http.MethodGet, "/api/v1/classrooms/idle?date=2026/11/26&startNode=1&endNode=2", tok, nil)
	if badDateRR.Code != http.StatusBadRequest || !strings.Contains(badDateRR.Body.String(), `"BAD_REQUEST"`) {
		t.Fatalf("expected 400 for malformed date on HNIT, got %d %s", badDateRR.Code, badDateRR.Body.String())
	}
	badNodeRR := doJSONReq(t, h, http.MethodGet, "/api/v1/classrooms/idle?date=2026-11-26&startNode=5&endNode=2", tok, nil)
	if badNodeRR.Code != http.StatusBadRequest || !strings.Contains(badNodeRR.Body.String(), `"BAD_REQUEST"`) {
		t.Fatalf("expected 400 for reversed nodes on HNIT, got %d %s", badNodeRR.Code, badNodeRR.Body.String())
	}
}

func TestHYNUAndUSCEndToEnd(t *testing.T) {
	// Mock HYNU (encoded login + timetable DOM)
	hynuMux := http.NewServeMux()
	hynuMux.HandleFunc("/Logon.do", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("method") == "logon" && r.URL.Query().Get("flag") == "sess" {
			_, _ = w.Write([]byte("ABCDEFGHIJKLMNOPQRST#11111111111111111111"))
			return
		}
		_ = r.ParseForm()
		wantEncoded, _ := qzjsxsd.EncodeSessionLogin("202401", "secret", "ABCDEFGHIJKLMNOPQRST#11111111111111111111")
		if r.FormValue("userAccount") != "202401" || r.FormValue("userPassword") != "" || r.FormValue("encoded") != wantEncoded {
			_, _ = w.Write([]byte(`<html><head><title>登录</title></head><body><form id="loginForm"><font id="showMsg">用户名或密码错误</font></form></body></html>`))
			return
		}
		http.SetCookie(w, &http.Cookie{Name: "JSESSIONID", Value: "HYNU-ROOT", Path: "/"})
		http.SetCookie(w, &http.Cookie{Name: "SERVERID", Value: "122", Path: "/"})
		http.Redirect(w, r, "/jsxsd/framework/xsMain.htmlx", http.StatusFound)
	})
	hynuMux.HandleFunc("/jsxsd/framework/xsMain.htmlx", func(w http.ResponseWriter, r *http.Request) {
		http.SetCookie(w, &http.Cookie{Name: "JSESSIONID", Value: "HYNU-JXSXD", Path: "/jsxsd"})
		_, _ = w.Write([]byte(`<html><head><title>学生主页</title></head><body>OK</body></html>`))
	})
	hynuMux.HandleFunc("/jsxsd/framework/main_index_loadkb.jsp", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`<script>$("#li_showWeek").html("<span class=\"main_text main_color\">第13周</span>/20周");</script>`))
	})
	hynuMux.HandleFunc("/jsxsd/grxx/xsxx", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`<html><body><table id="xjkpTable">
			<tr><td>院系：美术学院</td><td>专业：视觉传达设计</td><td>学制：4</td><td>班级：2025视觉传达设计3班</td><td>学号：202401</td></tr>
			<tr><td>姓名</td><td>李小红</td><td>性别</td><td>女</td><td>入学日期</td><td>20250901</td></tr>
		</table></body></html>`))
	})
	hynuMux.HandleFunc("/jsxsd/xskb/xskb_list.do", func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.Header.Get("Cookie"), "JSESSIONID=HYNU-JXSXD") || !strings.Contains(r.Header.Get("Cookie"), "SERVERID=122") {
			_, _ = w.Write([]byte(`<html><head><title>登录</title></head><body><form id="loginForm"></form></body></html>`))
			return
		}
		_, _ = w.Write([]byte(`<html><body>
		<select id="xnxq01id"><option value="2026-2027-1" selected>2026-2027-1</option></select>
		<select id="zc"><option value="">全部</option><option value="13" selected>第13周</option></select>
		<table id="timetable">
			<tr><th>节次</th><th>星期一</th><th>星期二</th><th>星期三</th><th>星期四</th><th>星期五</th><th>星期六</th><th>星期日</th><th>备注</th></tr>
			<tr>
				<th>1-2</th>
				<td><div class="kbcontent">高等数学<br/><font title="老师">张教授</font><br/><font title="周次(节次)">1-8(周)[01-02节]</font><br/><font title="教室">东一101(东区)</font></div></td>
				<td><div class="kbcontent">大学体育Ⅲ<br/>(体育赛事推广)<br/><font title="教师">王老师</font><br/><font title="周次(节次)">2-5(周)[01-02节]</font><font name="xsks" style="display:none;">(实践:32)<br/></font></div></td>
				<td></td><td></td><td></td><td></td><td></td>
				<td><div class="kbcontent">备注课程<br/><font title="老师">X</font><br/><font title="周次(节次)">1-2(周)[01-02节]</font></div></td>
			</tr>
			<tr><th>备注:</th><td colspan="8">色彩风景写生 黄国和 2-5周;</td></tr>
		</table></body></html>`))
	})
	hynuMux.HandleFunc("/jsxsd/jxzl/jxzl_query", func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.Header.Get("Cookie"), "JSESSIONID=HYNU-JXSXD") {
			_, _ = w.Write([]byte(`<html><head><title>登录</title></head><body><form id="loginForm"></form></body></html>`))
			return
		}
		_, _ = w.Write([]byte(`<table><tr><th>周次</th><th>星期日</th><th>星期一</th></tr><tr><th>1</th><td title="2026年09月06">6</td><td title="2026年09月07">7</td></tr></table>`))
	})
	hynuMux.HandleFunc("/jsxsd/kscj/cjcx_query", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`<select id="kksj"><option value="">全部</option><option value="2026-2027-1" selected>2026-2027-1</option></select>`))
	})
	hynuMux.HandleFunc("/jsxsd/kscj/cjcx_list", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`<div>所修总学分:57.5 平均学分绩点:2.81 平均成绩:77.66</div><table id="dataList">
			<tr><th>序号</th><th>开课学期</th><th>课程编号</th><th>课程名称</th><th>成绩</th><th>成绩标识</th><th>学分</th><th>绩点</th><th>考核方式</th><th>考试性质</th><th>课程属性</th><th>课程性质</th></tr>
			<tr><td>1</td><td>2026-2027-1</td><td>23401TS1002</td><td>思想道德与法治</td><td>79</td><td></td><td>3</td><td>2.9</td><td>考试</td><td>正常考试</td><td>必修</td><td>通识教育课程</td></tr>
		</table>`))
	})
	hynuMux.HandleFunc("/jsxsd/kscj/djkscj_list", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`<table id="dataList">
			<tr><th rowspan="2">序号</th><th rowspan="2">考级课程(等级)</th><th colspan="4">分数类成绩</th><th colspan="3">等级类成绩</th><th rowspan="2">考级开始时间</th><th rowspan="2">考级结束时间</th></tr>
			<tr><th>笔试</th><th>机试</th><th>总成绩</th><th>非百分制成绩</th><th>笔试</th><th>机试</th><th>总成绩</th></tr>
			<tr><td>1</td><td>普通话水平测试</td><td></td><td></td><td>88.5</td><td>二级甲等</td><td></td><td></td><td>二级甲等</td><td>2026-05-12</td><td>2026-05-12</td></tr>
		</table>`))
	})
	hynuMux.HandleFunc("/jsxsd/xsks/xsksap_query", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`<select id="xnxqid"><option value="2026-2027-1" selected>2026-2027-1</option></select>`))
	})
	hynuMux.HandleFunc("/jsxsd/xsks/xsksap_list", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`<table id="dataList">
			<tr><th>序号</th><th>校区</th><th>考试场次</th><th>课程编号</th><th>课程名称</th><th>授课教师</th><th>考试时间</th><th>考场</th><th>座位号</th></tr>
			<tr><td>1</td><td>东校区</td><td>第1场</td><td>23401TS1002</td><td>思想道德与法治</td><td>张老师</td><td>2027-01-08 08:30-10:30</td><td>东九章楼201</td><td>12</td></tr>
		</table>`))
	})
	hynuMux.HandleFunc("/jsxsd/pyfa/topyfamx", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`<table id="mxh">
			<tr><th rowspan="2">课程体系</th><th rowspan="2">选课组</th><th rowspan="2">课程编号</th><th rowspan="2">课程名称</th><th rowspan="2">完成情况</th><th rowspan="2">课程性质</th><th rowspan="2">课程属性</th><th rowspan="2">学分</th><th colspan="5">学时分类</th><th rowspan="2">开设学期</th></tr>
			<tr><th>讲课学时</th><th>实践学时</th><th>讲座学时</th><th>实验学时</th><th>总学时</th></tr>
			<tr><td>通识教育课程</td><td></td><td>26410TS1001</td><td>计算机基础与人工智能应用</td><td></td><td>公共基础课</td><td>必修</td><td>3</td><td>24</td><td>48</td><td>0</td><td>0</td><td>72<!-- hidden --></td><td>1</td></tr>
		</table>`))
	})
	hynuMux.HandleFunc("/jsxsd/pyfa/pyfa_query", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`<table id="dataList">
			<tr><th>序号</th><th>开课学期</th><th>课程编号</th><th>课程名称</th><th>开课单位</th><th>学分</th><th>总学时</th><th>考核方式</th><th>课程性质</th><th>课程属性</th><th>是否考试</th></tr>
			<tr><td>1</td><td>2026-2027-1</td><td>CS101</td><td>设计基础</td><td>美术学院</td><td>3</td><td>48</td><td>考查</td><td>专业基础课</td><td>必修</td><td>否</td></tr>
		</table>`))
	})
	hynuMux.HandleFunc("/jsxsd/pyfa/pyfajc_query", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`<table id="dataList">
			<tr><th rowspan="2">序号</th><th rowspan="2">学年学期</th><th colspan="14">周次</th></tr>
			<tr><td>1</td><td>2</td><td>3</td><td>4</td><td>5</td><td>6</td><td>7</td><td>8</td><td>9</td><td>10</td><td>11</td><td>12</td><td>13</td><td>14</td></tr>
			<tr><td>+</td><td>2026年秋季学期</td><td>★</td><td>L</td><td>L</td><td>L</td><td>L</td><td>L</td><td>L</td><td>L</td><td>L</td><td>L</td><td>L</td><td>L</td><td>K</td><td>K</td></tr>
		</table>`))
	})
	hynuMux.HandleFunc("/jsxsd/xsxj/xsyjxx.do", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`<table><tr><th>序号</th><th>预警学期</th><th>预警名称</th><th>预警条件</th><th>处理结果</th><th>提示信息</th><th>对象名称</th><th>实际值</th></tr><tr><td colspan="8">未查询到数据</td></tr></table>`))
	})
	hynuMux.HandleFunc("/jsxsd/nxsjc/xsjczm", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`<table id="dataList">
			<tr><th>学年学期</th><th>ISBN书号</th><th>教材名称</th><th>作者</th><th>出版社</th><th>版次</th><th>教材定价</th></tr>
			<tr><td>2026-2027-1</td><td>9787040000002</td><td>设计心理学</td><td>李四</td><td>人民美术出版社</td><td>第3版</td><td>38.00</td></tr>
		</table>`))
	})
	hynuMux.HandleFunc("/jsxsd/nxsjc/xsjcqr", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`<table id="dataList">
			<tr><th>课程编号</th><th>课程名称</th><th>ISBN书号</th><th>教材名称</th><th>定价</th><th>版次</th><th>出版社</th></tr>
			<tr><td>ART201</td><td>设计心理学</td><td>9787040000002</td><td>设计心理学</td><td>38.00</td><td>第3版</td><td>人民美术出版社</td></tr>
		</table>`))
	})
	hynuMux.HandleFunc("/jsxsd/kbcx/kbxx_classroom", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`<select id="xnxqh"><option value="2026-2027-1" selected>2026-2027-1</option></select>
			<select id="kbjcmsid"><option value="9B0806CD12A94DB687199F6BAF3504E2">默认节次模式</option></select>
			<select id="xqid"><option value="">-请选择-</option><option value="00001">东校区</option><option value="00002">西校区</option></select>`))
	})
	hynuMux.HandleFunc("/jsxsd/kbcx/getJxlByAjax", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`[{"dm":"00028","dmmc":"东校区九章楼"}]`))
	})
	hynuMux.HandleFunc("/jsxsd/kbcx/kbxx_classroom_ifr", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		if r.FormValue("xqid") != "00001" {
			t.Fatalf("expected HYNU default xqid=00001, got %q", r.FormValue("xqid"))
		}
		_, _ = w.Write([]byte(`<table id="timetable">
			<tr><th>&nbsp;</th><th>星期一</th><th>星期二</th></tr>
			<tr><th>教室\节次</th><th>0102</th><th>0102</th></tr>
			<tr><td>九章楼101</td><td>&nbsp;</td><td>高等数学</td></tr>
		</table>`))
	})
	hynuSrv := httptest.NewServer(hynuMux)
	defer hynuSrv.Close()

	// Mock USC (captcha required + Sunday-first #kbtable DOM)
	pngBytes := makeTestPNG(t)
	uscMux := http.NewServeMux()
	uscMux.HandleFunc("/verifycode.servlet", func(w http.ResponseWriter, r *http.Request) {
		http.SetCookie(w, &http.Cookie{Name: "JSESSIONID", Value: "USC-PRE", Path: "/"})
		http.SetCookie(w, &http.Cookie{Name: "SERVERID", Value: "125", Path: "/"})
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(pngBytes)
	})
	uscMux.HandleFunc("/Logon.do", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		ck, err := r.Cookie("JSESSIONID")
		sid, errSid := r.Cookie("SERVERID")
		if err != nil || ck.Value != "USC-PRE" || errSid != nil || sid.Value != "125" || r.FormValue("RANDOMCODE") != "7391" {
			_, _ = w.Write([]byte(`<html><head><title>登录</title></head><body><form id="loginForm"><li id="showMsg">验证码错误!!</li></form></body></html>`))
			return
		}
		if r.FormValue("userAccount") == "locked" {
			_, _ = w.Write([]byte(`<html><head><title>登录</title></head><body><form id="loginForm"><li id="showMsg">该帐号已锁定,请联系管理员!</li></form></body></html>`))
			return
		}
		if r.FormValue("userAccount") != "202402" || r.FormValue("userPassword") != "uscpass" {
			_, _ = w.Write([]byte(`<html><head><title>登录</title></head><body><form id="loginForm"><li id="showMsg">用户名或密码错误</li></form></body></html>`))
			return
		}
		http.SetCookie(w, &http.Cookie{Name: "JSESSIONID", Value: "USC-ROOT", Path: "/"})
		http.Redirect(w, r, "/jsxsd/framework/xsMain.jsp", http.StatusFound)
	})
	uscMux.HandleFunc("/jsxsd/framework/xsMain.jsp", func(w http.ResponseWriter, r *http.Request) {
		http.SetCookie(w, &http.Cookie{Name: "JSESSIONID", Value: "USC-JXSXD", Path: "/jsxsd"})
		_, _ = w.Write([]byte(`<html><head><title>教务系统</title></head><body>OK</body></html>`))
	})
	uscMux.HandleFunc("/jsxsd/framework/main_index_loadkb.jsp", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`<script>$("#li_showWeek").html("<span class='main_text'>第12周</span>/19周");</script>`))
	})
	uscMux.HandleFunc("/jsxsd/grxx/xsxx", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`<html><body><table id="xjkpTable">
			<tr><td>院系：计算机学院</td><td>专业：软件工程</td><td>学制：4</td><td>班级：软件2401</td><td>学号：202402</td></tr>
			<tr><td>姓名</td><td>张伟</td><td>性别</td><td>男</td><td>入学日期</td><td>20240901</td></tr>
		</table></body></html>`))
	})
	uscMux.HandleFunc("/jsxsd/xskb/xskb_list.do", func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.Header.Get("Cookie"), "JSESSIONID=USC-JXSXD") || !strings.Contains(r.Header.Get("Cookie"), "SERVERID=125") {
			_, _ = w.Write([]byte(`<html><head><title>登录</title></head><body><form id="loginForm"></form></body></html>`))
			return
		}
		_, _ = w.Write([]byte(`<html><body>
		<select id="xnxq01id"><option value="2026-2027-1" selected>2026-2027-1</option></select>
		<table id="kbtable">
			<tr><th>星期日</th><th>星期一</th><th>星期二</th><th>星期三</th><th>星期四</th><th>星期五</th><th>星期六</th></tr>
			<tr>
				<td><div class="kbcontent">大学物理 O<br/><font title="老师">刘老师</font><br/><font title="周次(节次)">1-4(单周)[01-02节]</font><br/><font title="教室">南华楼201</font></div></td>
				<td></td><td></td><td></td><td></td><td></td><td></td>
			</tr>
			<tr><th>备注:</th><td colspan="7">形势与政策（3） 郑重 3,5周;</td></tr>
		</table></body></html>`))
	})
	uscMux.HandleFunc("/jsxsd/jxzl/jxzl_query", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`<table><tr><th>周次</th><th>星期日</th><th>星期一</th><th>星期六</th></tr><tr><td>1</td><td title="2026年09月06">6</td><td title="2026年09月07">7</td><td title="2026年09月12">12</td></tr><tr><td>19</td><td></td><td></td><td title="2027年01月16">16</td></tr></table>`))
	})
	uscMux.HandleFunc("/jsxsd/kscj/cjcx_query", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`<select id="kksj"><option value="">全部</option><option value="2026-2027-1" selected>2026-2027-1</option></select>`))
	})
	uscMux.HandleFunc("/jsxsd/kscj/cjcx_list", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		xsfs := r.FormValue("xsfs")
		rows := `<tr><td>1</td><td>2026年秋季学期</td><td>CS101</td><td>数据结构</td><td>65</td><td></td><td>4</td><td>1.5</td><td>考试</td><td>正常考试</td><td>必修</td><td>专业核心</td></tr>
			<tr><td>2</td><td>2026年秋季学期</td><td>CS101</td><td>数据结构</td><td>92</td><td></td><td>4</td><td>4.2</td><td>考试</td><td>重修</td><td>必修</td><td>专业核心</td></tr>`
		if xsfs == "max" {
			rows = `<tr><td>1</td><td>2026年秋季学期</td><td>CS101</td><td>数据结构</td><td>92</td><td></td><td>4</td><td>4.2</td><td>考试</td><td>正常考试</td><td>必修</td><td>专业核心</td></tr>`
		}
		_, _ = w.Write([]byte(`<div>所修总学分：48 平均学分绩点：3.75 平均成绩：87.2</div><table id="dataList">
			<tr><th>序号</th><th>开课学期</th><th>课程编号</th><th>课程名称</th><th>成绩</th><th>成绩标识</th><th>学分</th><th>绩点</th><th>考核方式</th><th>考试性质</th><th>课程属性</th><th>课程性质</th></tr>` + rows + `</table>`))
	})
	uscMux.HandleFunc("/jsxsd/kscj/djkscj_list", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`<table id="dataList">
			<tr><th rowspan="2">序号</th><th rowspan="2">考级课程</th><th colspan="3">分数</th><th colspan="3">等级</th><th rowspan="2">考级时间</th></tr>
			<tr><th>笔试</th><th>机试</th><th>总成绩</th><th>笔试</th><th>机试</th><th>总成绩</th></tr>
			<tr><td>1</td><td>全国大学英语四级</td><td></td><td></td><td>525</td><td></td><td></td><td>四级</td><td>2025-12</td></tr>
		</table>`))
	})
	uscMux.HandleFunc("/jsxsd/xsks/xsksap_query", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`<select id="xnxqid"><option value="2026-2027-1" selected>2026-2027-1</option></select>`))
	})
	uscMux.HandleFunc("/jsxsd/xsks/xsksap_list", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`<table id="dataList">
			<tr><th>序号</th><th>课程编号</th><th>课程名称</th><th>校区</th><th>考试地点</th><th>座位号</th><th>考试周次</th><th>考试星期</th><th>考试时间</th></tr>
			<tr><td>1</td><td>PHY101</td><td>大学物理</td><td>雨母校区</td><td>崇德楼203</td><td>18</td><td>18周</td><td>星期二</td><td>09:00-11:00</td></tr>
		</table>`))
	})
	uscMux.HandleFunc("/jsxsd/pyfa/topyfamx", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`<table id="mxh">
			<tr><th rowspan="2">课程体系</th><th rowspan="2">课程编号</th><th rowspan="2">课程名称</th><th rowspan="2">完成情况</th><th rowspan="2">课程性质</th><th rowspan="2">课程属性</th><th rowspan="2">学分</th><th colspan="2">学时分类</th><th rowspan="2">总学时</th><th rowspan="2">开设学期</th></tr>
			<tr><th>理论课时</th><th>实验课时</th></tr>
			<tr><td>专业核心</td><td>CS101</td><td>数据结构</td><td>已修</td><td>专业课</td><td>必修</td><td>4</td><td>48</td><td>16</td><td>64</td><td>2026年秋季学期</td></tr>
		</table>`))
	})
	uscMux.HandleFunc("/jsxsd/pyfa/pyfa_query", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`<table id="dataList">
			<tr><th>课程编号</th><th>课程名称</th><th>学分</th><th>总学时</th><th>开课学期</th><th>课程属性</th><th>课程性质</th><th>考核方式</th><th>开课单位</th><th>是否考试</th></tr>
			<tr><td>CS202</td><td>操作系统</td><td>3</td><td>48</td><td>2026-2027-1</td><td>必修</td><td>学科基础</td><td>考试</td><td>计算机学院</td><td>是</td></tr>
		</table>`))
	})
	uscMux.HandleFunc("/jsxsd/pyfa/pyfajc_query", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`<div>[★]军训,[L]理论教学,[K]考试</div><table id="dataList">
			<tr><td>1</td><td>2</td><td>3</td><td>4</td><td>5</td><td>6</td><td>7</td><td>8</td><td>9</td><td>10</td><td>11</td><td>12</td></tr>
			<tr><td>+</td><td>2026年秋季学期</td><td>★</td><td>L</td><td>L</td><td>L</td><td>L</td><td>L</td><td>L</td><td>L</td><td>L</td><td>L</td><td>L</td><td>L</td></tr>
		</table>`))
	})
	uscMux.HandleFunc("/jsxsd/xsxj/xsyjxx.do", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`<table>
			<tr><th>序号</th><th>预警学期</th><th>预警名称</th><th>预警条件</th><th>处理结果</th><th>提示信息</th><th>对象名称</th><th>实际值</th></tr>
			<tr><td>1</td><td>2025-2026-2</td><td>学分提示</td><td>学分不足</td><td>提示</td><td>注意修读</td><td>学分</td><td>20</td></tr>
		</table>`))
	})
	uscMux.HandleFunc("/jsxsd/nxsjcByNhdx/xsjczm", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`<table id="dataList">
			<tr><th>学年学期</th><th>课程</th><th>教材名称</th><th>作者</th><th>ISBN书号</th><th>出版社</th><th>版本</th><th>教材定价</th></tr>
			<tr><td>2026-2027-1</td><td>大学物理</td><td>大学物理（上）</td><td>张三</td><td>9787040000001</td><td>高教社</td><td></td><td>45.00</td></tr>
		</table>`))
	})
	uscMux.HandleFunc("/jsxsd/nxsjcByNhdx/xsjcqr", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`<table id="dataList">
			<tr><th>课程名称</th><th>教材名称</th><th>ISBN书号</th><th>出版社</th><th>版次</th><th>定价</th></tr>
			<tr><td>大学物理</td><td>大学物理（上）</td><td>9787040000001</td><td>高教社</td><td>第6版</td><td>45.00</td></tr>
		</table>`))
	})
	uscMux.HandleFunc("/jsxsd/kbcx/kbxx_classroom", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`<html><body>
			<select id="xnxqh"><option value="2026-2027-1" selected>2026-2027-1</option></select>
			<select id="xqid"><option value="1">红湘校区</option><option value="2" selected>雨母校区</option></select>
			<select id="kbjcmsid"><option value="MOD-1" selected>默认模式</option></select>
		</body></html>`))
	})
	uscMux.HandleFunc("/jsxsd/kbcx/getJxlByAjax", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`[{"dm":"16","dmmc":"雨母楼"}]`))
	})
	uscMux.HandleFunc("/jsxsd/kbcx/kbxx_classroom_ifr", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`<table id="kbtable">
			<tr><th rowspan="2">教室</th><th colspan="2">星期日</th><th colspan="2">星期一</th></tr>
			<tr><th>0102</th><th>0304</th><th>0102</th><th>0304</th></tr>
			<tr><td>雨母101</td><td>占</td><td></td><td></td><td>占</td></tr>
			<tr><td>雨母102</td><td></td><td></td><td>高等数学</td><td></td></tr>
		</table>`))
	})
	uscSrv := httptest.NewServer(uscMux)
	defer uscSrv.Close()

	h := newMockTestHandler(t, "", hynuSrv.URL, uscSrv.URL)

	// 1. Test HYNU login & schedule
	hynuLogin := doJSONReq(t, h, http.MethodPost, "/api/v1/auth/login", "", model.LoginRequest{
		School: "hynu", Account: "202401", Password: "secret",
	})
	if hynuLogin.Code != http.StatusOK {
		t.Fatalf("HYNU login failed: %d %s", hynuLogin.Code, hynuLogin.Body.String())
	}
	var hynuEnv struct{ Data model.LoginResponse }
	_ = json.Unmarshal(hynuLogin.Body.Bytes(), &hynuEnv)
	if hynuEnv.Data.User == nil || hynuEnv.Data.User.Major != "视觉传达设计" || hynuEnv.Data.User.Grade != "2025" {
		t.Fatalf("unexpected HYNU login user profile: %+v", hynuEnv.Data.User)
	}
	hynuTok := hynuEnv.Data.SessionToken

	hynuSched := doJSONReq(t, h, http.MethodGet, "/api/v1/schedule", hynuTok, nil)
	if hynuSched.Code != http.StatusOK {
		t.Fatalf("HYNU schedule failed: %d %s", hynuSched.Code, hynuSched.Body.String())
	}
	var hynuSchedEnv struct{ Data model.ScheduleResponse }
	_ = json.Unmarshal(hynuSched.Body.Bytes(), &hynuSchedEnv)
	if len(hynuSchedEnv.Data.Courses) != 2 || hynuSchedEnv.Data.Courses[0].Weekday != 1 || hynuSchedEnv.Data.Courses[0].Name != "高等数学" || hynuSchedEnv.Data.Courses[1].Name != "大学体育Ⅲ (体育赛事推广)" {
		t.Fatalf("unexpected HYNU schedule: %+v", hynuSchedEnv.Data)
	}
	if hynuSchedEnv.Data.Courses[0].StartTime != "08:30" || hynuSchedEnv.Data.Courses[0].EndTime != "10:10" {
		t.Fatalf("expected normalized startTime/endTime on HYNU course, got %+v", hynuSchedEnv.Data.Courses[0])
	}
	if len(hynuSchedEnv.Data.UnscheduledCourses) != 1 || hynuSchedEnv.Data.UnscheduledCourses[0].Name != "色彩风景写生" {
		t.Fatalf("expected 1 unscheduled course on HYNU, got %+v", hynuSchedEnv.Data.UnscheduledCourses)
	}
	if len(hynuSchedEnv.Data.Terms) != 1 || hynuSchedEnv.Data.Terms[0].StartDate != "2026-09-07" || hynuSchedEnv.Data.Terms[0].CurrentWeek != 13 || len(hynuSchedEnv.Data.Terms[0].TimeSlots) != 12 {
		t.Fatalf("unexpected HYNU term metadata: %+v", hynuSchedEnv.Data.Terms)
	}

	// Verify all full HYNU capabilities
	hynuMe := doJSONReq(t, h, http.MethodGet, "/api/v1/me", hynuTok, nil)
	if hynuMe.Code != http.StatusOK || !strings.Contains(hynuMe.Body.String(), `"academy":"美术学院"`) {
		t.Fatalf("unexpected HYNU /me response: %d %s", hynuMe.Code, hynuMe.Body.String())
	}
	hynuTerms := doJSONReq(t, h, http.MethodGet, "/api/v1/terms", hynuTok, nil)
	if hynuTerms.Code != http.StatusOK || !strings.Contains(hynuTerms.Body.String(), `"currentTermId":"2026-2027-1"`) {
		t.Fatalf("unexpected HYNU /terms response: %d %s", hynuTerms.Code, hynuTerms.Body.String())
	}
	hynuGrades := doJSONReq(t, h, http.MethodGet, "/api/v1/grades", hynuTok, nil)
	if hynuGrades.Code != http.StatusOK || !strings.Contains(hynuGrades.Body.String(), `"avgGpa":"2.81"`) || !strings.Contains(hynuGrades.Body.String(), `"totalCredits":"57.5"`) {
		t.Fatalf("unexpected HYNU /grades response: %d %s", hynuGrades.Code, hynuGrades.Body.String())
	}
	hynuSocial := doJSONReq(t, h, http.MethodGet, "/api/v1/social-grades", hynuTok, nil)
	if hynuSocial.Code != http.StatusOK || !strings.Contains(hynuSocial.Body.String(), `"gradeName":"二级甲等"`) || !strings.Contains(hynuSocial.Body.String(), `"examDate":"2026-05-12"`) {
		t.Fatalf("unexpected HYNU /social-grades response: %d %s", hynuSocial.Code, hynuSocial.Body.String())
	}
	hynuExams := doJSONReq(t, h, http.MethodGet, "/api/v1/exams", hynuTok, nil)
	if hynuExams.Code != http.StatusOK || !strings.Contains(hynuExams.Body.String(), `东九章楼201`) {
		t.Fatalf("unexpected HYNU /exams response: %d %s", hynuExams.Code, hynuExams.Body.String())
	}
	hynuPlanG := doJSONReq(t, h, http.MethodGet, "/api/v1/training-plan?source=guidance", hynuTok, nil)
	if hynuPlanG.Code != http.StatusOK || !strings.Contains(hynuPlanG.Body.String(), `"name":"讲课学时"`) || !strings.Contains(hynuPlanG.Body.String(), `"totalHours":"72"`) {
		t.Fatalf("unexpected HYNU guidance plan response: %d %s", hynuPlanG.Code, hynuPlanG.Body.String())
	}
	hynuPlanE := doJSONReq(t, h, http.MethodGet, "/api/v1/training-plan?source=execution", hynuTok, nil)
	if hynuPlanE.Code != http.StatusOK || !strings.Contains(hynuPlanE.Body.String(), `"courseName":"设计基础"`) {
		t.Fatalf("unexpected HYNU execution plan response: %d %s", hynuPlanE.Code, hynuPlanE.Body.String())
	}
	hynuProg := doJSONReq(t, h, http.MethodGet, "/api/v1/teaching-progress", hynuTok, nil)
	if hynuProg.Code != http.StatusOK || !strings.Contains(hynuProg.Body.String(), `"isCurrent":true`) {
		t.Fatalf("unexpected HYNU teaching-progress response: %d %s", hynuProg.Code, hynuProg.Body.String())
	}
	hynuWarn := doJSONReq(t, h, http.MethodGet, "/api/v1/academic-warnings", hynuTok, nil)
	if hynuWarn.Code != http.StatusOK || !strings.Contains(hynuWarn.Body.String(), `"items":[]`) {
		t.Fatalf("unexpected HYNU academic-warnings response: %d %s", hynuWarn.Code, hynuWarn.Body.String())
	}
	hynuBooks := doJSONReq(t, h, http.MethodGet, "/api/v1/textbooks", hynuTok, nil)
	if hynuBooks.Code != http.StatusOK || !strings.Contains(hynuBooks.Body.String(), `"edition":"第3版"`) || !strings.Contains(hynuBooks.Body.String(), `"author":"李四"`) {
		t.Fatalf("unexpected HYNU textbooks response: %d %s", hynuBooks.Code, hynuBooks.Body.String())
	}
	hynuMeta := doJSONReq(t, h, http.MethodGet, "/api/v1/classrooms/meta?campusId=00001", hynuTok, nil)
	if hynuMeta.Code != http.StatusOK || !strings.Contains(hynuMeta.Body.String(), `"name":"东校区九章楼"`) {
		t.Fatalf("unexpected HYNU classrooms/meta response: %d %s", hynuMeta.Code, hynuMeta.Body.String())
	}
	hynuIdle := doJSONReq(t, h, http.MethodGet, "/api/v1/classrooms/idle?date=2026-09-07&startNode=1&endNode=2&buildingId=00028", hynuTok, nil)
	if hynuIdle.Code != http.StatusOK || !strings.Contains(hynuIdle.Body.String(), `"name":"九章楼101"`) {
		t.Fatalf("unexpected HYNU classrooms/idle response: %d %s", hynuIdle.Code, hynuIdle.Body.String())
	}

	// 2. Test USC interactive captcha: missing captcha -> 428 CAPTCHA_REQUIRED
	uscMissingCap := doJSONReq(t, h, http.MethodPost, "/api/v1/auth/login", "", model.LoginRequest{
		School: "usc", Account: "202402", Password: "uscpass",
	})
	if uscMissingCap.Code != http.StatusPreconditionRequired {
		t.Fatalf("expected 428 CAPTCHA_REQUIRED, got %d (%s)", uscMissingCap.Code, uscMissingCap.Body.String())
	}
	var capPrompt struct {
		Code string                 `json:"code"`
		Data model.CaptchaChallenge `json:"data"`
	}
	_ = json.Unmarshal(uscMissingCap.Body.Bytes(), &capPrompt)
	if capPrompt.Code != "CAPTCHA_REQUIRED" || capPrompt.Data.ChallengeToken == "" || !strings.HasPrefix(capPrompt.Data.ImageDataURL, "data:image/png;base64,") {
		t.Fatalf("unexpected captcha challenge response: %+v", capPrompt)
	}

	// Wrong captcha -> 401 INVALID_CAPTCHA with refreshed challenge
	uscWrongCap := doJSONReq(t, h, http.MethodPost, "/api/v1/auth/login", "", model.LoginRequest{
		School: "usc", Account: "202402", Password: "uscpass",
		Captcha: &model.CaptchaInput{Token: capPrompt.Data.ChallengeToken, Code: "0000"},
	})
	if uscWrongCap.Code != http.StatusUnauthorized || !strings.Contains(uscWrongCap.Body.String(), `"INVALID_CAPTCHA"`) {
		t.Fatalf("expected 401 INVALID_CAPTCHA, got %d %s", uscWrongCap.Code, uscWrongCap.Body.String())
	}

	// Fetch fresh captcha via GET /api/v1/auth/captcha?school=usc and verify locked account mapping
	capLocked := doJSONReq(t, h, http.MethodGet, "/api/v1/auth/captcha?school=usc", "", nil)
	if capLocked.Code != http.StatusOK {
		t.Fatalf("GET captcha for locked check failed: %d %s", capLocked.Code, capLocked.Body.String())
	}
	_ = json.Unmarshal(capLocked.Body.Bytes(), &capPrompt)
	uscLocked := doJSONReq(t, h, http.MethodPost, "/api/v1/auth/login", "", model.LoginRequest{
		School: "usc", Account: "locked", Password: "any",
		Captcha: &model.CaptchaInput{Token: capPrompt.Data.ChallengeToken, Code: "7391"},
	})
	if uscLocked.Code != http.StatusForbidden || !strings.Contains(uscLocked.Body.String(), `"ACCOUNT_LOCKED"`) {
		t.Fatalf("expected 403 ACCOUNT_LOCKED, got %d %s", uscLocked.Code, uscLocked.Body.String())
	}

	// Fetch fresh captcha via GET /api/v1/auth/captcha?school=usc and log in cleanly
	capGet := doJSONReq(t, h, http.MethodGet, "/api/v1/auth/captcha?school=usc", "", nil)
	if capGet.Code != http.StatusOK {
		t.Fatalf("GET captcha failed: %d %s", capGet.Code, capGet.Body.String())
	}
	_ = json.Unmarshal(capGet.Body.Bytes(), &capPrompt)

	uscLogin := doJSONReq(t, h, http.MethodPost, "/api/v1/auth/login", "", model.LoginRequest{
		School: "usc", Account: "202402", Password: "uscpass",
		Captcha: &model.CaptchaInput{Token: capPrompt.Data.ChallengeToken, Code: "7391"},
	})
	if uscLogin.Code != http.StatusOK {
		t.Fatalf("USC login failed: %d %s", uscLogin.Code, uscLogin.Body.String())
	}
	var uscEnv struct{ Data model.LoginResponse }
	_ = json.Unmarshal(uscLogin.Body.Bytes(), &uscEnv)
	if uscEnv.Data.User == nil || uscEnv.Data.User.Major != "软件工程" || uscEnv.Data.User.Grade != "2024" {
		t.Fatalf("unexpected USC login user profile: %+v", uscEnv.Data.User)
	}
	uscTok := uscEnv.Data.SessionToken

	uscSched := doJSONReq(t, h, http.MethodGet, "/api/v1/schedule", uscTok, nil)
	if uscSched.Code != http.StatusOK {
		t.Fatalf("USC schedule failed: %d %s", uscSched.Code, uscSched.Body.String())
	}
	var uscSchedEnv struct{ Data model.ScheduleResponse }
	_ = json.Unmarshal(uscSched.Body.Bytes(), &uscSchedEnv)
	if len(uscSchedEnv.Data.Courses) != 1 || uscSchedEnv.Data.Courses[0].Weekday != 7 || uscSchedEnv.Data.Courses[0].Name != "大学物理" {
		t.Fatalf("unexpected USC schedule: %+v", uscSchedEnv.Data)
	}
	if !reflect.DeepEqual(uscSchedEnv.Data.Courses[0].Weeks, []int{1, 3}) {
		t.Fatalf("unexpected USC odd weeks: %v", uscSchedEnv.Data.Courses[0].Weeks)
	}
	if uscSchedEnv.Data.Courses[0].StartTime != "08:00" || uscSchedEnv.Data.Courses[0].EndTime != "09:40" {
		t.Fatalf("expected normalized startTime/endTime on USC course, got %+v", uscSchedEnv.Data.Courses[0])
	}
	if len(uscSchedEnv.Data.UnscheduledCourses) != 1 || uscSchedEnv.Data.UnscheduledCourses[0].Name != "形势与政策（3）" {
		t.Fatalf("expected 1 unscheduled remark course on USC, got %+v", uscSchedEnv.Data.UnscheduledCourses)
	}
	if len(uscSchedEnv.Data.Terms) != 1 || uscSchedEnv.Data.Terms[0].CurrentWeek != 12 {
		t.Fatalf("expected USC currentWeek 12 from main_index_loadkb.jsp fallback, got %+v", uscSchedEnv.Data.Terms)
	}

	// Verify all full USC capabilities
	uscMe := doJSONReq(t, h, http.MethodGet, "/api/v1/me", uscTok, nil)
	if uscMe.Code != http.StatusOK || !strings.Contains(uscMe.Body.String(), `"major":"软件工程"`) {
		t.Fatalf("unexpected USC /me response: %d %s", uscMe.Code, uscMe.Body.String())
	}
	uscTerms := doJSONReq(t, h, http.MethodGet, "/api/v1/terms", uscTok, nil)
	if uscTerms.Code != http.StatusOK || !strings.Contains(uscTerms.Body.String(), `"currentTermId":"2026-2027-1"`) {
		t.Fatalf("unexpected USC /terms response: %d %s", uscTerms.Code, uscTerms.Body.String())
	}
	uscGradesAll := doJSONReq(t, h, http.MethodGet, "/api/v1/grades?mode=all", uscTok, nil)
	var uscGradesAllEnv struct{ Data model.GradesResponse }
	_ = json.Unmarshal(uscGradesAll.Body.Bytes(), &uscGradesAllEnv)
	if uscGradesAll.Code != http.StatusOK || len(uscGradesAllEnv.Data.Items) != 2 || uscGradesAllEnv.Data.AvgGPA != "3.75" || uscGradesAllEnv.Data.AvgScore != "87.2" {
		t.Fatalf("unexpected USC /grades?mode=all response: %d %s", uscGradesAll.Code, uscGradesAll.Body.String())
	}
	uscGradesBest := doJSONReq(t, h, http.MethodGet, "/api/v1/grades?mode=best", uscTok, nil)
	var uscGradesBestEnv struct{ Data model.GradesResponse }
	_ = json.Unmarshal(uscGradesBest.Body.Bytes(), &uscGradesBestEnv)
	if uscGradesBest.Code != http.StatusOK || len(uscGradesBestEnv.Data.Items) != 1 {
		t.Fatalf("unexpected USC /grades?mode=best response: %d %s", uscGradesBest.Code, uscGradesBest.Body.String())
	}
	uscSocial := doJSONReq(t, h, http.MethodGet, "/api/v1/social-grades", uscTok, nil)
	if uscSocial.Code != http.StatusOK || !strings.Contains(uscSocial.Body.String(), `"overallScore":"525"`) {
		t.Fatalf("unexpected USC /social-grades response: %d %s", uscSocial.Code, uscSocial.Body.String())
	}
	uscExams := doJSONReq(t, h, http.MethodGet, "/api/v1/exams", uscTok, nil)
	if uscExams.Code != http.StatusOK || !strings.Contains(uscExams.Body.String(), `崇德楼203`) {
		t.Fatalf("unexpected USC /exams response: %d %s", uscExams.Code, uscExams.Body.String())
	}
	uscPlanGuidance := doJSONReq(t, h, http.MethodGet, "/api/v1/training-plan?source=guidance", uscTok, nil)
	if uscPlanGuidance.Code != http.StatusOK || !strings.Contains(uscPlanGuidance.Body.String(), `"courseName":"数据结构"`) || !strings.Contains(uscPlanGuidance.Body.String(), `"name":"理论课时"`) {
		t.Fatalf("unexpected USC guidance training-plan response: %d %s", uscPlanGuidance.Code, uscPlanGuidance.Body.String())
	}
	uscPlanExec := doJSONReq(t, h, http.MethodGet, "/api/v1/training-plan?source=execution", uscTok, nil)
	if uscPlanExec.Code != http.StatusOK || !strings.Contains(uscPlanExec.Body.String(), `"courseName":"操作系统"`) {
		t.Fatalf("unexpected USC execution training-plan response: %d %s", uscPlanExec.Code, uscPlanExec.Body.String())
	}
	uscProg := doJSONReq(t, h, http.MethodGet, "/api/v1/teaching-progress", uscTok, nil)
	if uscProg.Code != http.StatusOK || !strings.Contains(uscProg.Body.String(), `"progressName":"军训"`) || !strings.Contains(uscProg.Body.String(), `"isCurrent":true`) {
		t.Fatalf("unexpected USC teaching-progress response: %d %s", uscProg.Code, uscProg.Body.String())
	}
	uscWarn := doJSONReq(t, h, http.MethodGet, "/api/v1/academic-warnings", uscTok, nil)
	if uscWarn.Code != http.StatusOK || !strings.Contains(uscWarn.Body.String(), `"warningName":"学分提示"`) {
		t.Fatalf("unexpected USC academic-warnings response: %d %s", uscWarn.Code, uscWarn.Body.String())
	}
	uscBooks := doJSONReq(t, h, http.MethodGet, "/api/v1/textbooks", uscTok, nil)
	if uscBooks.Code != http.StatusOK || !strings.Contains(uscBooks.Body.String(), `"author":"张三"`) || !strings.Contains(uscBooks.Body.String(), `"edition":"第6版"`) {
		t.Fatalf("unexpected USC textbooks response: %d %s", uscBooks.Code, uscBooks.Body.String())
	}
	uscMeta := doJSONReq(t, h, http.MethodGet, "/api/v1/classrooms/meta?campusId=2", uscTok, nil)
	if uscMeta.Code != http.StatusOK || !strings.Contains(uscMeta.Body.String(), `"name":"雨母楼"`) || !strings.Contains(uscMeta.Body.String(), `"endDate":"2027-01-16"`) {
		t.Fatalf("unexpected USC classrooms/meta response: %d %s", uscMeta.Code, uscMeta.Body.String())
	}
	uscIdle := doJSONReq(t, h, http.MethodGet, "/api/v1/classrooms/idle?date=2026-09-07&startNode=1&endNode=2&campusId=2&buildingId=16", uscTok, nil)
	var uscIdleEnv struct{ Data model.IdleClassroomsResponse }
	_ = json.Unmarshal(uscIdle.Body.Bytes(), &uscIdleEnv)
	if uscIdle.Code != http.StatusOK || len(uscIdleEnv.Data.Items) != 1 || uscIdleEnv.Data.Items[0].Name != "雨母101" {
		t.Fatalf("unexpected USC classrooms/idle response: %d %s", uscIdle.Code, uscIdle.Body.String())
	}
}

func TestRouterMiddlewareAndEdgeCases(t *testing.T) {
	h := newMockTestHandler(t, "", "", "")

	// CORS preflight & HEAD /health & security headers
	opt := doJSONReq(t, h, http.MethodOptions, "/api/v1/schools", "", nil)
	if opt.Code != http.StatusNoContent || opt.Header().Get("Access-Control-Allow-Origin") != "*" || opt.Header().Get("Access-Control-Max-Age") != "86400" {
		t.Fatalf("unexpected OPTIONS response: %d %v", opt.Code, opt.Header())
	}
	headRR := doJSONReq(t, h, http.MethodHead, "/health", "", nil)
	if headRR.Code != http.StatusOK || headRR.Body.Len() != 0 || headRR.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("unexpected HEAD /health response: %d len=%d hdr=%v", headRR.Code, headRR.Body.Len(), headRR.Header())
	}

	// Schools discovery
	schoolsRR := doJSONReq(t, h, http.MethodGet, "/api/v1/schools", "", nil)
	if schoolsRR.Code != http.StatusOK || !strings.Contains(schoolsRR.Body.String(), `"requiresCaptcha":true`) {
		t.Fatalf("unexpected /api/v1/schools: %d %s", schoolsRR.Code, schoolsRR.Body.String())
	}

	// Wrong method -> 405
	methodRR := doJSONReq(t, h, http.MethodGet, "/api/v1/auth/login", "", nil)
	if methodRR.Code != http.StatusMethodNotAllowed {
		t.Fatalf("expected 405, got %d", methodRR.Code)
	}

	// Unknown API path -> JSON 404
	notFoundRR := doJSONReq(t, h, http.MethodGet, "/api/v1/does-not-exist", "", nil)
	if notFoundRR.Code != http.StatusNotFound || !strings.Contains(notFoundRR.Body.String(), `"NOT_FOUND"`) {
		t.Fatalf("expected JSON 404, got %d %s", notFoundRR.Code, notFoundRR.Body.String())
	}

	// Browser HTML unknown path -> 302 /404.html
	browserReq := httptest.NewRequest(http.MethodGet, "/missing-page", nil)
	browserReq.Header.Set("Accept", "text/html,application/xhtml+xml")
	browserRR := httptest.NewRecorder()
	h.ServeHTTP(browserRR, browserReq)
	if browserRR.Code != http.StatusFound || browserRR.Header().Get("Location") != "/404.html" {
		t.Fatalf("expected 302 to /404.html, got %d %s", browserRR.Code, browserRR.Header().Get("Location"))
	}

	// Root entrypoint Handler and ServeFixedRoute (simulating mount-prefix stripping)
	rootReq := httptest.NewRequest(http.MethodGet, "/health", nil)
	rootRR := httptest.NewRecorder()
	Handler(rootRR, rootReq)
	if rootRR.Code != http.StatusOK || !strings.Contains(rootRR.Body.String(), `"healthy"`) {
		t.Fatalf("unexpected root Handler /health response: %d %s", rootRR.Code, rootRR.Body.String())
	}

	strippedReq := httptest.NewRequest(http.MethodGet, "/", nil)
	strippedRR := httptest.NewRecorder()
	api.ServeFixedRoute("/api/v1/schools", strippedRR, strippedReq)
	if strippedRR.Code != http.StatusOK || !strings.Contains(strippedRR.Body.String(), `"hnit"`) {
		t.Fatalf("unexpected ServeFixedRoute /api/v1/schools response: %d %s", strippedRR.Code, strippedRR.Body.String())
	}

	// Multiple trailing slashes collapse cleanly
	slashRR := doJSONReq(t, h, http.MethodGet, "/api/v1/schools//", "", nil)
	if slashRR.Code != http.StatusOK || !strings.Contains(slashRR.Body.String(), `"hnit"`) {
		t.Fatalf("unexpected /api/v1/schools// response: %d %s", slashRR.Code, slashRR.Body.String())
	}

	// ServeFixedRoute tolerates nil req.URL without panicking
	nilURLReq := strippedReq.Clone(strippedReq.Context())
	nilURLReq.URL = nil
	nilURLRR := httptest.NewRecorder()
	api.ServeFixedRoute("/api/v1/schools", nilURLRR, nilURLReq)
	if nilURLRR.Code != http.StatusOK || !strings.Contains(nilURLRR.Body.String(), `"hnit"`) {
		t.Fatalf("unexpected ServeFixedRoute nil URL response: %d %s", nilURLRR.Code, nilURLRR.Body.String())
	}
}
