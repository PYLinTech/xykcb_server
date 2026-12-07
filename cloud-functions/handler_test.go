package main

import (
	"bytes"
	"compress/gzip"
	"crypto/aes"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"xykcb-server/internal/api"
	"xykcb-server/internal/auth"
	"xykcb-server/internal/bridge"
	"xykcb-server/internal/config"
	"xykcb-server/internal/httpclient"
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

func newTestRSAKey(t *testing.T) (*rsa.PrivateKey, string) {
	t.Helper()
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate test RSA key: %v", err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		t.Fatalf("marshal test RSA key: %v", err)
	}
	pemStr := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
	return priv, pemStr
}

func newTestCredentialCipher(t *testing.T) *auth.CredentialCipher {
	t.Helper()
	priv, _ := newTestRSAKey(t)
	c, err := auth.NewCredentialCipher(priv)
	if err != nil {
		t.Fatalf("construct test CredentialCipher: %v", err)
	}
	return c
}

func newMockTestHandler(t *testing.T, hnitURL, hynuURL, uscURL string) http.Handler {
	t.Helper()
	codec := auth.NewCodec("integration-test-secret")
	credCipher := newTestCredentialCipher(t)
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
		Codec:            codec,
		CredentialCipher: credCipher,
		LookupSchool:     lookup,
		ListSchools:      config.ListSummaries,
		Registry:         reg,
	})
}

func encryptTestCred(t *testing.T, h http.Handler, school, account, password string) string {
	t.Helper()
	rr := doJSONReq(t, h, http.MethodGet, "/api/v1/auth/public-key", "", nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/auth/public-key failed: %d %s", rr.Code, rr.Body.String())
	}
	var env struct {
		Code string                      `json:"code"`
		Data model.AuthPublicKeyResponse `json:"data"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &env); err != nil {
		t.Fatalf("unmarshal public key failed: %v", err)
	}
	if env.Data.Algorithm != "RSA-OAEP-256" || env.Data.KeyID == "" || env.Data.PublicKey == "" {
		t.Fatalf("unexpected public key response: %+v", env)
	}
	tok, err := auth.EncryptWithPublicKeyPEM(env.Data.PublicKey, env.Data.KeyID, school, account, password)
	if err != nil {
		t.Fatalf("EncryptWithPublicKeyPEM failed: %v", err)
	}
	return tok
}

func doJSONReq(t *testing.T, h http.Handler, method, target, bearer string, body any) *httptest.ResponseRecorder {
	return doJSONReqWithHeaders(t, h, method, target, bearer, body, nil)
}

func doAuthReq(t *testing.T, h http.Handler, method, target, bearer, cred string, body any) *httptest.ResponseRecorder {
	return doJSONReqWithHeaders(t, h, method, target, bearer, body, map[string]string{
		"X-XYKCB-Credential": cred,
	})
}

func doJSONReqWithHeaders(
	t *testing.T,
	h http.Handler,
	method, target, bearer string,
	body any,
	headers map[string]string,
) *httptest.ResponseRecorder {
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
	for k, v := range headers {
		req.Header.Set(k, v)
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
		sem := r.URL.Query().Get("semester")
		if sem == "2025-2026-2" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": "1",
				"data": []map[string]any{{
					"COURSECODE":      "CS203",
					"COURSENAME":      "计算机网络",
					"CREDIT":          3,
					"TOTALHOURS":      48,
					"OPENSEMESTER":    "2025-2026-2",
					"COURSEATTRIBUTE": "必修",
				}},
			})
			return
		}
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

	// Plaintext password payload must be rejected -> 400 BAD_REQUEST
	plainRR := doJSONReq(t, h, http.MethodPost, "/api/v1/auth/login", "", map[string]string{
		"school": "hnit", "account": "20240001", "password": "wrong",
	})
	if plainRR.Code != http.StatusBadRequest || !strings.Contains(plainRR.Body.String(), `"BAD_REQUEST"`) {
		t.Fatalf("expected 400 BAD_REQUEST for plaintext password, got %d (%s)", plainRR.Code, plainRR.Body.String())
	}

	// Credential encrypted under rotated/other key -> 401 CREDENTIAL_KEY_EXPIRED
	otherCred, _ := newTestCredentialCipher(t).Encrypt("hnit", "20240001", "wrong")
	rotatedRR := doJSONReq(t, h, http.MethodPost, "/api/v1/auth/login", "", model.LoginRequest{
		EncryptedCredential: otherCred,
	})
	if rotatedRR.Code != http.StatusUnauthorized || !strings.Contains(rotatedRR.Body.String(), `"CREDENTIAL_KEY_EXPIRED"`) {
		t.Fatalf("expected 401 CREDENTIAL_KEY_EXPIRED, got %d (%s)", rotatedRR.Code, rotatedRR.Body.String())
	}

	// Wrong credentials -> 401 INVALID_CREDENTIALS
	badRR := doJSONReq(t, h, http.MethodPost, "/api/v1/auth/login", "", model.LoginRequest{
		EncryptedCredential: encryptTestCred(t, h, "hnit", "20240001", "wrong"),
	})
	if badRR.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d (%s)", badRR.Code, badRR.Body.String())
	}

	// Valid login -> 200 with sessionToken
	hnitCred := encryptTestCred(t, h, "hnit", "20240001", `pass"123`)
	loginRR := doJSONReq(t, h, http.MethodPost, "/api/v1/auth/login", "", model.LoginRequest{
		EncryptedCredential: hnitCred,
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
	schedRR := doAuthReq(t, h, http.MethodGet, "/api/v1/schedule", tok, hnitCred, nil)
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
	gradesRR := doAuthReq(t, h, http.MethodGet, "/api/v1/grades?mode=best", tok, hnitCred, nil)
	if gradesRR.Code != http.StatusOK || !strings.Contains(gradesRR.Body.String(), `"avgGpa":"3.85"`) || !strings.Contains(gradesRR.Body.String(), `"totalCredits":"120"`) {
		t.Fatalf("unexpected grades response: %d %s", gradesRR.Code, gradesRR.Body.String())
	}
	socialRR := doAuthReq(t, h, http.MethodGet, "/api/v1/social-grades", tok, hnitCred, nil)
	if socialRR.Code != http.StatusOK || !strings.Contains(socialRR.Body.String(), `"overallScore":"510"`) {
		t.Fatalf("unexpected social-grades response: %d %s", socialRR.Code, socialRR.Body.String())
	}
	examsRR := doAuthReq(t, h, http.MethodGet, "/api/v1/exams", tok, hnitCred, nil)
	if examsRR.Code != http.StatusOK || !strings.Contains(examsRR.Body.String(), `"location":"一教102"`) {
		t.Fatalf("unexpected exams response: %d %s", examsRR.Code, examsRR.Body.String())
	}
	planRR := doAuthReq(t, h, http.MethodGet, "/api/v1/training-plan", tok, hnitCred, nil)
	if planRR.Code != http.StatusOK || !strings.Contains(planRR.Body.String(), `"courseName":"数据结构"`) {
		t.Fatalf("unexpected plan response: %d %s", planRR.Code, planRR.Body.String())
	}
	execPlanRR := doAuthReq(t, h, http.MethodGet, "/api/v1/training-plan?source=execution", tok, hnitCred, nil)
	if execPlanRR.Code != http.StatusOK || !strings.Contains(execPlanRR.Body.String(), `"courseName":"操作系统"`) {
		t.Fatalf("unexpected execution plan response: %d %s", execPlanRR.Code, execPlanRR.Body.String())
	}
	execTermRR := doAuthReq(t, h, http.MethodGet, "/api/v1/training-plan?source=execution&termId=2025-2026-2", tok, hnitCred, nil)
	if execTermRR.Code != http.StatusOK || !strings.Contains(execTermRR.Body.String(), `"termId":"2025-2026-2"`) || !strings.Contains(execTermRR.Body.String(), `"courseName":"计算机网络"`) {
		t.Fatalf("unexpected term-scoped execution plan response: %d %s", execTermRR.Code, execTermRR.Body.String())
	}
	progRR := doAuthReq(t, h, http.MethodGet, "/api/v1/teaching-progress", tok, hnitCred, nil)
	if progRR.Code != http.StatusOK || !strings.Contains(progRR.Body.String(), `"isCurrent":true`) {
		t.Fatalf("unexpected teaching-progress response: %d %s", progRR.Code, progRR.Body.String())
	}
	warnRR := doAuthReq(t, h, http.MethodGet, "/api/v1/academic-warnings", tok, hnitCred, nil)
	if warnRR.Code != http.StatusOK || !strings.Contains(warnRR.Body.String(), `"warningName":"预警测试"`) {
		t.Fatalf("unexpected academic-warnings response: %d %s", warnRR.Code, warnRR.Body.String())
	}
	bookRR := doAuthReq(t, h, http.MethodGet, "/api/v1/textbooks", tok, hnitCred, nil)
	if bookRR.Code != http.StatusOK || !strings.Contains(bookRR.Body.String(), `"textbookName":"数据结构教材"`) {
		t.Fatalf("unexpected textbooks response: %d %s", bookRR.Code, bookRR.Body.String())
	}
	metaRR := doAuthReq(t, h, http.MethodGet, "/api/v1/classrooms/meta?campusId=00002", tok, hnitCred, nil)
	if metaRR.Code != http.StatusOK || !strings.Contains(metaRR.Body.String(), `"termId":"2026-2027-1"`) || !strings.Contains(metaRR.Body.String(), `"startDate":"2026-11-26"`) || !strings.Contains(metaRR.Body.String(), `"endDate":"2027-01-17"`) {
		t.Fatalf("unexpected classrooms/meta response: %d %s", metaRR.Code, metaRR.Body.String())
	}
	idleRR := doAuthReq(t, h, http.MethodGet, "/api/v1/classrooms/idle?date=2026-11-26&startNode=1&endNode=2&campusId=00002&buildingId=00003", tok, hnitCred, nil)
	if idleRR.Code != http.StatusOK || !strings.Contains(idleRR.Body.String(), `"name":"2605"`) {
		t.Fatalf("unexpected classrooms/idle response: %d %s", idleRR.Code, idleRR.Body.String())
	}
	// Invalid date or reversed node range must be rejected centrally with 400 BAD_REQUEST on HNIT as well
	badDateRR := doAuthReq(t, h, http.MethodGet, "/api/v1/classrooms/idle?date=2026/11/26&startNode=1&endNode=2", tok, hnitCred, nil)
	if badDateRR.Code != http.StatusBadRequest || !strings.Contains(badDateRR.Body.String(), `"BAD_REQUEST"`) {
		t.Fatalf("expected 400 for malformed date on HNIT, got %d %s", badDateRR.Code, badDateRR.Body.String())
	}
	badNodeRR := doAuthReq(t, h, http.MethodGet, "/api/v1/classrooms/idle?date=2026-11-26&startNode=5&endNode=2", tok, hnitCred, nil)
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
			<tr><td>2</td><td>2025-2026-2</td><td>CS102</td><td>软件设计</td><td>计算机学院</td><td>2</td><td>32</td><td>考试</td><td>专业必修课</td><td>必修</td><td>是</td></tr>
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
	hynuCred := encryptTestCred(t, h, "hynu", "202401", "secret")
	hynuLogin := doJSONReq(t, h, http.MethodPost, "/api/v1/auth/login", "", model.LoginRequest{
		EncryptedCredential: hynuCred,
	})
	if hynuLogin.Code != http.StatusOK {
		t.Fatalf("HYNU login failed: %d %s", hynuLogin.Code, hynuLogin.Body.String())
	}
	var hynuEnv struct{ Data model.LoginResponse }
	_ = json.Unmarshal(hynuLogin.Body.Bytes(), &hynuEnv)
	if hynuEnv.Data.User == nil || hynuEnv.Data.User.Major != "视觉传达设计" || strings.Contains(hynuLogin.Body.String(), `"grade"`) {
		t.Fatalf("unexpected HYNU login user profile: %+v (%s)", hynuEnv.Data.User, hynuLogin.Body.String())
	}
	hynuTok := hynuEnv.Data.SessionToken

	hynuSched := doAuthReq(t, h, http.MethodGet, "/api/v1/schedule", hynuTok, hynuCred, nil)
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
	if len(hynuSchedEnv.Data.Terms) != 1 || hynuSchedEnv.Data.Terms[0].StartDate != "2026-09-07" || hynuSchedEnv.Data.Terms[0].WeekStartDay != 0 || hynuSchedEnv.Data.Terms[0].CurrentWeek != 13 || len(hynuSchedEnv.Data.Terms[0].TimeSlots) != 12 {
		t.Fatalf("unexpected HYNU term metadata: %+v", hynuSchedEnv.Data.Terms)
	}

	// Verify all full HYNU capabilities
	hynuMe := doAuthReq(t, h, http.MethodGet, "/api/v1/me", hynuTok, hynuCred, nil)
	if hynuMe.Code != http.StatusOK || !strings.Contains(hynuMe.Body.String(), `"academy":"美术学院"`) {
		t.Fatalf("unexpected HYNU /me response: %d %s", hynuMe.Code, hynuMe.Body.String())
	}
	hynuTerms := doAuthReq(t, h, http.MethodGet, "/api/v1/terms", hynuTok, hynuCred, nil)
	if hynuTerms.Code != http.StatusOK || !strings.Contains(hynuTerms.Body.String(), `"currentTermId":"2026-2027-1"`) {
		t.Fatalf("unexpected HYNU /terms response: %d %s", hynuTerms.Code, hynuTerms.Body.String())
	}
	hynuGrades := doAuthReq(t, h, http.MethodGet, "/api/v1/grades", hynuTok, hynuCred, nil)
	if hynuGrades.Code != http.StatusOK || !strings.Contains(hynuGrades.Body.String(), `"avgGpa":"2.81"`) || !strings.Contains(hynuGrades.Body.String(), `"totalCredits":"57.5"`) {
		t.Fatalf("unexpected HYNU /grades response: %d %s", hynuGrades.Code, hynuGrades.Body.String())
	}
	hynuSocial := doAuthReq(t, h, http.MethodGet, "/api/v1/social-grades", hynuTok, hynuCred, nil)
	if hynuSocial.Code != http.StatusOK || !strings.Contains(hynuSocial.Body.String(), `"gradeName":"二级甲等"`) || !strings.Contains(hynuSocial.Body.String(), `"examDate":"2026-05-12"`) {
		t.Fatalf("unexpected HYNU /social-grades response: %d %s", hynuSocial.Code, hynuSocial.Body.String())
	}
	hynuExams := doAuthReq(t, h, http.MethodGet, "/api/v1/exams", hynuTok, hynuCred, nil)
	if hynuExams.Code != http.StatusOK || !strings.Contains(hynuExams.Body.String(), `东九章楼201`) {
		t.Fatalf("unexpected HYNU /exams response: %d %s", hynuExams.Code, hynuExams.Body.String())
	}
	hynuPlanG := doAuthReq(t, h, http.MethodGet, "/api/v1/training-plan?source=guidance", hynuTok, hynuCred, nil)
	if hynuPlanG.Code != http.StatusOK || !strings.Contains(hynuPlanG.Body.String(), `"name":"讲课学时"`) || !strings.Contains(hynuPlanG.Body.String(), `"totalHours":"72"`) {
		t.Fatalf("unexpected HYNU guidance plan response: %d %s", hynuPlanG.Code, hynuPlanG.Body.String())
	}
	hynuPlanE := doAuthReq(t, h, http.MethodGet, "/api/v1/training-plan?source=execution", hynuTok, hynuCred, nil)
	if hynuPlanE.Code != http.StatusOK || !strings.Contains(hynuPlanE.Body.String(), `"courseName":"设计基础"`) {
		t.Fatalf("unexpected HYNU execution plan response: %d %s", hynuPlanE.Code, hynuPlanE.Body.String())
	}
	hynuPlanETerm := doAuthReq(t, h, http.MethodGet, "/api/v1/training-plan?source=execution&termId=2025-2026-2", hynuTok, hynuCred, nil)
	if hynuPlanETerm.Code != http.StatusOK || !strings.Contains(hynuPlanETerm.Body.String(), `"termId":"2025-2026-2"`) || !strings.Contains(hynuPlanETerm.Body.String(), `"courseName":"软件设计"`) || strings.Contains(hynuPlanETerm.Body.String(), `"courseName":"设计基础"`) {
		t.Fatalf("unexpected filtered HYNU execution plan response: %d %s", hynuPlanETerm.Code, hynuPlanETerm.Body.String())
	}
	hynuProg := doAuthReq(t, h, http.MethodGet, "/api/v1/teaching-progress", hynuTok, hynuCred, nil)
	if hynuProg.Code != http.StatusOK || !strings.Contains(hynuProg.Body.String(), `"isCurrent":true`) {
		t.Fatalf("unexpected HYNU teaching-progress response: %d %s", hynuProg.Code, hynuProg.Body.String())
	}
	hynuWarn := doAuthReq(t, h, http.MethodGet, "/api/v1/academic-warnings", hynuTok, hynuCred, nil)
	if hynuWarn.Code != http.StatusOK || !strings.Contains(hynuWarn.Body.String(), `"items":[]`) {
		t.Fatalf("unexpected HYNU academic-warnings response: %d %s", hynuWarn.Code, hynuWarn.Body.String())
	}
	hynuBooks := doAuthReq(t, h, http.MethodGet, "/api/v1/textbooks", hynuTok, hynuCred, nil)
	if hynuBooks.Code != http.StatusOK || !strings.Contains(hynuBooks.Body.String(), `"edition":"第3版"`) || !strings.Contains(hynuBooks.Body.String(), `"author":"李四"`) {
		t.Fatalf("unexpected HYNU textbooks response: %d %s", hynuBooks.Code, hynuBooks.Body.String())
	}
	hynuMeta := doAuthReq(t, h, http.MethodGet, "/api/v1/classrooms/meta?campusId=00001", hynuTok, hynuCred, nil)
	if hynuMeta.Code != http.StatusOK || !strings.Contains(hynuMeta.Body.String(), `"name":"东校区九章楼"`) {
		t.Fatalf("unexpected HYNU classrooms/meta response: %d %s", hynuMeta.Code, hynuMeta.Body.String())
	}
	hynuIdle := doAuthReq(t, h, http.MethodGet, "/api/v1/classrooms/idle?date=2026-09-07&startNode=1&endNode=2&buildingId=00028", hynuTok, hynuCred, nil)
	if hynuIdle.Code != http.StatusOK || !strings.Contains(hynuIdle.Body.String(), `"name":"九章楼101"`) {
		t.Fatalf("unexpected HYNU classrooms/idle response: %d %s", hynuIdle.Code, hynuIdle.Body.String())
	}

	// 2. Test USC interactive captcha: missing captcha -> 428 CAPTCHA_REQUIRED
	uscCred := encryptTestCred(t, h, "usc", "202402", "uscpass")
	uscMissingCap := doJSONReq(t, h, http.MethodPost, "/api/v1/auth/login", "", model.LoginRequest{
		EncryptedCredential: uscCred,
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
		EncryptedCredential: uscCred,
		Captcha:             &model.CaptchaInput{Token: capPrompt.Data.ChallengeToken, Code: "0000"},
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
		EncryptedCredential: encryptTestCred(t, h, "usc", "locked", "any"),
		Captcha:             &model.CaptchaInput{Token: capPrompt.Data.ChallengeToken, Code: "7391"},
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
		EncryptedCredential: uscCred,
		Captcha:             &model.CaptchaInput{Token: capPrompt.Data.ChallengeToken, Code: "7391"},
	})
	if uscLogin.Code != http.StatusOK {
		t.Fatalf("USC login failed: %d %s", uscLogin.Code, uscLogin.Body.String())
	}
	var uscEnv struct{ Data model.LoginResponse }
	_ = json.Unmarshal(uscLogin.Body.Bytes(), &uscEnv)
	if uscEnv.Data.User == nil || uscEnv.Data.User.Major != "软件工程" || strings.Contains(uscLogin.Body.String(), `"grade"`) {
		t.Fatalf("unexpected USC login user profile: %+v (%s)", uscEnv.Data.User, uscLogin.Body.String())
	}
	uscTok := uscEnv.Data.SessionToken

	// USC protected endpoint with missing/expired token + valid X-XYKCB-Credential -> proactive 428 CAPTCHA_REQUIRED
	uscNeedCapRR := doAuthReq(t, h, http.MethodGet, "/api/v1/me", "invalid.bearer.token", uscCred, nil)
	if uscNeedCapRR.Code != http.StatusPreconditionRequired || !strings.Contains(uscNeedCapRR.Body.String(), `"CAPTCHA_REQUIRED"`) {
		t.Fatalf("expected proactive 428 CAPTCHA_REQUIRED for USC expired session, got %d %s", uscNeedCapRR.Code, uscNeedCapRR.Body.String())
	}
	var uscNeedCapEnv struct {
		Code string                 `json:"code"`
		Data model.CaptchaChallenge `json:"data"`
	}
	_ = json.Unmarshal(uscNeedCapRR.Body.Bytes(), &uscNeedCapEnv)
	if uscNeedCapEnv.Data.ChallengeToken == "" || !strings.HasPrefix(uscNeedCapEnv.Data.ImageDataURL, "data:image/png;base64,") {
		t.Fatalf("expected embedded CaptchaChallenge on 428, got %+v", uscNeedCapEnv)
	}

	uscSched := doAuthReq(t, h, http.MethodGet, "/api/v1/schedule", uscTok, uscCred, nil)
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
	if len(uscSchedEnv.Data.Terms) != 1 || uscSchedEnv.Data.Terms[0].StartDate != "2026-09-06" || uscSchedEnv.Data.Terms[0].CurrentWeek != 12 || uscSchedEnv.Data.Terms[0].WeekStartDay != 7 {
		t.Fatalf("expected USC startDate 2026-09-06, currentWeek 12 and weekStartDay 7 from main_index_loadkb.jsp fallback, got %+v", uscSchedEnv.Data.Terms)
	}

	// Verify all full USC capabilities
	uscMe := doAuthReq(t, h, http.MethodGet, "/api/v1/me", uscTok, uscCred, nil)
	if uscMe.Code != http.StatusOK || !strings.Contains(uscMe.Body.String(), `"major":"软件工程"`) {
		t.Fatalf("unexpected USC /me response: %d %s", uscMe.Code, uscMe.Body.String())
	}
	uscTerms := doAuthReq(t, h, http.MethodGet, "/api/v1/terms", uscTok, uscCred, nil)
	if uscTerms.Code != http.StatusOK || !strings.Contains(uscTerms.Body.String(), `"currentTermId":"2026-2027-1"`) {
		t.Fatalf("unexpected USC /terms response: %d %s", uscTerms.Code, uscTerms.Body.String())
	}
	uscGradesAll := doAuthReq(t, h, http.MethodGet, "/api/v1/grades?mode=all", uscTok, uscCred, nil)
	var uscGradesAllEnv struct{ Data model.GradesResponse }
	_ = json.Unmarshal(uscGradesAll.Body.Bytes(), &uscGradesAllEnv)
	if uscGradesAll.Code != http.StatusOK || len(uscGradesAllEnv.Data.Items) != 2 || uscGradesAllEnv.Data.AvgGPA != "3.75" || uscGradesAllEnv.Data.AvgScore != "87.2" {
		t.Fatalf("unexpected USC /grades?mode=all response: %d %s", uscGradesAll.Code, uscGradesAll.Body.String())
	}
	uscGradesBest := doAuthReq(t, h, http.MethodGet, "/api/v1/grades?mode=best", uscTok, uscCred, nil)
	var uscGradesBestEnv struct{ Data model.GradesResponse }
	_ = json.Unmarshal(uscGradesBest.Body.Bytes(), &uscGradesBestEnv)
	if uscGradesBest.Code != http.StatusOK || len(uscGradesBestEnv.Data.Items) != 1 {
		t.Fatalf("unexpected USC /grades?mode=best response: %d %s", uscGradesBest.Code, uscGradesBest.Body.String())
	}
	uscSocial := doAuthReq(t, h, http.MethodGet, "/api/v1/social-grades", uscTok, uscCred, nil)
	if uscSocial.Code != http.StatusOK || !strings.Contains(uscSocial.Body.String(), `"overallScore":"525"`) {
		t.Fatalf("unexpected USC /social-grades response: %d %s", uscSocial.Code, uscSocial.Body.String())
	}
	uscExams := doAuthReq(t, h, http.MethodGet, "/api/v1/exams", uscTok, uscCred, nil)
	if uscExams.Code != http.StatusOK || !strings.Contains(uscExams.Body.String(), `崇德楼203`) {
		t.Fatalf("unexpected USC /exams response: %d %s", uscExams.Code, uscExams.Body.String())
	}
	uscPlanGuidance := doAuthReq(t, h, http.MethodGet, "/api/v1/training-plan?source=guidance", uscTok, uscCred, nil)
	if uscPlanGuidance.Code != http.StatusOK || !strings.Contains(uscPlanGuidance.Body.String(), `"courseName":"数据结构"`) || !strings.Contains(uscPlanGuidance.Body.String(), `"name":"理论课时"`) {
		t.Fatalf("unexpected USC guidance training-plan response: %d %s", uscPlanGuidance.Code, uscPlanGuidance.Body.String())
	}
	uscPlanExec := doAuthReq(t, h, http.MethodGet, "/api/v1/training-plan?source=execution", uscTok, uscCred, nil)
	if uscPlanExec.Code != http.StatusOK || !strings.Contains(uscPlanExec.Body.String(), `"courseName":"操作系统"`) {
		t.Fatalf("unexpected USC execution training-plan response: %d %s", uscPlanExec.Code, uscPlanExec.Body.String())
	}
	uscProg := doAuthReq(t, h, http.MethodGet, "/api/v1/teaching-progress", uscTok, uscCred, nil)
	if uscProg.Code != http.StatusOK || !strings.Contains(uscProg.Body.String(), `"progressName":"军训"`) || !strings.Contains(uscProg.Body.String(), `"isCurrent":true`) {
		t.Fatalf("unexpected USC teaching-progress response: %d %s", uscProg.Code, uscProg.Body.String())
	}
	uscWarn := doAuthReq(t, h, http.MethodGet, "/api/v1/academic-warnings", uscTok, uscCred, nil)
	if uscWarn.Code != http.StatusOK || !strings.Contains(uscWarn.Body.String(), `"warningName":"学分提示"`) {
		t.Fatalf("unexpected USC academic-warnings response: %d %s", uscWarn.Code, uscWarn.Body.String())
	}
	uscBooks := doAuthReq(t, h, http.MethodGet, "/api/v1/textbooks", uscTok, uscCred, nil)
	if uscBooks.Code != http.StatusOK || !strings.Contains(uscBooks.Body.String(), `"author":"张三"`) || !strings.Contains(uscBooks.Body.String(), `"edition":"第6版"`) {
		t.Fatalf("unexpected USC textbooks response: %d %s", uscBooks.Code, uscBooks.Body.String())
	}
	uscMeta := doAuthReq(t, h, http.MethodGet, "/api/v1/classrooms/meta?campusId=2", uscTok, uscCred, nil)
	if uscMeta.Code != http.StatusOK || !strings.Contains(uscMeta.Body.String(), `"name":"雨母楼"`) || !strings.Contains(uscMeta.Body.String(), `"startDate":"2026-09-06"`) || !strings.Contains(uscMeta.Body.String(), `"endDate":"2027-01-16"`) || !strings.Contains(uscMeta.Body.String(), `"weekStartDay":7`) {
		t.Fatalf("unexpected USC classrooms/meta response: %d %s", uscMeta.Code, uscMeta.Body.String())
	}
	uscIdle := doAuthReq(t, h, http.MethodGet, "/api/v1/classrooms/idle?date=2026-09-07&startNode=1&endNode=2&campusId=2&buildingId=16", uscTok, uscCred, nil)
	var uscIdleEnv struct{ Data model.IdleClassroomsResponse }
	_ = json.Unmarshal(uscIdle.Body.Bytes(), &uscIdleEnv)
	if uscIdle.Code != http.StatusOK || len(uscIdleEnv.Data.Items) != 1 || uscIdleEnv.Data.Items[0].Name != "雨母101" {
		t.Fatalf("unexpected USC classrooms/idle response: %d %s", uscIdle.Code, uscIdle.Body.String())
	}
}

func TestAutoReloginOnSessionExpiry(t *testing.T) {
	var loginCalls atomic.Int64
	var meCalls atomic.Int64
	var slowLogin atomic.Bool

	mux := http.NewServeMux()
	mux.HandleFunc("/njwhd/login", func(w http.ResponseWriter, r *http.Request) {
		if slowLogin.Load() {
			time.Sleep(35 * time.Millisecond)
		}
		n := loginCalls.Add(1)
		userNo := r.URL.Query().Get("userNo")
		pwd := decryptHNitPassword(t, r.URL.Query().Get("pwd"))
		if userNo == "20240001" && pwd == "secret123" {
			tok := "hnit-tok-initial"
			if n > 1 {
				tok = "hnit-tok-refreshed"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": "1",
				"data": map[string]any{"token": tok, "userType": "2"},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"code": "0", "Msg": "密码错误"})
	})
	mux.HandleFunc("/njwhd/student/my", func(w http.ResponseWriter, r *http.Request) {
		meCalls.Add(1)
		if r.Header.Get("token") != "hnit-tok-refreshed" {
			// Simulate upstream token invalidated early
			_ = json.NewEncoder(w).Encode(map[string]any{"code": "0", "Msg": "token失效"})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": "1",
			"data": []map[string]any{{
				"school":    "湖南工学院",
				"name":      "李明",
				"studentID": "20240001",
			}},
		})
	})
	mux.HandleFunc("/njwhd/getXnxqList", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("token") != "hnit-tok-refreshed" {
			// Reproduce live HNIT invalid-token payload with string "data": ""
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": "0",
				"Msg":  "未授权访问：/getXnxqList",
				"data": "",
			})
			return
		}
		_ = json.NewEncoder(w).Encode([]map[string]any{
			{"xnxq01id": "2026-2027-1", "xqmc": "2026-2027-1"},
		})
	})
	mux.HandleFunc("/njwhd/currentTerm", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("token") != "hnit-tok-refreshed" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": "0",
				"Msg":  "未授权访问：/currentTerm",
				"data": "",
			})
			return
		}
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
			"data":      []map[string]any{{"week": "1"}},
		})
	})
	mux.HandleFunc("/njwhd/student/curriculum", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("token") != "hnit-tok-refreshed" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": "0",
				"Msg":  "未授权访问：/student/curriculum",
				"data": "",
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code":       "1",
			"jcdatalist": []map[string]any{{"DJMC": "第01节", "XJMC": "08:30\n09:15"}},
			"nkbList":    []any{},
			"wkList":     []any{},
		})
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	var timeMu sync.Mutex
	now := time.Unix(1700000000, 0)
	codec := auth.NewCodecWithClock("auto-relogin-secret", func() time.Time {
		timeMu.Lock()
		defer timeMu.Unlock()
		return now
	})
	credCipher := newTestCredentialCipher(t)
	reg := providers.NewRegistry(map[config.DriverType]providers.Provider{
		config.DriverQZNJWHD: qznjwhd.New(codec),
		config.DriverQZJXSXD: qzjsxsd.New(codec),
	})
	lookup := func(id string) (config.SchoolSpec, bool) {
		spec, ok := config.Lookup(id)
		if !ok {
			return spec, false
		}
		if spec.ID == "hnit" {
			spec.BaseURL = srv.URL + "/njwhd"
		}
		return spec, true
	}
	h := api.NewHandler(api.Dependencies{
		Codec:            codec,
		CredentialCipher: credCipher,
		LookupSchool:     lookup,
		ListSchools:      config.ListSummaries,
		Registry:         reg,
	})

	encCred := encryptTestCred(t, h, "hnit", "20240001", "secret123")
	loginRR := doJSONReq(t, h, http.MethodPost, "/api/v1/auth/login", "", model.LoginRequest{
		EncryptedCredential: encCred,
	})
	if loginRR.Code != http.StatusOK {
		t.Fatalf("login failed: %d %s", loginRR.Code, loginRR.Body.String())
	}
	var loginEnv struct {
		Data model.LoginResponse `json:"data"`
	}
	_ = json.Unmarshal(loginRR.Body.Bytes(), &loginEnv)
	oldTok := loginEnv.Data.SessionToken

	// 1. Valid Bearer token WITHOUT X-XYKCB-Credential -> 401 UNAUTHORIZED (legacy Bearer-only rejected)
	noCredRR := doJSONReq(t, h, http.MethodGet, "/api/v1/me", oldTok, nil)
	if noCredRR.Code != http.StatusUnauthorized || !strings.Contains(noCredRR.Body.String(), `"UNAUTHORIZED"`) {
		t.Fatalf("expected 401 UNAUTHORIZED without credential header, got %d %s", noCredRR.Code, noCredRR.Body.String())
	}

	// 2. Valid Bearer token WITH rotated/other-key X-XYKCB-Credential -> immediate 401 CREDENTIAL_KEY_EXPIRED without calling upstream
	otherCred, _ := newTestCredentialCipher(t).Encrypt("hnit", "20240001", "secret123")
	meBeforeBadCred := meCalls.Load()
	badCredRR := doAuthReq(t, h, http.MethodGet, "/api/v1/me", oldTok, otherCred, nil)
	if badCredRR.Code != http.StatusUnauthorized || !strings.Contains(badCredRR.Body.String(), `"CREDENTIAL_KEY_EXPIRED"`) {
		t.Fatalf("expected 401 CREDENTIAL_KEY_EXPIRED, got %d %s", badCredRR.Code, badCredRR.Body.String())
	}
	if meCalls.Load() != meBeforeBadCred {
		t.Fatalf("expected rotated-key credential check to short-circuit before upstream (meCalls %d -> %d)", meBeforeBadCred, meCalls.Load())
	}

	// 3. With valid X-XYKCB-Credential -> auto-relogins, retries once, returns 200 + refreshed session headers
	reloginRR := doAuthReq(t, h, http.MethodGet, "/api/v1/me", oldTok, encCred, nil)
	if reloginRR.Code != http.StatusOK || !strings.Contains(reloginRR.Body.String(), `"name":"李明"`) {
		t.Fatalf("expected 200 OK after auto-relogin, got %d %s", reloginRR.Code, reloginRR.Body.String())
	}
	newTok := reloginRR.Header().Get("X-XYKCB-Session-Token")
	newExp := reloginRR.Header().Get("X-XYKCB-Session-Expires-At")
	if newTok == "" || newTok == oldTok || newExp == "" {
		t.Fatalf("expected fresh session headers, got token=%q exp=%q", newTok, newExp)
	}

	// 4. Subsequent request with the refreshed token + X-XYKCB-Credential succeeds directly without calling login again
	loginsBefore := loginCalls.Load()
	followRR := doAuthReq(t, h, http.MethodGet, "/api/v1/me", newTok, encCred, nil)
	if followRR.Code != http.StatusOK || loginCalls.Load() != loginsBefore {
		t.Fatalf("expected subsequent request to reuse refreshed token (logins %d -> %d): %d %s", loginsBefore, loginCalls.Load(), followRR.Code, followRR.Body.String())
	}

	// 5. Advance clock past SessionTTL -> authentic TTL-expired sessionToken + X-XYKCB-Credential auto-relogins
	timeMu.Lock()
	now = now.Add(auth.SessionTTL + time.Minute)
	timeMu.Unlock()
	ttlExpiredNoCred := doJSONReq(t, h, http.MethodGet, "/api/v1/me", newTok, nil)
	if ttlExpiredNoCred.Code != http.StatusUnauthorized || !strings.Contains(ttlExpiredNoCred.Body.String(), `"UNAUTHORIZED"`) {
		t.Fatalf("expected 401 UNAUTHORIZED for TTL-expired token without cred, got %d %s", ttlExpiredNoCred.Code, ttlExpiredNoCred.Body.String())
	}
	ttlReloginRR := doAuthReq(t, h, http.MethodGet, "/api/v1/me", newTok, encCred, nil)
	if ttlReloginRR.Code != http.StatusOK || ttlReloginRR.Header().Get("X-XYKCB-Session-Token") == "" {
		t.Fatalf("expected 200 OK + fresh session headers on TTL-expired token auto-relogin, got %d %s", ttlReloginRR.Code, ttlReloginRR.Body.String())
	}

	// 5b. HNIT "data":"" + "未授权访问：/getXnxqList" on /api/v1/schedule auto-relogins cleanly and skips profile fetch
	meBeforeSched := meCalls.Load()
	schedRR := doAuthReq(t, h, http.MethodGet, "/api/v1/schedule?scope=all", oldTok, encCred, nil)
	if schedRR.Code != http.StatusOK || schedRR.Header().Get("X-XYKCB-Session-Token") == "" {
		t.Fatalf("expected 200 OK + fresh session headers when HNIT returns 未授权访问 + data:\"\", got %d %s", schedRR.Code, schedRR.Body.String())
	}
	if meCalls.Load() != meBeforeSched {
		t.Fatalf("expected schedule auto-relogin to skip profile fetch (meCalls %d -> %d)", meBeforeSched, meCalls.Load())
	}

	// 5c. /api/v1/me with NO Authorization header + valid X-XYKCB-Credential logs in first and returns 200 OK
	noAuthRR := doAuthReq(t, h, http.MethodGet, "/api/v1/me", "", encCred, nil)
	if noAuthRR.Code != http.StatusOK || !strings.Contains(noAuthRR.Body.String(), `"name":"李明"`) || noAuthRR.Header().Get("X-XYKCB-Session-Token") == "" {
		t.Fatalf("expected 200 OK + fresh session headers when Authorization omitted with valid credential, got %d %s", noAuthRR.Code, noAuthRR.Body.String())
	}

	// 5d. /api/v1/me with garbage Bearer token + valid X-XYKCB-Credential logs in first and returns 200 OK
	garbageAuthRR := doAuthReq(t, h, http.MethodGet, "/api/v1/me", "garbage.invalid.token", encCred, nil)
	if garbageAuthRR.Code != http.StatusOK || !strings.Contains(garbageAuthRR.Body.String(), `"name":"李明"`) || garbageAuthRR.Header().Get("X-XYKCB-Session-Token") == "" {
		t.Fatalf("expected 200 OK + fresh session headers when garbage Bearer replaced by credential, got %d %s", garbageAuthRR.Code, garbageAuthRR.Body.String())
	}

	// 5e. Concurrent auto-relogin requests deduplicate into a single upstream login call
	slowLogin.Store(true)
	loginsBeforeConcurrent := loginCalls.Load()
	const concN = 3
	results := make([]*httptest.ResponseRecorder, concN)
	var wg sync.WaitGroup
	wg.Add(concN)
	for i := 0; i < concN; i++ {
		idx := i
		go func() {
			defer wg.Done()
			results[idx] = doAuthReq(t, h, http.MethodGet, "/api/v1/me", oldTok, encCred, nil)
		}()
	}
	wg.Wait()
	slowLogin.Store(false)

	if gotDelta := loginCalls.Load() - loginsBeforeConcurrent; gotDelta != 1 {
		t.Fatalf("expected single-flight relogin to execute 1 upstream login across %d concurrent requests, got %d", concN, gotDelta)
	}
	firstConcTok := results[0].Header().Get("X-XYKCB-Session-Token")
	for i, rr := range results {
		if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `"name":"李明"`) {
			t.Fatalf("concurrent request %d failed: %d %s", i, rr.Code, rr.Body.String())
		}
		if tok := rr.Header().Get("X-XYKCB-Session-Token"); tok == "" || tok != firstConcTok {
			t.Fatalf("expected identical refreshed token %q across concurrent callers, got %q on %d", firstConcTok, tok, i)
		}
	}

	// 6. CORS preflight exposes & allows new headers
	optRR := doJSONReq(t, h, http.MethodOptions, "/api/v1/me", "", nil)
	if optRR.Code != http.StatusNoContent {
		t.Fatalf("expected 204 on OPTIONS, got %d", optRR.Code)
	}
	allowHeaders := optRR.Header().Get("Access-Control-Allow-Headers")
	exposeHeaders := optRR.Header().Get("Access-Control-Expose-Headers")
	if !strings.Contains(allowHeaders, "X-XYKCB-Credential") ||
		!strings.Contains(exposeHeaders, "X-XYKCB-Session-Token") ||
		!strings.Contains(exposeHeaders, "X-XYKCB-Session-Expires-At") {
		t.Fatalf("unexpected CORS headers: allow=%q expose=%q", allowHeaders, exposeHeaders)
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
	var schoolsEnv struct{ Data model.SchoolsResponse }
	_ = json.Unmarshal(schoolsRR.Body.Bytes(), &schoolsEnv)
	for _, s := range schoolsEnv.Data.Schools {
		if s.ID == "usc" && s.WeekStartDay != 7 {
			t.Fatalf("expected usc weekStartDay 7 in /api/v1/schools, got %+v", s)
		}
		if (s.ID == "hnit" || s.ID == "hynu") && s.WeekStartDay != 0 {
			t.Fatalf("expected %s weekStartDay omitted (0) in /api/v1/schools, got %+v", s.ID, s)
		}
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

	// Root "/" is not a health endpoint: HTML redirects to /404.html, non-HTML returns 404 NOT_FOUND.
	rootHTMLReq := httptest.NewRequest(http.MethodGet, "/", nil)
	rootHTMLReq.Header.Set("Accept", "text/html,application/xhtml+xml")
	rootHTMLRR := httptest.NewRecorder()
	h.ServeHTTP(rootHTMLRR, rootHTMLReq)
	if rootHTMLRR.Code != http.StatusFound || rootHTMLRR.Header().Get("Location") != "/404.html" {
		t.Fatalf("expected GET / with Accept:text/html to return 302 /404.html, got %d %s", rootHTMLRR.Code, rootHTMLRR.Header().Get("Location"))
	}
	rootJSONRR := doJSONReq(t, h, http.MethodGet, "/", "", nil)
	if rootJSONRR.Code != http.StatusNotFound || !strings.Contains(rootJSONRR.Body.String(), `"NOT_FOUND"`) {
		t.Fatalf("expected GET / JSON request to return 404 NOT_FOUND, got %d %s", rootJSONRR.Code, rootJSONRR.Body.String())
	}
	v1HealthRR := doJSONReq(t, h, http.MethodGet, "/api/v1/health", "", nil)
	if v1HealthRR.Code != http.StatusOK || !strings.Contains(v1HealthRR.Body.String(), `"healthy"`) {
		t.Fatalf("expected /api/v1/health 200 healthy, got %d %s", v1HealthRR.Code, v1HealthRR.Body.String())
	}

	// Root chi framework router entrypoint and ServeFixedRoute
	_, testPrivPEM := newTestRSAKey(t)
	t.Setenv("XYKCB_SESSION_SECRET", "router-test-session-secret-32bytes!!")
	t.Setenv("XYKCB_CREDENTIAL_PRIVATE_KEY", testPrivPEM)
	appRouter := newAppRouter()
	rootReq := httptest.NewRequest(http.MethodGet, "/health", nil)
	rootRR := httptest.NewRecorder()
	appRouter.ServeHTTP(rootRR, rootReq)
	if rootRR.Code != http.StatusOK || !strings.Contains(rootRR.Body.String(), `"healthy"`) {
		t.Fatalf("unexpected appRouter /health response: %d %s", rootRR.Code, rootRR.Body.String())
	}

	pubKeyReq := httptest.NewRequest(http.MethodGet, "/api/v1/auth/public-key", nil)
	pubKeyRR := httptest.NewRecorder()
	appRouter.ServeHTTP(pubKeyRR, pubKeyReq)
	if pubKeyRR.Code != http.StatusOK || !strings.Contains(pubKeyRR.Body.String(), `"publicKey"`) {
		t.Fatalf("unexpected appRouter /api/v1/auth/public-key response: %d %s", pubKeyRR.Code, pubKeyRR.Body.String())
	}

	optReq := httptest.NewRequest(http.MethodOptions, "/api/v1/auth/login", nil)
	optRR := httptest.NewRecorder()
	appRouter.ServeHTTP(optRR, optReq)
	if optRR.Code != http.StatusNoContent {
		t.Fatalf("unexpected appRouter OPTIONS /api/v1/auth/login response: %d", optRR.Code)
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

	// Missing X-XYKCB-Credential on protected route (even with Bearer token) -> 401 UNAUTHORIZED
	missingCredRR := doJSONReq(t, h, http.MethodGet, "/api/v1/me", "some.bearer.token", nil)
	if missingCredRR.Code != http.StatusUnauthorized || !strings.Contains(missingCredRR.Body.String(), `"UNAUTHORIZED"`) {
		t.Fatalf("expected 401 UNAUTHORIZED without X-XYKCB-Credential, got %d %s", missingCredRR.Code, missingCredRR.Body.String())
	}

	// Empty encryptedCredential in login -> 400 BAD_REQUEST
	emptyLoginRR := doJSONReq(t, h, http.MethodPost, "/api/v1/auth/login", "", model.LoginRequest{})
	if emptyLoginRR.Code != http.StatusBadRequest || !strings.Contains(emptyLoginRR.Body.String(), `"BAD_REQUEST"`) {
		t.Fatalf("expected 400 BAD_REQUEST for empty login encryptedCredential, got %d %s", emptyLoginRR.Code, emptyLoginRR.Body.String())
	}
}

func TestEdgeOneStaticCachingAndETag(t *testing.T) {
	h := newMockTestHandler(t, "", "", "")

	// 1. /api/v1/schools -> public CDN Cache-Control + ETag + 304 Not Modified
	schoolsRR := doJSONReq(t, h, http.MethodGet, "/api/v1/schools", "", nil)
	if schoolsRR.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/schools failed: %d", schoolsRR.Code)
	}
	if cc := schoolsRR.Header().Get("Cache-Control"); !strings.Contains(cc, "s-maxage=86400") || !strings.Contains(cc, "public") {
		t.Fatalf("unexpected /api/v1/schools Cache-Control: %q", cc)
	}
	schoolsETag := schoolsRR.Header().Get("ETag")
	if schoolsETag == "" {
		t.Fatal("expected non-empty ETag on /api/v1/schools")
	}
	schools304 := doJSONReqWithHeaders(t, h, http.MethodGet, "/api/v1/schools", "", nil, map[string]string{
		"If-None-Match": schoolsETag,
	})
	if schools304.Code != http.StatusNotModified || schools304.Body.Len() != 0 {
		t.Fatalf("expected 304 with empty body on matching ETag, got %d len=%d", schools304.Code, schools304.Body.Len())
	}

	// 2. /api/v1/auth/public-key -> 60s CDN cache + 304 on ETag + no-store on ?refresh=1
	pkRR := doJSONReq(t, h, http.MethodGet, "/api/v1/auth/public-key", "", nil)
	if pkRR.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/auth/public-key failed: %d", pkRR.Code)
	}
	if cc := pkRR.Header().Get("Cache-Control"); cc != "public, max-age=60, s-maxage=60" {
		t.Fatalf("unexpected public-key Cache-Control: %q", cc)
	}
	pkETag := pkRR.Header().Get("ETag")
	if pkETag == "" {
		t.Fatal("expected non-empty ETag on /api/v1/auth/public-key")
	}
	pk304 := doJSONReqWithHeaders(t, h, http.MethodGet, "/api/v1/auth/public-key", "", nil, map[string]string{
		"If-None-Match": pkETag,
	})
	if pk304.Code != http.StatusNotModified || pk304.Body.Len() != 0 {
		t.Fatalf("expected 304 for public-key If-None-Match, got %d len=%d", pk304.Code, pk304.Body.Len())
	}
	pkRefreshRR := doJSONReq(t, h, http.MethodGet, "/api/v1/auth/public-key?refresh=1", "", nil)
	if pkRefreshRR.Code != http.StatusOK || pkRefreshRR.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("expected no-store on /api/v1/auth/public-key?refresh=1, got %d cc=%q", pkRefreshRR.Code, pkRefreshRR.Header().Get("Cache-Control"))
	}
}

func TestHNITUpstreamCallReduction(t *testing.T) {
	var (
		xnxqCalls         atomic.Int64
		currentTermCalls  atomic.Int64
		sjkbmsCalls       atomic.Int64
		twCalls           atomic.Int64
		wk2Calls          atomic.Int64
		histWk2Calls      atomic.Int64
		histAllCalls      atomic.Int64
		newTermRolledOut  atomic.Bool
	)

	mux := http.NewServeMux()
	mux.HandleFunc("/njwhd/login", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": "1",
			"data": map[string]any{"token": "hnit-opt-tok", "userType": "2"},
		})
	})
	mux.HandleFunc("/njwhd/student/my", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": "1",
			"data": []map[string]any{{"school": "湖南工学院", "name": "张同学", "studentID": "20240001"}},
		})
	})
	mux.HandleFunc("/njwhd/getXnxqList", func(w http.ResponseWriter, r *http.Request) {
		xnxqCalls.Add(1)
		list := []map[string]any{
			{"xnxq01id": "2026-2027-1", "xqmc": "2026-2027-1"},
			{"xnxq01id": "2025-2026-2", "xqmc": "2025-2026-2"},
		}
		if newTermRolledOut.Load() {
			list = append([]map[string]any{{"xnxq01id": "2026-2027-2", "xqmc": "2026-2027-2"}}, list...)
		}
		_ = json.NewEncoder(w).Encode(list)
	})
	mux.HandleFunc("/njwhd/currentTerm", func(w http.ResponseWriter, r *http.Request) {
		currentTermCalls.Add(1)
		cur := "2026-2027-1"
		if newTermRolledOut.Load() {
			cur = "2026-2027-2"
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": "1",
			"data": []map[string]any{{"semesterId": cur}},
		})
	})
	mux.HandleFunc("/njwhd/Get_sjkbms", func(w http.ResponseWriter, r *http.Request) {
		sjkbmsCalls.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 1,
			"data": []map[string]any{{"kbjcmsid": "MODE1", "mrms": "1"}},
		})
	})
	mux.HandleFunc("/njwhd/teachingWeek", func(w http.ResponseWriter, r *http.Request) {
		twCalls.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code":      "1",
			"isNowWeek": "1",
			"nowWeek":   "13",
			"data":      []map[string]any{{"week": "2"}, {"week": "19"}},
		})
	})
	mux.HandleFunc("/njwhd/student/curriculum", func(w http.ResponseWriter, r *http.Request) {
		term := r.URL.Query().Get("xnxq01id")
		wk := r.URL.Query().Get("week")
		if term == "2025-2026-2" {
			if wk == "2" {
				histWk2Calls.Add(1)
			}
			histAllCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"code": "1", "data": []any{}, "nkbList": []any{}})
			return
		}
		if wk == "2" {
			wk2Calls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code":    "1",
				"nowWeek": "2",
				"data": []map[string]any{{
					"week": 13,
					"date": []map[string]any{{"xqid": 1, "xqmc": "一", "mxrq": "2026-09-14"}},
					"item": []any{},
				}},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": "1",
			"data": []map[string]any{{
				"item": []map[string]any{{
					"kch": "CS101", "courseName": "高等数学", "teacherName": "王老师",
					"location": "一教", "classTime": "10102", "classWeek": "1-8",
				}},
			}},
		})
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	h := newMockTestHandler(t, srv.URL+"/njwhd", "", "")
	cred := encryptTestCred(t, h, "hnit", "20240001", "pw")
	loginRR := doJSONReq(t, h, http.MethodPost, "/api/v1/auth/login", "", model.LoginRequest{EncryptedCredential: cred})
	if loginRR.Code != http.StatusOK {
		t.Fatalf("login failed: %d %s", loginRR.Code, loginRR.Body.String())
	}
	var loginEnv struct{ Data model.LoginResponse }
	_ = json.Unmarshal(loginRR.Body.Bytes(), &loginEnv)
	tok := loginEnv.Data.SessionToken

	// 1st GET /api/v1/schedule?scope=all -> populates metadata caches & skips empty historical week=2/teachingWeek
	rr1 := doAuthReq(t, h, http.MethodGet, "/api/v1/schedule?scope=all", tok, cred, nil)
	if rr1.Code != http.StatusOK {
		t.Fatalf("1st schedule failed: %d %s", rr1.Code, rr1.Body.String())
	}
	var sched1 struct{ Data model.ScheduleResponse }
	_ = json.Unmarshal(rr1.Body.Bytes(), &sched1)
	if len(sched1.Data.Terms) != 1 || sched1.Data.Terms[0].StartDate != "2026-09-07" || len(sched1.Data.Courses) != 1 {
		t.Fatalf("expected 1 non-empty term with startDate 2026-09-07, got %+v", sched1.Data)
	}
	if twCalls.Load() != 1 || histWk2Calls.Load() != 0 {
		t.Fatalf("expected twCalls=1 and histWk2Calls=0 on 1st call, got tw=%d histWk2=%d", twCalls.Load(), histWk2Calls.Load())
	}

	curBefore := currentTermCalls.Load()
	sjkBefore := sjkbmsCalls.Load()
	twBefore := twCalls.Load()
	wk2Before := wk2Calls.Load()
	xnxqBefore := xnxqCalls.Load()

	// 2nd GET /api/v1/schedule?scope=all -> 0 repeat metadata/startDate calls; /getXnxqList still verifies auth
	rr2 := doAuthReq(t, h, http.MethodGet, "/api/v1/schedule?scope=all", tok, cred, nil)
	if rr2.Code != http.StatusOK {
		t.Fatalf("2nd schedule failed: %d %s", rr2.Code, rr2.Body.String())
	}
	if currentTermCalls.Load() != curBefore || sjkbmsCalls.Load() != sjkBefore || twCalls.Load() != twBefore || wk2Calls.Load() != wk2Before {
		t.Fatalf("expected 0 repeat calls for cached HNIT metadata, got deltas cur=%d sjkbms=%d tw=%d wk2=%d",
			currentTermCalls.Load()-curBefore, sjkbmsCalls.Load()-sjkBefore, twCalls.Load()-twBefore, wk2Calls.Load()-wk2Before)
	}
	if xnxqCalls.Load() != xnxqBefore+1 {
		t.Fatalf("expected live /getXnxqList check on 2nd call, got delta=%d", xnxqCalls.Load()-xnxqBefore)
	}

	// 3. Newer term appears in /getXnxqList -> auto-invalidates curTerm cache and re-fetches /currentTerm
	newTermRolledOut.Store(true)
	curBeforeRoll := currentTermCalls.Load()
	termsRR := doAuthReq(t, h, http.MethodGet, "/api/v1/terms", tok, cred, nil)
	if termsRR.Code != http.StatusOK || !strings.Contains(termsRR.Body.String(), `"currentTermId":"2026-2027-2"`) {
		t.Fatalf("expected auto-refreshed currentTermId 2026-2027-2, got %d %s", termsRR.Code, termsRR.Body.String())
	}
	if currentTermCalls.Load() != curBeforeRoll+1 {
		t.Fatalf("expected 1 reactive /currentTerm refresh on term rollover, got delta=%d", currentTermCalls.Load()-curBeforeRoll)
	}

	// 4. Explicit ?refresh=1 bypasses cached curTerm, Get_sjkbms, teachingWeek, and startDate (week=2)
	curBeforeForce := currentTermCalls.Load()
	sjkBeforeForce := sjkbmsCalls.Load()
	twBeforeForce := twCalls.Load()
	wk2BeforeForce := wk2Calls.Load()
	rrForce := doAuthReq(t, h, http.MethodGet, "/api/v1/schedule?scope=all&refresh=1", tok, cred, nil)
	if rrForce.Code != http.StatusOK {
		t.Fatalf("force schedule failed: %d %s", rrForce.Code, rrForce.Body.String())
	}
	if currentTermCalls.Load() == curBeforeForce || sjkbmsCalls.Load() == sjkBeforeForce || twCalls.Load() == twBeforeForce || wk2Calls.Load() == wk2BeforeForce {
		t.Fatalf("expected ?refresh=1 to bypass all HNIT metadata caches, deltas: cur=%d sjkbms=%d tw=%d wk2=%d",
			currentTermCalls.Load()-curBeforeForce, sjkbmsCalls.Load()-sjkBeforeForce, twCalls.Load()-twBeforeForce, wk2Calls.Load()-wk2BeforeForce)
	}
}

func TestQZJXSXDUpstreamCallReduction(t *testing.T) {
	var (
		profileCalls         atomic.Int64
		homeWeekCalls        atomic.Int64
		calCalls             atomic.Int64
		classMetaCalls       atomic.Int64
		idleRoomCalls        atomic.Int64
		newTermCalRolledOut  atomic.Bool
	)

	mux := http.NewServeMux()
	mux.HandleFunc("/Logon.do", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("method") == "logon" && r.URL.Query().Get("flag") == "sess" {
			_, _ = w.Write([]byte("ABCDEFGHIJKLMNOPQRST#11111111111111111111"))
			return
		}
		http.SetCookie(w, &http.Cookie{Name: "JSESSIONID", Value: "HYNU-ROOT", Path: "/"})
		http.Redirect(w, r, "/jsxsd/framework/xsMain.htmlx", http.StatusFound)
	})
	mux.HandleFunc("/jsxsd/framework/xsMain.htmlx", func(w http.ResponseWriter, r *http.Request) {
		http.SetCookie(w, &http.Cookie{Name: "JSESSIONID", Value: "HYNU-JXSXD", Path: "/jsxsd"})
		_, _ = w.Write([]byte(`<html><head><title>学生主页</title></head><body>OK</body></html>`))
	})
	mux.HandleFunc("/jsxsd/grxx/xsxx", func(w http.ResponseWriter, r *http.Request) {
		profileCalls.Add(1)
		_, _ = w.Write([]byte(`<html><body><table id="xjkpTable"><tr><td>学号：202401001</td></tr></table></body></html>`))
	})
	mux.HandleFunc("/jsxsd/framework/main_index_loadkb.jsp", func(w http.ResponseWriter, r *http.Request) {
		homeWeekCalls.Add(1)
		_, _ = w.Write([]byte(`<script>$("#li_showWeek").html("<span class=\"main_text main_color\">第13周</span>/20周");</script>`))
	})
	mux.HandleFunc("/jsxsd/xskb/xskb_list.do", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`<html><body>
		<select id="xnxq01id"><option value="2026-2027-1" selected>2026-2027-1</option></select>
		<select id="zc"><option value="">全部</option><option value="13" selected>第13周</option></select>
		<table id="timetable">
			<tr><th>节次</th><th>星期一</th><th>星期二</th><th>星期三</th><th>星期四</th><th>星期五</th><th>星期六</th><th>星期日</th><th>备注</th></tr>
			<tr><th>1-2</th><td><div class="kbcontent">大学英语<br/><font title="周次(节次)">1-8(周)[01-02节]</font></div></td><td></td><td></td><td></td><td></td><td></td><td></td><td></td></tr>
		</table></body></html>`))
	})
	mux.HandleFunc("/jsxsd/jxzl/jxzl_query", func(w http.ResponseWriter, r *http.Request) {
		calCalls.Add(1)
		_ = r.ParseForm()
		if r.FormValue("xnxq01id") == "2026-2027-2" {
			_, _ = w.Write([]byte(`<table><tr><th>周次</th><th>星期一</th></tr><tr><th>1</th><td title="2027年03月01">1</td></tr></table>`))
			return
		}
		_, _ = w.Write([]byte(`<table><tr><th>周次</th><th>星期日</th><th>星期一</th></tr><tr><th>1</th><td title="2026年09月06">6</td><td title="2026年09月07">7</td></tr></table>`))
	})
	mux.HandleFunc("/jsxsd/kbcx/kbxx_classroom", func(w http.ResponseWriter, r *http.Request) {
		classMetaCalls.Add(1)
		if newTermCalRolledOut.Load() {
			_, _ = w.Write([]byte(`<select id="xqid"><option value="00001" selected>东校区</option></select>
			<select id="xnxqh"><option value="2026-2027-2" selected>2026-2027-2</option><option value="2026-2027-1">2026-2027-1</option></select>
			<select id="kbjcmsid"><option value="MODE1" selected>默认</option></select>`))
			return
		}
		_, _ = w.Write([]byte(`<select id="xqid"><option value="00001" selected>东校区</option></select>
		<select id="xnxqh"><option value="2026-2027-1" selected>2026-2027-1</option></select>
		<select id="kbjcmsid"><option value="MODE1" selected>默认</option></select>`))
	})
	mux.HandleFunc("/jsxsd/kbcx/getJxlByAjax", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`[{"dm":"00028","dmmc":"九章楼"}]`))
	})
	mux.HandleFunc("/jsxsd/kbcx/kbxx_classroom_ifr", func(w http.ResponseWriter, r *http.Request) {
		idleRoomCalls.Add(1)
		_, _ = w.Write([]byte(`<table id="timetable">
			<tr><th>&nbsp;</th><th>星期一</th></tr>
			<tr><th>教室\节次</th><th>0102</th></tr>
			<tr><td>九章楼101</td><td>&nbsp;</td></tr>
		</table>`))
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	h := newMockTestHandler(t, "", srv.URL, "")
	cred := encryptTestCred(t, h, "hynu", "202401001", "secret")
	loginRR := doJSONReq(t, h, http.MethodPost, "/api/v1/auth/login", "", model.LoginRequest{EncryptedCredential: cred})
	if loginRR.Code != http.StatusOK {
		t.Fatalf("HYNU login failed: %d %s", loginRR.Code, loginRR.Body.String())
	}
	var loginEnv struct{ Data model.LoginResponse }
	_ = json.Unmarshal(loginRR.Body.Bytes(), &loginEnv)
	tok := loginEnv.Data.SessionToken
	profileAfterLogin := profileCalls.Load()

	// Schedule calls: skips xsxx (account starts with 2024) & main_index_loadkb.jsp (xskb_list.do already has week 13)
	s1 := doAuthReq(t, h, http.MethodGet, "/api/v1/schedule?scope=all", tok, cred, nil)
	if s1.Code != http.StatusOK {
		t.Fatalf("1st HYNU schedule failed: %d %s", s1.Code, s1.Body.String())
	}
	if profileCalls.Load() != profileAfterLogin {
		t.Fatalf("expected schedule scope=all to skip /grxx/xsxx when student ID has enrollment year")
	}
	if homeWeekCalls.Load() != 0 {
		t.Fatalf("expected schedule to skip main_index_loadkb.jsp when week=13 present in xskb_list.do, got %d", homeWeekCalls.Load())
	}
	calAfterS1 := calCalls.Load()

	s2 := doAuthReq(t, h, http.MethodGet, "/api/v1/schedule?scope=all", tok, cred, nil)
	if s2.Code != http.StatusOK {
		t.Fatalf("2nd HYNU schedule failed: %d %s", s2.Code, s2.Body.String())
	}
	if calCalls.Load() != calAfterS1 {
		t.Fatalf("expected 0 repeat jxzl_query calls on 2nd schedule fetch, got delta=%d", calCalls.Load()-calAfterS1)
	}

	// Idle classrooms: 1st call caches kbxx_classroom; 2nd call hits both classroom form + calendar cache
	i1 := doAuthReq(t, h, http.MethodGet, "/api/v1/classrooms/idle?date=2026-09-07&startNode=1&endNode=2&campusId=00001", tok, cred, nil)
	if i1.Code != http.StatusOK {
		t.Fatalf("1st idle classrooms failed: %d %s", i1.Code, i1.Body.String())
	}
	cmAfterI1 := classMetaCalls.Load()
	calAfterI1 := calCalls.Load()
	ifrAfterI1 := idleRoomCalls.Load()

	i2 := doAuthReq(t, h, http.MethodGet, "/api/v1/classrooms/idle?date=2026-09-07&startNode=1&endNode=2&campusId=00001", tok, cred, nil)
	if i2.Code != http.StatusOK {
		t.Fatalf("2nd idle classrooms failed: %d %s", i2.Code, i2.Body.String())
	}
	if classMetaCalls.Load() != cmAfterI1 || calCalls.Load() != calAfterI1 {
		t.Fatalf("expected 0 repeat kbxx_classroom or jxzl_query calls on 2nd idle classrooms request, got cm=%d cal=%d",
			classMetaCalls.Load()-cmAfterI1, calCalls.Load()-calAfterI1)
	}
	if idleRoomCalls.Load() != ifrAfterI1+1 {
		t.Fatalf("expected live kbxx_classroom_ifr check on 2nd idle classrooms request, got delta=%d", idleRoomCalls.Load()-ifrAfterI1)
	}

	// Out-of-range date after upstream adds new semester -> auto-invalidates cform + cal caches and succeeds
	newTermCalRolledOut.Store(true)
	cmBeforeRoll := classMetaCalls.Load()
	calBeforeRoll := calCalls.Load()
	i3 := doAuthReq(t, h, http.MethodGet, "/api/v1/classrooms/idle?date=2027-03-01&startNode=1&endNode=2&campusId=00001", tok, cred, nil)
	if i3.Code != http.StatusOK || !strings.Contains(i3.Body.String(), `"九章楼101"`) {
		t.Fatalf("expected idle classrooms to auto-refresh stale calendar/form caches for new term date, got %d %s", i3.Code, i3.Body.String())
	}
	if classMetaCalls.Load() <= cmBeforeRoll || calCalls.Load() <= calBeforeRoll {
		t.Fatalf("expected reactive refresh of kbxx_classroom and jxzl_query, got cm=%d cal=%d",
			classMetaCalls.Load()-cmBeforeRoll, calCalls.Load()-calBeforeRoll)
	}
}

func gunzipTestBody(t *testing.T, raw []byte) []byte {
	t.Helper()
	gr, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("gzip.NewReader failed: %v", err)
	}
	defer gr.Close()
	plain, err := io.ReadAll(gr)
	if err != nil {
		t.Fatalf("gunzip ReadAll failed: %v", err)
	}
	return plain
}

func TestEdgeOneResponseGzipCompressionAndVary(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/Logon.do", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("flag") == "sess" {
			_, _ = w.Write([]byte("ABCDEFGHIJKLMNOPQRST#11111111111111111111"))
			return
		}
		http.SetCookie(w, &http.Cookie{Name: "JSESSIONID", Value: "R", Path: "/"})
		http.Redirect(w, r, "/jsxsd/framework/xsMain.htmlx", http.StatusFound)
	})
	mux.HandleFunc("/jsxsd/framework/xsMain.htmlx", func(w http.ResponseWriter, r *http.Request) {
		http.SetCookie(w, &http.Cookie{Name: "JSESSIONID", Value: "J", Path: "/jsxsd"})
		_, _ = w.Write([]byte(`<html><title>主页</title></html>`))
	})
	mux.HandleFunc("/jsxsd/grxx/xsxx", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`<table id="xjkpTable"><tr><td>学号：20240001</td></tr></table>`))
	})
	mux.HandleFunc("/jsxsd/xskb/xskb_list.do", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`<html><body>
		<select id="xnxq01id"><option value="2026-2027-1" selected>2026-2027-1</option></select>
		<select id="zc"><option value="1" selected>第1周</option></select>
		<table id="timetable">
			<tr><th>节次</th><th>星期一</th><th>星期二</th><th>星期三</th><th>星期四</th><th>星期五</th><th>星期六</th><th>星期日</th></tr>
			<tr><th>1-2</th><td><div class="kbcontent">高等数学A<br/><font title="教师">张老师</font><br/><font title="周次(节次)">1-16(周)[01-02节]</font><br/><font title="教室">东一101</font></div></td><td></td><td></td><td></td><td></td><td></td><td></td></tr>
		</table></body></html>`))
	})
	mux.HandleFunc("/jsxsd/jxzl/jxzl_query", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`<table><tr><th>周次</th><th>星期一</th></tr><tr><th>1</th><td title="2026年09月07">7</td></tr></table>`))
	})

	hynuSrv := httptest.NewServer(mux)
	defer hynuSrv.Close()

	h := newMockTestHandler(t, "", hynuSrv.URL, "")

	// 1. Pre-compressed static route /api/v1/schools with Accept-Encoding: gzip
	schoolsGz := doJSONReqWithHeaders(t, h, http.MethodGet, "/api/v1/schools", "", nil, map[string]string{
		"Accept-Encoding": "br, gzip",
	})
	if schoolsGz.Code != http.StatusOK || schoolsGz.Header().Get("Content-Encoding") != "gzip" || schoolsGz.Header().Get("Vary") != "Accept-Encoding" {
		t.Fatalf("expected gzip + Vary headers on /api/v1/schools, got code=%d hdr=%v", schoolsGz.Code, schoolsGz.Header())
	}
	plainSchools := gunzipTestBody(t, schoolsGz.Body.Bytes())
	if !strings.Contains(string(plainSchools), `"hnit"`) {
		t.Fatalf("unexpected gunzipped schools body: %s", plainSchools)
	}

	// q=0 disables gzip
	schoolsQ0 := doJSONReqWithHeaders(t, h, http.MethodGet, "/api/v1/schools", "", nil, map[string]string{
		"Accept-Encoding": "gzip;q=0",
	})
	if schoolsQ0.Code != http.StatusOK || schoolsQ0.Header().Get("Content-Encoding") != "" {
		t.Fatalf("expected uncompressed response for Accept-Encoding: gzip;q=0, got hdr=%v", schoolsQ0.Header())
	}

	// 2. Small /health endpoint stays uncompressed even with Accept-Encoding: gzip
	healthGz := doJSONReqWithHeaders(t, h, http.MethodGet, "/health", "", nil, map[string]string{
		"Accept-Encoding": "gzip",
	})
	if healthGz.Code != http.StatusOK || healthGz.Header().Get("Content-Encoding") != "" {
		t.Fatalf("expected small /health to remain uncompressed, got ce=%q", healthGz.Header().Get("Content-Encoding"))
	}

	// 3. Large dynamic /api/v1/schedule (>= 1024B) compresses cleanly when Accept-Encoding: gzip
	cred := encryptTestCred(t, h, "hynu", "20240001", "pw")
	loginRR := doJSONReq(t, h, http.MethodPost, "/api/v1/auth/login", "", model.LoginRequest{EncryptedCredential: cred})
	var loginEnv struct{ Data model.LoginResponse }
	_ = json.Unmarshal(loginRR.Body.Bytes(), &loginEnv)

	schedReq := httptest.NewRequest(http.MethodGet, "/api/v1/schedule", nil)
	schedReq.Header.Set("Authorization", "Bearer "+loginEnv.Data.SessionToken)
	schedReq.Header.Set("X-XYKCB-Credential", cred)
	schedReq.Header.Set("Accept-Encoding", "gzip")
	schedGz := httptest.NewRecorder()
	h.ServeHTTP(schedGz, schedReq)

	if schedGz.Code != http.StatusOK || schedGz.Header().Get("Content-Encoding") != "gzip" || schedGz.Header().Get("Vary") != "Accept-Encoding" {
		t.Fatalf("expected gzipped dynamic schedule response, got %d hdr=%v", schedGz.Code, schedGz.Header())
	}
	var schedEnv struct{ Data model.ScheduleResponse }
	if err := json.Unmarshal(gunzipTestBody(t, schedGz.Body.Bytes()), &schedEnv); err != nil {
		t.Fatalf("failed decoding gunzipped schedule JSON: %v", err)
	}
	if len(schedEnv.Data.Courses) != 1 || schedEnv.Data.Courses[0].Name != "高等数学A" {
		t.Fatalf("unexpected decoded gunzipped schedule: %+v", schedEnv.Data.Courses)
	}
}

func TestQZNJWHDFastCancel401AndTypedDecoding(t *testing.T) {
	var (
		tokGen            atomic.Int64
		expireSecondTerm  atomic.Bool
		slowTermCompleted atomic.Bool
	)

	mux := http.NewServeMux()
	mux.HandleFunc("/njwhd/login", func(w http.ResponseWriter, r *http.Request) {
		n := tokGen.Add(1)
		tok := "tok-initial"
		if n > 1 {
			tok = "tok-fresh"
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": "1",
			"data": map[string]any{"token": tok, "userType": "2"},
		})
	})
	mux.HandleFunc("/njwhd/student/my", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": "1",
			"data": []map[string]any{{"studentID": "20240001", "name": "王小明"}},
		})
	})
	mux.HandleFunc("/njwhd/getXnxqList", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode([]map[string]any{
			{"xnxq01id": "2026-2027-1", "xqmc": "2026-2027-1"},
			{"xnxq01id": "2025-2026-2", "xqmc": "2025-2026-2"},
			{"xnxq01id": "2025-2026-1", "xqmc": "2025-2026-1"},
		})
	})
	mux.HandleFunc("/njwhd/currentTerm", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": "1",
			"data": []map[string]any{{"semesterId": "2026-2027-1"}},
		})
	})
	mux.HandleFunc("/njwhd/Get_sjkbms", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 1,
			"data": []map[string]any{{"kbjcmsid": "M1", "mrms": "1"}},
		})
	})
	mux.HandleFunc("/njwhd/teachingWeek", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": "1", "isNowWeek": "1", "nowWeek": "8",
			"data": []map[string]any{{"week": "2"}},
		})
	})
	mux.HandleFunc("/njwhd/student/curriculum", func(w http.ResponseWriter, r *http.Request) {
		term := r.URL.Query().Get("xnxq01id")
		if expireSecondTerm.Load() && r.Header.Get("token") == "tok-initial" {
			if term == "2025-2026-2" {
				_ = json.NewEncoder(w).Encode(map[string]any{"code": "0", "Msg": "未授权访问：/student/curriculum", "data": ""})
				return
			}
			if term == "2025-2026-1" {
				select {
				case <-r.Context().Done():
					return
				case <-time.After(2 * time.Second):
					slowTermCompleted.Store(true)
					return
				}
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code":    "1",
			"nowWeek": "2",
			"data": []map[string]any{{
				"week": 2,
				"date": []map[string]any{{"xqid": 1, "xqmc": "一", "mxrq": "2026-09-14"}},
				"item": []map[string]any{{
					"kch": "C1", "courseName": "高等数学", "teacherName": "李老师",
					"location": "一教", "classTime": "10102", "classWeek": "1-4",
				}},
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
				"studentID": "20240001",
				"name":      "王小明",
				"pjxfjd":    3.65,
				"yxzxf":     24.5,
				"achievement": []map[string]any{{
					"kcbh":       "CS101",
					"courseName": "计算机导论",
					"kkxq":       "2026-2027-1",
					"credit":     3.5,
					"fraction":   91,
					"jd":         4.1,
					"sfjg":       "及格",
				}},
			}},
		})
	})
	mux.HandleFunc("/njwhd/student/guidanceTeaching", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": "1",
			"data": []map[string]any{
				{
					"COURSENAME": "大学物理",
					"COURSECODE": "PHY1",
					"CREDIT":     4,
					"TOTALHOURS": 64,
					"classHourClassification": []map[string]any{
						{"xsflid": 1, "name": "理论", "classHour": 48},
						{"xsflid": 2, "name": "实验", "classHour": 16},
					},
				},
				{
					"kcmc": "C语言设计",
					"kch":  "CS102",
					"xf":   "3",
					"zxs":  "48",
				},
			},
		})
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	h := newMockTestHandler(t, srv.URL+"/njwhd", "", "")
	cred := encryptTestCred(t, h, "hnit", "20240001", "pw")
	loginRR := doJSONReq(t, h, http.MethodPost, "/api/v1/auth/login", "", model.LoginRequest{EncryptedCredential: cred})
	var loginEnv struct{ Data model.LoginResponse }
	_ = json.Unmarshal(loginRR.Body.Bytes(), &loginEnv)
	tok := loginEnv.Data.SessionToken

	// 1. Typed Grades & TrainingPlan decoding
	gradesRR := doAuthReq(t, h, http.MethodGet, "/api/v1/grades", tok, cred, nil)
	if gradesRR.Code != http.StatusOK || !strings.Contains(gradesRR.Body.String(), `"credit":"3.5"`) || !strings.Contains(gradesRR.Body.String(), `"score":"91"`) {
		t.Fatalf("unexpected numeric-to-string grades output: %d %s", gradesRR.Code, gradesRR.Body.String())
	}
	planRR := doAuthReq(t, h, http.MethodGet, "/api/v1/training-plan?source=guidance", tok, cred, nil)
	if planRR.Code != http.StatusOK || !strings.Contains(planRR.Body.String(), `"courseName":"大学物理"`) || !strings.Contains(planRR.Body.String(), `"courseName":"C语言设计"`) || !strings.Contains(planRR.Body.String(), `"hours":"48"`) {
		t.Fatalf("unexpected typed training-plan output: %d %s", planRR.Code, planRR.Body.String())
	}

	// 2. Fast-cancel when 2025-2026-2 hits 401 -> 2025-2026-1 cancels immediately & auto-relogin completes fast
	expireSecondTerm.Store(true)
	start := time.Now()
	schedRR := doAuthReq(t, h, http.MethodGet, "/api/v1/schedule?scope=all", tok, cred, nil)
	elapsed := time.Since(start)
	if schedRR.Code != http.StatusOK || schedRR.Header().Get("X-XYKCB-Session-Token") == "" {
		t.Fatalf("expected auto-relogin recovery on scope=all 401, got %d %s", schedRR.Code, schedRR.Body.String())
	}
	if slowTermCompleted.Load() || elapsed > time.Second {
		t.Fatalf("expected sibling slow term canceled quickly on 401 (elapsed=%v, slowCompleted=%v)", elapsed, slowTermCompleted.Load())
	}
}

func TestQZJXSXDExtendedModulesUpstreamCallReduction(t *testing.T) {
	var (
		xskbCalls     atomic.Int64
		homeWeekCalls atomic.Int64
		examQueryCnt  atomic.Int64
		progressCnt   atomic.Int64
	)

	mux := http.NewServeMux()
	mux.HandleFunc("/Logon.do", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("flag") == "sess" {
			_, _ = w.Write([]byte("ABCDEFGHIJKLMNOPQRST#11111111111111111111"))
			return
		}
		http.SetCookie(w, &http.Cookie{Name: "JSESSIONID", Value: "R", Path: "/"})
		http.Redirect(w, r, "/jsxsd/framework/xsMain.htmlx", http.StatusFound)
	})
	mux.HandleFunc("/jsxsd/framework/xsMain.htmlx", func(w http.ResponseWriter, r *http.Request) {
		http.SetCookie(w, &http.Cookie{Name: "JSESSIONID", Value: "J", Path: "/jsxsd"})
		_, _ = w.Write([]byte(`<html><title>主页</title></html>`))
	})
	mux.HandleFunc("/jsxsd/grxx/xsxx", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`<table id="xjkpTable"><tr><td>学号：20240001</td></tr></table>`))
	})
	mux.HandleFunc("/jsxsd/xskb/xskb_list.do", func(w http.ResponseWriter, r *http.Request) {
		xskbCalls.Add(1)
		_, _ = w.Write([]byte(`<html><body>
		<select id="xnxq01id"><option value="2026-2027-1" selected>2026-2027-1</option></select>
		<select id="zc"><option value="7" selected>第7周</option></select>
		<table id="timetable">
			<tr><th>节次</th><th>星期一</th><th>星期二</th><th>星期三</th><th>星期四</th><th>星期五</th><th>星期六</th><th>星期日</th></tr>
			<tr><th>1-2</th><td></td><td></td><td></td><td></td><td></td><td></td><td></td></tr>
		</table></body></html>`))
	})
	mux.HandleFunc("/jsxsd/jxzl/jxzl_query", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`<table><tr><th>周次</th><th>星期一</th></tr><tr><th>1</th><td title="2026年09月07">7</td></tr></table>`))
	})
	mux.HandleFunc("/jsxsd/framework/main_index_loadkb.jsp", func(w http.ResponseWriter, r *http.Request) {
		homeWeekCalls.Add(1)
		_, _ = w.Write([]byte(`<script>$("#li_showWeek").html("<span>第7周</span>/20周");</script>`))
	})
	mux.HandleFunc("/jsxsd/xsks/xsksap_query", func(w http.ResponseWriter, r *http.Request) {
		examQueryCnt.Add(1)
		_, _ = w.Write([]byte(`<select id="xnxqid"><option value="2026-2027-1" selected>2026-2027-1</option></select>`))
	})
	mux.HandleFunc("/jsxsd/xsks/xsksap_list", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`<table id="dataList"><tr><th>课程编号</th><th>课程名称</th><th>考试时间</th></tr><tr><td>CS1</td><td>高数</td><td>09:00</td></tr></table>`))
	})
	mux.HandleFunc("/jsxsd/nxsjc/xsjczm", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`<table id="dataList"><tr><th>学年学期</th><th>课程</th><th>教材名称</th><th>ISBN书号</th></tr><tr><td>2026-2027-1</td><td>高数</td><td>微积分</td><td>9781</td></tr></table>`))
	})
	mux.HandleFunc("/jsxsd/nxsjc/xsjcqr", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`<table id="dataList"><tr><th>课程名称</th><th>教材名称</th><th>ISBN书号</th></tr></table>`))
	})
	mux.HandleFunc("/jsxsd/pyfa/pyfajc_query", func(w http.ResponseWriter, r *http.Request) {
		progressCnt.Add(1)
		_, _ = w.Write([]byte(`<table id="dataList"><tr><td>1</td><td>2</td><td>3</td><td>4</td><td>5</td><td>6</td><td>7</td><td>8</td><td>9</td><td>10</td></tr>
		<tr><td>+</td><td>2026-2027-1</td><td>★</td><td>L</td><td>L</td><td>L</td><td>L</td><td>L</td><td>L</td><td>L</td><td>L</td><td>L</td></tr></table>`))
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	h := newMockTestHandler(t, "", srv.URL, "")
	cred := encryptTestCred(t, h, "hynu", "20240001", "pw")
	loginRR := doJSONReq(t, h, http.MethodPost, "/api/v1/auth/login", "", model.LoginRequest{EncryptedCredential: cred})
	var loginEnv struct{ Data model.LoginResponse }
	_ = json.Unmarshal(loginRR.Body.Bytes(), &loginEnv)
	tok := loginEnv.Data.SessionToken

	// Schedule warms both termCache (2026-2027-1) and homeWeekCache (week 7)
	schedRR := doAuthReq(t, h, http.MethodGet, "/api/v1/schedule", tok, cred, nil)
	if schedRR.Code != http.StatusOK {
		t.Fatalf("schedule failed: %d %s", schedRR.Code, schedRR.Body.String())
	}

	xskbBefore := xskbCalls.Load()
	hwBefore := homeWeekCalls.Load()
	examQueryBefore := examQueryCnt.Load()
	progBefore := progressCnt.Load()

	// Warm caches skip xsksap_query, xskb_list.do (in textbooks & progress), and main_index_loadkb.jsp
	exRR := doAuthReq(t, h, http.MethodGet, "/api/v1/exams", tok, cred, nil)
	if exRR.Code != http.StatusOK || !strings.Contains(exRR.Body.String(), `"termId":"2026-2027-1"`) {
		t.Fatalf("warm exams failed: %d %s", exRR.Code, exRR.Body.String())
	}
	tbRR := doAuthReq(t, h, http.MethodGet, "/api/v1/textbooks", tok, cred, nil)
	if tbRR.Code != http.StatusOK || !strings.Contains(tbRR.Body.String(), `"textbookName":"微积分"`) {
		t.Fatalf("warm textbooks failed: %d %s", tbRR.Code, tbRR.Body.String())
	}
	tpRR := doAuthReq(t, h, http.MethodGet, "/api/v1/teaching-progress", tok, cred, nil)
	if tpRR.Code != http.StatusOK || !strings.Contains(tpRR.Body.String(), `"week":"7","progressName":"理论教学","isCurrent":true`) {
		t.Fatalf("warm teaching-progress failed: %d %s", tpRR.Code, tpRR.Body.String())
	}

	if xskbCalls.Load() != xskbBefore || homeWeekCalls.Load() != hwBefore || examQueryCnt.Load() != examQueryBefore {
		t.Fatalf("expected 0 repeat metadata calls across exams/textbooks/teaching-progress, got deltas xskb=%d hw=%d examQuery=%d",
			xskbCalls.Load()-xskbBefore, homeWeekCalls.Load()-hwBefore, examQueryCnt.Load()-examQueryBefore)
	}
	if progressCnt.Load() != progBefore+1 {
		t.Fatalf("expected 1 pyfajc_query call, got %d", progressCnt.Load()-progBefore)
	}

	// ?refresh=1 bypasses termCache & homeWeekCache cleanly
	tpForceRR := doAuthReq(t, h, http.MethodGet, "/api/v1/teaching-progress?refresh=1", tok, cred, nil)
	if tpForceRR.Code != http.StatusOK {
		t.Fatalf("force teaching-progress failed: %d %s", tpForceRR.Code, tpForceRR.Body.String())
	}
	if xskbCalls.Load() == xskbBefore || homeWeekCalls.Load() == hwBefore {
		t.Fatalf("expected ?refresh=1 to bypass warm termCache and homeWeekCache")
	}
}

func TestQZNJWHDIdleClassroomsFanoutOpenSemesterSortAndNoGrade(t *testing.T) {
	var emptyBldgCalls, bldgCalls atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/njwhd/login", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": "1",
			"data": map[string]any{"token": "tok_hnit_1", "name": "罗振宇", "userName": "230001"},
		})
	})
	mux.HandleFunc("/njwhd/student/my", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": "1",
			"data": []map[string]any{{
				"school":    "湖南工学院",
				"academy":   "计算机学院",
				"majorName": "软件工程",
				"className": "软件2301",
				"inGrade":   "2023",
				"name":      "罗振宇",
				"studentID": "230001",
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
				"name":      "罗振宇",
				"studentID": "230001",
				"inGrade":   "2023",
				"pjxfjd":    "3.6",
				"achievement": []map[string]any{{
					"kcbh":       "CS101",
					"courseName": "软件工程",
					"kkxq":       "2026-2027-1",
					"credit":     "3",
					"fraction":   "90",
					"jd":         "4.0",
					"sfjg":       "是",
				}},
			}},
		})
	})
	mux.HandleFunc("/njwhd/student/guidanceTeaching", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": "1",
			"data": []map[string]any{{
				"courseCode":      "K001",
				"courseName":      "体育",
				"credit":          "1",
				"totalHours":      "32",
				"openSemester":    "2,1,3,4",
				"courseAttribute": "公共必修课",
			}},
		})
	})
	mux.HandleFunc("/njwhd/tchBuildingList", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": "1",
			"data": []map[string]any{
				{"buildingId": "B1", "buildingName": "信息楼"},
				{"buildingId": "B2", "buildingName": "主教学楼"},
			},
		})
	})
	mux.HandleFunc("/njwhd/student/getIdleClassroom", func(w http.ResponseWriter, r *http.Request) {
		bID := r.URL.Query().Get("buildingId")
		if bID == "" {
			emptyBldgCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"code": "1", "data": []any{}})
			return
		}
		bldgCalls.Add(1)
		switch bID {
		case "B1":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": "1",
				"data": []map[string]any{{"classroomname": "信息101", "seatnumber": "60", "lc": "0"}},
			})
		case "B2":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": "1",
				"data": []map[string]any{{"classroomname": "主楼312", "seatnumber": "96", "lc": "0"}},
			})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"code": "1", "data": []any{}})
		}
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	h := newMockTestHandler(t, srv.URL+"/njwhd", "", "")
	cred := encryptTestCred(t, h, "hnit", "230001", "pw")
	loginRR := doJSONReq(t, h, http.MethodPost, "/api/v1/auth/login", "", model.LoginRequest{EncryptedCredential: cred})
	if loginRR.Code != http.StatusOK || strings.Contains(loginRR.Body.String(), `"grade"`) || !strings.Contains(loginRR.Body.String(), `"major":"软件工程"`) {
		t.Fatalf("unexpected login response or missing major/leaked grade field: %d %s", loginRR.Code, loginRR.Body.String())
	}
	var loginEnv struct{ Data model.LoginResponse }
	_ = json.Unmarshal(loginRR.Body.Bytes(), &loginEnv)
	tok := loginEnv.Data.SessionToken

	meRR := doAuthReq(t, h, http.MethodGet, "/api/v1/me", tok, cred, nil)
	if meRR.Code != http.StatusOK || strings.Contains(meRR.Body.String(), `"grade"`) || !strings.Contains(meRR.Body.String(), `"major":"软件工程"`) {
		t.Fatalf("unexpected /me response or missing major/leaked grade field: %d %s", meRR.Code, meRR.Body.String())
	}

	gradesRR := doAuthReq(t, h, http.MethodGet, "/api/v1/grades?mode=best", tok, cred, nil)
	if gradesRR.Code != http.StatusOK || strings.Contains(gradesRR.Body.String(), `"grade"`) {
		t.Fatalf("unexpected /grades response or leaked grade field: %d %s", gradesRR.Code, gradesRR.Body.String())
	}

	planRR := doAuthReq(t, h, http.MethodGet, "/api/v1/training-plan?source=guidance", tok, cred, nil)
	if planRR.Code != http.StatusOK || !strings.Contains(planRR.Body.String(), `"openSemester":"1,2,3,4"`) {
		t.Fatalf("expected normalized openSemester=1,2,3,4, got %d %s", planRR.Code, planRR.Body.String())
	}

	metaRR := doAuthReq(t, h, http.MethodGet, "/api/v1/classrooms/meta", tok, cred, nil)
	if metaRR.Code != http.StatusOK || strings.Contains(metaRR.Body.String(), `"roomTypes"`) {
		t.Fatalf("expected classrooms/meta without roomTypes, got %d %s", metaRR.Code, metaRR.Body.String())
	}

	idle1 := doAuthReq(t, h, http.MethodGet, "/api/v1/classrooms/idle?date=2026-12-01&startNode=1&endNode=2", tok, cred, nil)
	if idle1.Code != http.StatusOK || strings.Contains(idle1.Body.String(), `"roomType"`) || !strings.Contains(idle1.Body.String(), `"信息101"`) || !strings.Contains(idle1.Body.String(), `"主楼312"`) {
		t.Fatalf("expected fanout idle rooms without roomType, got %d %s", idle1.Code, idle1.Body.String())
	}
	if emptyBldgCalls.Load() != 1 || bldgCalls.Load() != 2 {
		t.Fatalf("expected 1 empty probe + 2 building calls, got empty=%d bldg=%d", emptyBldgCalls.Load(), bldgCalls.Load())
	}

	// Second call with different date must remember idleRequiresBuilding and skip the empty-building probe
	idle2 := doAuthReq(t, h, http.MethodGet, "/api/v1/classrooms/idle?date=2026-12-02&startNode=1&endNode=2", tok, cred, nil)
	if idle2.Code != http.StatusOK || !strings.Contains(idle2.Body.String(), `"主楼312"`) {
		t.Fatalf("expected cached-mode fanout idle rooms, got %d %s", idle2.Code, idle2.Body.String())
	}
	if emptyBldgCalls.Load() != 1 || bldgCalls.Load() != 4 {
		t.Fatalf("expected skipped empty probe on 2nd query, got empty=%d bldg=%d", emptyBldgCalls.Load(), bldgCalls.Load())
	}
}

func TestQZNJWHDIdleClassroomsFiltersOccupiedOverlap(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/njwhd/login", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": "1",
			"data": map[string]any{
				"token":     "tok-filter-test",
				"user":      map[string]any{"useraccount": "230001", "username": "罗振宇"},
				"userdwmc":  "计算机学院",
				"classname": "软件2301",
			},
		})
	})
	mux.HandleFunc("/njwhd/student/getIdleClassroom", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": "1",
			"data": []map[string]any{
				{"classroomname": "(已停用)1201（一般教室）", "seatnumber": "60", "lc": "0", "zyjc": ""},
				{"classroomname": "1612（一般教室）", "seatnumber": "120", "lc": "0", "zyjc": "201,202,203,204,205,206,207,208"},
				{"classroomname": "1409（智慧教室）", "seatnumber": "80", "lc": "0", "zyjc": "201,202,207,208"},
				{"classroomname": "1112（实验室）", "seatnumber": "40", "lc": "0", "zyjc": ""},
			},
		})
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	h := newMockTestHandler(t, srv.URL+"/njwhd", "", "")
	cred := encryptTestCred(t, h, "hnit", "230001", "pw")
	loginRR := doJSONReq(t, h, http.MethodPost, "/api/v1/auth/login", "", model.LoginRequest{EncryptedCredential: cred})
	if loginRR.Code != http.StatusOK {
		t.Fatalf("unexpected login response: %d %s", loginRR.Code, loginRR.Body.String())
	}
	var loginEnv struct{ Data model.LoginResponse }
	_ = json.Unmarshal(loginRR.Body.Bytes(), &loginEnv)

	rr := doAuthReq(t, h, http.MethodGet, "/api/v1/classrooms/idle?date=2026-12-01&startNode=3&endNode=4&buildingId=00004", loginEnv.Data.SessionToken, cred, nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("unexpected classrooms/idle status: %d %s", rr.Code, rr.Body.String())
	}
	body := rr.Body.String()
	if strings.Contains(body, "1612") {
		t.Fatalf("expected zyjc-overlapping classroom 1612 to be filtered out, got %s", body)
	}
	if !strings.Contains(body, "(已停用)1201（一般教室）") || !strings.Contains(body, "1409（智慧教室）") || !strings.Contains(body, "1112（实验室）") {
		t.Fatalf("expected non-overlapping classrooms (including disabled-label room) to remain, got %s", body)
	}
}

func TestMiniappBridgeSessionHandler(t *testing.T) {
	credCipher := newTestCredentialCipher(t)

	// 1. Unconfigured bridge returns 503 BRIDGE_NOT_CONFIGURED.
	disabledHandler := api.NewHandler(api.Dependencies{
		CredentialCipher: credCipher,
	})
	rrDisabled := doJSONReq(t, disabledHandler, http.MethodPost, "/api/v1/miniapp/bridge/session", "", nil)
	if rrDisabled.Code != http.StatusServiceUnavailable || !strings.Contains(rrDisabled.Body.String(), "BRIDGE_NOT_CONFIGURED") {
		t.Fatalf("expected 503 BRIDGE_NOT_CONFIGURED, got %d %s", rrDisabled.Code, rrDisabled.Body.String())
	}

	// 2. Configured bridge handles POST create + DELETE close (body and query params).
	var deleted atomic.Int32
	repeater := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/rooms":
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"protocol": 1,
				"room":     map[string]any{"id": "r_h1", "idle_ttl_seconds": 300},
				"ws_path":  "/v1/rooms/r_h1/ws",
			})
		case r.Method == http.MethodDelete && r.URL.Path == "/v1/rooms/r_h1":
			deleted.Add(1)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer repeater.Close()

	// Missing BridgeAllowedOrigins -> 503 BRIDGE_NOT_CONFIGURED and no wildcard ACAO.
	noOriginsHandler := api.NewHandler(api.Dependencies{
		CredentialCipher: credCipher,
		Bridge: bridge.NewClient(bridge.Config{
			RepeaterURL: repeater.URL,
			APIKey:      "xr_handler_test",
			PublicWSURL: "wss://relay.example.com",
			CloseSecret: []byte("handler-secret"),
		}),
	})
	reqNoOrigins := httptest.NewRequest(http.MethodPost, "/api/v1/miniapp/bridge/session", nil)
	reqNoOrigins.Header.Set("Origin", "https://xykcb.pylin.cn")
	rrNoOrigins := httptest.NewRecorder()
	noOriginsHandler.ServeHTTP(rrNoOrigins, reqNoOrigins)
	if rrNoOrigins.Code != http.StatusServiceUnavailable || !strings.Contains(rrNoOrigins.Body.String(), "BRIDGE_NOT_CONFIGURED") {
		t.Fatalf("expected 503 BRIDGE_NOT_CONFIGURED when BridgeAllowedOrigins missing, got %d %s", rrNoOrigins.Code, rrNoOrigins.Body.String())
	}
	if acao := rrNoOrigins.Header().Get("Access-Control-Allow-Origin"); acao != "" {
		t.Fatalf("expected empty ACAO when BridgeAllowedOrigins missing, got %q", acao)
	}

	// Missing PublicWSURL -> 503 BRIDGE_NOT_CONFIGURED.
	noWSHandler := api.NewHandler(api.Dependencies{
		CredentialCipher: credCipher,
		Bridge: bridge.NewClient(bridge.Config{
			RepeaterURL: repeater.URL,
			APIKey:      "xr_handler_test",
			CloseSecret: []byte("handler-secret"),
		}),
		BridgeAllowedOrigins: []string{"*"},
	})
	rrNoWS := doJSONReq(t, noWSHandler, http.MethodPost, "/api/v1/miniapp/bridge/session", "", nil)
	if rrNoWS.Code != http.StatusServiceUnavailable || !strings.Contains(rrNoWS.Body.String(), "BRIDGE_NOT_CONFIGURED") {
		t.Fatalf("expected 503 BRIDGE_NOT_CONFIGURED when PublicWSURL missing, got %d %s", rrNoWS.Code, rrNoWS.Body.String())
	}

	h := api.NewHandler(api.Dependencies{
		CredentialCipher: credCipher,
		Bridge: bridge.NewClient(bridge.Config{
			RepeaterURL: repeater.URL,
			APIKey:      "xr_handler_test",
			PublicWSURL: "wss://relay.example.com",
			CloseSecret: []byte("handler-secret"),
		}),
		BridgeAllowedOrigins: []string{"*"},
	})

	// GET is disallowed
	rrMethod := doJSONReq(t, h, http.MethodGet, "/api/v1/miniapp/bridge/session", "", nil)
	if rrMethod.Code != http.StatusMethodNotAllowed {
		t.Fatalf("expected 405, got %d", rrMethod.Code)
	}

	rrCreate := doJSONReq(t, h, http.MethodPost, "/api/v1/miniapp/bridge/session", "", nil)
	if rrCreate.Code != http.StatusOK {
		t.Fatalf("POST session failed: %d %s", rrCreate.Code, rrCreate.Body.String())
	}
	var env struct {
		Code string         `json:"code"`
		Data bridge.Session `json:"data"`
	}
	if err := json.Unmarshal(rrCreate.Body.Bytes(), &env); err != nil {
		t.Fatalf("unmarshal session: %v", err)
	}
	if env.Data.RoomID != "r_h1" || env.Data.CloseToken == "" || len(env.Data.SessionKey) < 32 || env.Data.WSURL != "wss://relay.example.com/v1/rooms/r_h1/ws" {
		t.Fatalf("unexpected session data: %+v", env.Data)
	}

	// Bad closeToken -> 403
	rrBadDel := doJSONReq(t, h, http.MethodDelete, "/api/v1/miniapp/bridge/session", "", map[string]string{
		"roomId":     env.Data.RoomID,
		"closeToken": "bad",
	})
	if rrBadDel.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on bad closeToken, got %d %s", rrBadDel.Code, rrBadDel.Body.String())
	}

	// Valid DELETE via query params
	rrDel := doJSONReq(t, h, http.MethodDelete, "/api/v1/miniapp/bridge/session?roomId="+env.Data.RoomID+"&closeToken="+env.Data.CloseToken, "", nil)
	if rrDel.Code != http.StatusOK || deleted.Load() != 1 {
		t.Fatalf("expected 200 and 1 delete, got %d deleted=%d body=%s", rrDel.Code, deleted.Load(), rrDel.Body.String())
	}

	// 3. Origin restriction without local bridge rate limiting on POST /api/v1/miniapp/bridge/session.
	protected := api.NewHandler(api.Dependencies{
		CredentialCipher: credCipher,
		Bridge: bridge.NewClient(bridge.Config{
			RepeaterURL: repeater.URL,
			APIKey:      "xr_handler_test",
			PublicWSURL: "wss://relay.example.com",
			CloseSecret: []byte("handler-secret"),
		}),
		BridgeAllowedOrigins: []string{"https://xykcb.pylin.cn", "http://localhost"},
	})
	// Missing Origin/Referer -> 403
	rrNoOrigin := doJSONReq(t, protected, http.MethodPost, "/api/v1/miniapp/bridge/session", "", nil)
	if rrNoOrigin.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for missing Origin, got %d %s", rrNoOrigin.Code, rrNoOrigin.Body.String())
	}
	// Evil Origin -> 403 and no ACAO header
	reqEvil := httptest.NewRequest(http.MethodPost, "/api/v1/miniapp/bridge/session", nil)
	reqEvil.Header.Set("Origin", "https://evil.example.com")
	rrEvil := httptest.NewRecorder()
	protected.ServeHTTP(rrEvil, reqEvil)
	if rrEvil.Code != http.StatusForbidden || rrEvil.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Fatalf("expected 403 and empty ACAO for evil origin, got %d acao=%q", rrEvil.Code, rrEvil.Header().Get("Access-Control-Allow-Origin"))
	}
	// Allowed Origin succeeds repeatedly without local IP/global rate limiting
	for i := 1; i <= 20; i++ {
		reqOK := httptest.NewRequest(http.MethodPost, "/api/v1/miniapp/bridge/session", nil)
		reqOK.Header.Set("Origin", "https://xykcb.pylin.cn")
		reqOK.RemoteAddr = "203.0.113.10:12345"
		rrOK := httptest.NewRecorder()
		protected.ServeHTTP(rrOK, reqOK)
		if rrOK.Code != http.StatusOK || rrOK.Header().Get("Access-Control-Allow-Origin") != "https://xykcb.pylin.cn" {
			t.Fatalf("attempt %d expected 200 with reflected ACAO, got %d acao=%q body=%s", i, rrOK.Code, rrOK.Header().Get("Access-Control-Allow-Origin"), rrOK.Body.String())
		}
	}
}

func TestAutoReloginOnRateLimitAndPersistent429(t *testing.T) {
	t.Cleanup(httpclient.SetRateLimitRetryForTest(30*time.Millisecond, 5*time.Millisecond))

	var mode atomic.Int32 // 0=normal, 1=rate-limit old cookie only, 2=rate-limit all
	var cookieSeq atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/Logon.do":
			if r.URL.Query().Get("method") == "logon" && r.URL.Query().Get("flag") == "sess" {
				_, _ = w.Write([]byte("ABCDEFGHIJKLMNOPQRST#11111111111111111111"))
				return
			}
			id := cookieSeq.Add(1)
			http.SetCookie(w, &http.Cookie{Name: "JSESSIONID", Value: "SESS-" + string(rune('A'+id-1)), Path: "/"})
			http.Redirect(w, r, "/jsxsd/framework/xsMain.htmlx", http.StatusFound)
		case "/jsxsd/framework/xsMain.htmlx":
			_, _ = w.Write([]byte("<html><title>学生个人中心</title></html>"))
		case "/jsxsd/grxx/xsxx":
			ck := r.Header.Get("Cookie")
			curMode := mode.Load()
			if curMode == 2 || (curMode == 1 && strings.Contains(ck, "SESS-A")) {
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			_, _ = w.Write([]byte(`<html><table id="xjkpTable"><tr><td>姓名：李四</td><td>学号：202401</td></tr></table></html>`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	codec := auth.NewCodec("rate-limit-relogin-secret")
	credCipher := newTestCredentialCipher(t)
	h := api.NewHandler(api.Dependencies{
		Codec:            codec,
		CredentialCipher: credCipher,
		LookupSchool: func(id string) (config.SchoolSpec, bool) {
			if id != "hynu" {
				return config.SchoolSpec{}, false
			}
			spec, _ := config.Lookup("hynu")
			spec.BaseURL = srv.URL
			return spec, true
		},
		ListSchools: config.ListSummaries,
		Registry: providers.NewRegistry(map[config.DriverType]providers.Provider{
			config.DriverQZJXSXD: qzjsxsd.New(codec),
		}),
	})

	cred := encryptTestCred(t, h, "hynu", "202401", "pw123")
	loginRR := doJSONReq(t, h, http.MethodPost, "/api/v1/auth/login", "", model.LoginRequest{
		EncryptedCredential: cred,
	})
	if loginRR.Code != http.StatusOK {
		t.Fatalf("login failed: %d %s", loginRR.Code, loginRR.Body.String())
	}
	var loginEnv struct{ Data model.LoginResponse }
	_ = json.Unmarshal(loginRR.Body.Bytes(), &loginEnv)
	tok := loginEnv.Data.SessionToken

	// Old session hits 429 -> auto-relogin obtains SESS-B -> succeeds with refreshed session header.
	mode.Store(1)
	rrRelogin := doAuthReq(t, h, http.MethodGet, "/api/v1/me", tok, cred, nil)
	if rrRelogin.Code != http.StatusOK || !strings.Contains(rrRelogin.Body.String(), `"name":"李四"`) {
		t.Fatalf("expected auto-relogin recovery on rate-limited session, got %d %s", rrRelogin.Code, rrRelogin.Body.String())
	}
	if rrRelogin.Header().Get("X-XYKCB-Session-Token") == "" {
		t.Fatal("expected refreshed X-XYKCB-Session-Token header after rate-limit relogin")
	}

	// Persistent 429 even after auto-relogin -> returns 429 RATE_LIMITED.
	mode.Store(2)
	rr429 := doAuthReq(t, h, http.MethodGet, "/api/v1/me", tok, cred, nil)
	if rr429.Code != http.StatusTooManyRequests || !strings.Contains(rr429.Body.String(), "RATE_LIMITED") {
		t.Fatalf("expected 429 RATE_LIMITED when still rate-limited after relogin, got %d %s", rr429.Code, rr429.Body.String())
	}
}
