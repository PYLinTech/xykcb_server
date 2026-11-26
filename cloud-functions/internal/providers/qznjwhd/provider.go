package qznjwhd

import (
	"context"
	"crypto/aes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"xykcb-server/internal/auth"
	"xykcb-server/internal/config"
	"xykcb-server/internal/httpclient"
	"xykcb-server/internal/model"
	"xykcb-server/internal/parser"
)

const (
	// Captured from official frontend chunk 1 (xJsL / g="qzkj1kjghd=876&*").
	loginAESKey        = "qzkj1kjghd=876&*"
	maxConcurrentTerms = 4
)

var reClockTime = regexp.MustCompile(`\b(\d{2}:\d{2})\b`)
var reDigits = regexp.MustCompile(`\d+`)

// flexString unmarshals either JSON strings or JSON numbers/booleans as a trimmed string.
type flexString string

func (f *flexString) UnmarshalJSON(data []byte) error {
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" || trimmed == "null" {
		*f = ""
		return nil
	}
	var s string
	if err := json.Unmarshal(data, &s); err == nil {
		*f = flexString(strings.TrimSpace(s))
		return nil
	}
	var num json.Number
	if err := json.Unmarshal(data, &num); err == nil {
		*f = flexString(num.String())
		return nil
	}
	var b bool
	if err := json.Unmarshal(data, &b); err == nil {
		if b {
			*f = "true"
		} else {
			*f = "false"
		}
		return nil
	}
	return fmt.Errorf("cannot unmarshal %s into flexString", trimmed)
}

// Provider implements the Qiangzhi mobile H5 JSON API (/njwhd) observed on jw.hnit.edu.cn/dist/#/.
type Provider struct {
	codec *auth.Codec
}

// New creates a qznjwhd provider instance.
func New(codec *auth.Codec) *Provider {
	return &Provider{codec: codec}
}

// EncryptPassword reproduces the official frontend encryption:
// Base64(AES-128-ECB-PKCS7(JSON.stringify(password), "qzkj1kjghd=876&*")).
func EncryptPassword(password string) (string, error) {
	plain, err := json.Marshal(password)
	if err != nil {
		return "", err
	}
	block, err := aes.NewCipher([]byte(loginAESKey))
	if err != nil {
		return "", err
	}
	bs := block.BlockSize()
	pad := bs - len(plain)%bs
	padded := make([]byte, len(plain)+pad)
	copy(padded, plain)
	for i := len(plain); i < len(padded); i++ {
		padded[i] = byte(pad)
	}
	encrypted := make([]byte, len(padded))
	for off := 0; off < len(padded); off += bs {
		block.Encrypt(encrypted[off:off+bs], padded[off:off+bs])
	}
	innerB64 := base64.StdEncoding.EncodeToString(encrypted)
	return base64.StdEncoding.EncodeToString([]byte(innerB64)), nil
}

func (p *Provider) FetchCaptcha(_ context.Context, _ config.SchoolSpec) (model.CaptchaChallenge, error) {
	return model.CaptchaChallenge{}, model.NewAPIError(http.StatusBadRequest, "BAD_REQUEST", "This school does not require captcha authentication", nil)
}

func (p *Provider) Login(ctx context.Context, spec config.SchoolSpec, req model.LoginRequest) (auth.SessionClaims, *model.UserProfile, error) {
	client, err := httpclient.New(spec.BaseURL)
	if err != nil {
		return auth.SessionClaims{}, nil, err
	}
	encryptedPwd, err := EncryptPassword(req.Password)
	if err != nil {
		return auth.SessionClaims{}, nil, model.NewAPIError(http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to encrypt password", err)
	}

	q := url.Values{}
	q.Set("userNo", req.Account)
	q.Set("pwd", encryptedPwd)
	res, err := client.PostEmpty(ctx, "/login?"+q.Encode(), map[string]string{"Accept": "application/json"})
	if err != nil {
		return auth.SessionClaims{}, nil, err
	}
	if res.Status < 200 || res.Status >= 300 {
		return auth.SessionClaims{}, nil, model.NewAPIError(http.StatusBadGateway, "UPSTREAM_ERROR", "Upstream login endpoint returned unexpected HTTP status", nil)
	}

	var loginEnv struct {
		Code         flexString `json:"code"`
		ErrorCode    flexString `json:"errorCode"`
		Msg          string     `json:"Msg"`
		MsgLower     string     `json:"msg"`
		ErrorMessage string     `json:"errorMessage"`
		Data         struct {
			Token    string     `json:"token"`
			UserType flexString `json:"userType"`
			Name     string     `json:"name"`
			UserName string     `json:"userName"`
		} `json:"data"`
	}
	if err := json.Unmarshal(res.Bytes, &loginEnv); err != nil {
		return auth.SessionClaims{}, nil, model.NewAPIError(http.StatusBadGateway, "UPSTREAM_ERROR", "Invalid login JSON from upstream", err)
	}

	msg := firstNonEmpty(loginEnv.Msg, loginEnv.MsgLower, loginEnv.ErrorMessage)
	if string(loginEnv.Code) != "1" || string(loginEnv.ErrorCode) == "fail" || loginEnv.Data.Token == "" {
		if strings.Contains(msg, "锁定") || strings.Contains(msg, "禁用") {
			return auth.SessionClaims{}, nil, model.NewAPIError(http.StatusForbidden, "ACCOUNT_LOCKED", msg, nil)
		}
		if isCredentialError(msg) {
			return auth.SessionClaims{}, nil, model.NewAPIError(http.StatusUnauthorized, "INVALID_CREDENTIALS", "Invalid account or password", nil)
		}
		return auth.SessionClaims{}, nil, model.NewAPIError(http.StatusBadGateway, "UPSTREAM_ERROR", firstNonEmpty(msg, "Upstream login failed"), nil)
	}

	claims := auth.SessionClaims{
		School:        spec.ID,
		Account:       req.Account,
		UpstreamToken: loginEnv.Data.Token,
	}
	profile := &model.UserProfile{
		School:    spec.ID,
		StudentID: req.Account,
		Name:      firstNonEmpty(loginEnv.Data.Name, loginEnv.Data.UserName),
	}
	if fetched, err := p.fetchProfileWithClient(ctx, client, spec, claims); err == nil {
		profile = &fetched
	}
	return claims, profile, nil
}

func (p *Provider) FetchProfile(ctx context.Context, spec config.SchoolSpec, claims auth.SessionClaims) (model.UserProfile, error) {
	client, err := httpclient.New(spec.BaseURL)
	if err != nil {
		return model.UserProfile{}, err
	}
	return p.fetchProfileWithClient(ctx, client, spec, claims)
}

func (p *Provider) fetchProfileWithClient(ctx context.Context, client *httpclient.Client, spec config.SchoolSpec, claims auth.SessionClaims) (model.UserProfile, error) {
	raw, err := p.postAPI(ctx, client, claims.UpstreamToken, "/student/my", nil)
	if err != nil {
		return model.UserProfile{}, err
	}
	var env struct {
		Code flexString `json:"code"`
		Msg  string     `json:"Msg"`
		Data []struct {
			School    string `json:"school"`
			Academy   string `json:"academy"`
			ClassName string `json:"className"`
			InGrade   string `json:"inGrade"`
			Name      string `json:"name"`
			DateBirth string `json:"dateBirth"`
			Gender    string `json:"gender"`
			StudentID string `json:"studentID"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return model.UserProfile{}, model.NewAPIError(http.StatusBadGateway, "UPSTREAM_ERROR", "Invalid profile response", err)
	}
	if err := checkEnvelopeError(string(env.Code), "", env.Msg); err != nil {
		return model.UserProfile{}, err
	}
	if len(env.Data) == 0 {
		return model.UserProfile{School: spec.ID, StudentID: claims.Account}, nil
	}
	d := env.Data[0]
	return model.UserProfile{
		School:    spec.ID,
		StudentID: firstNonEmpty(d.StudentID, claims.Account),
		Name:      d.Name,
		Gender:    d.Gender,
		Academy:   d.Academy,
		ClassName: d.ClassName,
		Grade:     d.InGrade,
		BirthDate: d.DateBirth,
	}, nil
}

func (p *Provider) FetchTerms(ctx context.Context, spec config.SchoolSpec, claims auth.SessionClaims) (model.TermsResponse, error) {
	client, err := httpclient.New(spec.BaseURL)
	if err != nil {
		return model.TermsResponse{}, err
	}
	return p.fetchTermsWithClient(ctx, client, claims.UpstreamToken)
}

func (p *Provider) fetchTermsWithClient(ctx context.Context, client *httpclient.Client, token string) (model.TermsResponse, error) {
	var (
		terms   []model.TermMeta
		currID  string
		termsEr error
		currEr  error
		wg      sync.WaitGroup
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		terms, termsEr = p.fetchTermList(ctx, client, token)
	}()
	go func() {
		defer wg.Done()
		currID, currEr = p.fetchCurrentTermID(ctx, client, token)
	}()
	wg.Wait()

	if termsEr != nil {
		return model.TermsResponse{}, termsEr
	}
	if currEr != nil {
		if apiErr, ok := currEr.(*model.APIError); ok && apiErr.HTTPStatus == http.StatusUnauthorized {
			return model.TermsResponse{}, currEr
		}
	}
	if currEr == nil && currID != "" {
		found := false
		for _, t := range terms {
			if t.TermID == currID {
				found = true
				break
			}
		}
		if !found {
			terms = append([]model.TermMeta{{TermID: currID, Name: currID}}, terms...)
		}
	}
	if currID == "" && len(terms) > 0 {
		currID = terms[0].TermID
	}
	if terms == nil {
		terms = []model.TermMeta{}
	}
	return model.TermsResponse{CurrentTermID: currID, Terms: terms}, nil
}

type rawXnxq struct {
	ID   string `json:"xnxq01id"`
	Name string `json:"xqmc"`
}

func (p *Provider) fetchTermList(ctx context.Context, client *httpclient.Client, token string) ([]model.TermMeta, error) {
	raw, err := p.postAPI(ctx, client, token, "/getXnxqList", nil)
	if err != nil {
		return nil, err
	}
	// Official /getXnxqList returns a bare array in newTable chunk; also tolerate wrapped {code,data}.
	var direct []rawXnxq
	if err := json.Unmarshal(raw, &direct); err == nil && len(direct) > 0 {
		return normalizeTermMetas(direct), nil
	}
	var env struct {
		Code      flexString `json:"code"`
		ErrorCode flexString `json:"errorCode"`
		Msg       string     `json:"Msg"`
		Data      []rawXnxq  `json:"data"`
	}
	if err := json.Unmarshal(raw, &env); err == nil {
		if err := checkEnvelopeError(string(env.Code), string(env.ErrorCode), env.Msg); err != nil {
			return nil, err
		}
		if len(env.Data) > 0 {
			return normalizeTermMetas(env.Data), nil
		}
	}
	// Fallback to /semesterList if /getXnxqList returned an empty list.
	return p.fetchSemesterList(ctx, client, token)
}

func (p *Provider) fetchSemesterList(ctx context.Context, client *httpclient.Client, token string) ([]model.TermMeta, error) {
	raw, err := p.postAPI(ctx, client, token, "/semesterList", nil)
	if err != nil {
		return nil, err
	}
	var env struct {
		Code      flexString `json:"code"`
		ErrorCode flexString `json:"errorCode"`
		Msg       string     `json:"Msg"`
		Data      []struct {
			SemesterID   string `json:"semesterId"`
			SemesterName string `json:"semesterName"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, model.NewAPIError(http.StatusBadGateway, "UPSTREAM_ERROR", "Invalid semester list response", err)
	}
	if err := checkEnvelopeError(string(env.Code), string(env.ErrorCode), env.Msg); err != nil {
		return nil, err
	}
	out := make([]model.TermMeta, 0, len(env.Data))
	seen := map[string]bool{}
	for _, item := range env.Data {
		id := strings.TrimSpace(item.SemesterID)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, model.TermMeta{
			TermID: id,
			Name:   firstNonEmpty(strings.TrimSpace(item.SemesterName), id),
		})
	}
	sort.SliceStable(out, func(i, j int) bool {
		return config.SemesterSortKey(out[i].TermID) > config.SemesterSortKey(out[j].TermID)
	})
	return out, nil
}

func (p *Provider) fetchCurrentTermID(ctx context.Context, client *httpclient.Client, token string) (string, error) {
	raw, err := p.postAPI(ctx, client, token, "/currentTerm", nil)
	if err != nil {
		return "", err
	}
	var env struct {
		Code      flexString `json:"code"`
		ErrorCode flexString `json:"errorCode"`
		Msg       string     `json:"Msg"`
		Data      []struct {
			SemesterID string `json:"semesterId"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return "", err
	}
	if err := checkEnvelopeError(string(env.Code), string(env.ErrorCode), env.Msg); err != nil {
		return "", err
	}
	if len(env.Data) == 0 {
		return "", nil
	}
	return strings.TrimSpace(env.Data[0].SemesterID), nil
}

func (p *Provider) fetchDefaultTimeModeID(ctx context.Context, client *httpclient.Client, token string) string {
	raw, err := p.postAPI(ctx, client, token, "/Get_sjkbms", nil)
	if err != nil {
		return ""
	}
	var env struct {
		Code flexString `json:"code"`
		Data []struct {
			ID        string     `json:"kbjcmsid"`
			IsDefault flexString `json:"mrms"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &env); err != nil || string(env.Code) != "1" {
		return ""
	}
	for _, item := range env.Data {
		if string(item.IsDefault) == "1" {
			return strings.TrimSpace(item.ID)
		}
	}
	if len(env.Data) > 0 {
		return strings.TrimSpace(env.Data[0].ID)
	}
	return ""
}

func (p *Provider) FetchSchedule(ctx context.Context, spec config.SchoolSpec, claims auth.SessionClaims, termID, scope string) (model.ScheduleResponse, error) {
	client, err := httpclient.New(spec.BaseURL)
	if err != nil {
		return model.ScheduleResponse{}, err
	}

	var (
		termsResp model.TermsResponse
		modeID    string
		termsErr  error
		wg        sync.WaitGroup
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		termsResp, termsErr = p.fetchTermsWithClient(ctx, client, claims.UpstreamToken)
	}()
	go func() {
		defer wg.Done()
		modeID = p.fetchDefaultTimeModeID(ctx, client, claims.UpstreamToken)
	}()
	wg.Wait()
	if termsErr != nil {
		return model.ScheduleResponse{}, termsErr
	}

	targetTermIDs := selectTargetTerms(termsResp, termID, scope)
	if len(targetTermIDs) == 0 {
		return model.ScheduleResponse{
			CurrentTermID: termsResp.CurrentTermID,
			Available:     termsResp.Terms,
			Terms:         []model.TermConfig{},
			Courses:       []model.CourseItem{},
		}, nil
	}

	termNames := make(map[string]string, len(termsResp.Terms))
	for _, t := range termsResp.Terms {
		termNames[t.TermID] = t.Name
	}

	type termResult struct {
		cfg         model.TermConfig
		courses     []model.CourseItem
		unscheduled []model.UnscheduledCourse
		err         error
	}
	results := make([]termResult, len(targetTermIDs))
	sem := make(chan struct{}, maxConcurrentTerms)
	var termWG sync.WaitGroup
	for idx, tid := range targetTermIDs {
		termWG.Add(1)
		go func(i int, targetID string) {
			defer termWG.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			cfg, courses, unsched, err := p.fetchSingleTermSchedule(ctx, client, claims.UpstreamToken, spec, targetID, termNames[targetID], modeID, targetID == termsResp.CurrentTermID)
			results[i] = termResult{cfg: cfg, courses: courses, unscheduled: unsched, err: err}
		}(idx, tid)
	}
	termWG.Wait()

	allTerms := make([]model.TermConfig, 0, len(targetTermIDs))
	allCourses := make([]model.CourseItem, 0)
	allUnscheduled := make([]model.UnscheduledCourse, 0)
	for _, res := range results {
		if res.err != nil {
			if scope == "all" && len(targetTermIDs) > 1 {
				// Ignore historical terms that fail to yield data when scanning all terms unless auth failed.
				if apiErr, ok := res.err.(*model.APIError); ok && apiErr.HTTPStatus == http.StatusUnauthorized {
					return model.ScheduleResponse{}, res.err
				}
				continue
			}
			return model.ScheduleResponse{}, res.err
		}
		allTerms = append(allTerms, res.cfg)
		allCourses = append(allCourses, res.courses...)
		allUnscheduled = append(allUnscheduled, res.unscheduled...)
	}

	activeTermID := ""
	if len(allTerms) == 1 {
		activeTermID = allTerms[0].TermID
	} else if termID != "" {
		activeTermID = termID
	} else {
		activeTermID = termsResp.CurrentTermID
	}

	return model.ScheduleResponse{
		CurrentTermID:      termsResp.CurrentTermID,
		ActiveTermID:       activeTermID,
		Terms:              allTerms,
		Available:          termsResp.Terms,
		Courses:            parser.DeduplicateAndSortCourses(allCourses),
		UnscheduledCourses: allUnscheduled,
	}, nil
}

type teachingWeekInfo struct {
	FirstWeek   string
	MaxWeek     int
	CurrentWeek int
}

func (p *Provider) fetchTeachingWeekInfo(ctx context.Context, client *httpclient.Client, token, termID string) teachingWeekInfo {
	q := url.Values{}
	if termID != "" {
		q.Set("semester", termID)
	}
	raw, err := p.postAPI(ctx, client, token, "/teachingWeek", q)
	if err != nil {
		return teachingWeekInfo{}
	}
	var env struct {
		Code      flexString `json:"code"`
		IsNowWeek flexString `json:"isNowWeek"`
		NowWeek   flexString `json:"nowWeek"`
		Data      []struct {
			Week flexString `json:"week"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &env); err != nil || string(env.Code) != "1" {
		return teachingWeekInfo{}
	}
	info := teachingWeekInfo{}
	if string(env.IsNowWeek) == "1" {
		info.CurrentWeek = parsePositiveInt(string(env.NowWeek))
	}
	for i, w := range env.Data {
		wStr := strings.TrimSpace(string(w.Week))
		if i == 0 && wStr != "" {
			info.FirstWeek = wStr
		}
		if n := parsePositiveInt(wStr); n > info.MaxWeek {
			info.MaxWeek = n
		}
	}
	return info
}

type curriculumResponse struct {
	Code       flexString `json:"code"`
	ErrorCode  flexString `json:"errorCode"`
	Msg        string     `json:"Msg"`
	MsgLower   string     `json:"msg"`
	NowWeek    flexString `json:"nowWeek"`
	JCDataList []struct {
		DJMC string `json:"DJMC"`
		XJMC string `json:"XJMC"`
	} `json:"jcdatalist"`
	NKBList []struct {
		Kch    string `json:"kch"`
		Kcmc   string `json:"kcmc"`
		Jgxm   string `json:"jgxm"`
		Zc     string `json:"zc"`
		Tzdlb  string `json:"tzdlb"`
		Sjzcbz string `json:"sjzcbz"`
	} `json:"nkbList"`
	Data []struct {
		Week flexString `json:"week"`
		Date []struct {
			XQID flexString `json:"xqid"`
			XQMC string     `json:"xqmc"`
			MXRQ string     `json:"mxrq"`
		} `json:"date"`
		Item []struct {
			Kch              string `json:"kch"`
			Jx0408ID         string `json:"jx0408id"`
			CourseName       string `json:"courseName"`
			TeacherName      string `json:"teacherName"`
			Location         string `json:"location"`
			ClassTime        string `json:"classTime"`
			ClassWeek        string `json:"classWeek"`
			ClassWeekDetails string `json:"classWeekDetails"`
			StartTime        string `json:"startTime"`
			EndTime          string `json:"endTIme"`
		} `json:"item"`
	} `json:"data"`
}

func (p *Provider) fetchSingleTermSchedule(ctx context.Context, client *httpclient.Client, token string, spec config.SchoolSpec, termID, termName, modeID string, isCurrentTerm bool) (model.TermConfig, []model.CourseItem, []model.UnscheduledCourse, error) {
	var (
		allResp curriculumResponse
		wk2Resp curriculumResponse
		twInfo  teachingWeekInfo
		allErr  error
		wk2Err  error
		wg      sync.WaitGroup
	)
	wg.Add(3)
	go func() {
		defer wg.Done()
		allResp, allErr = p.fetchCurriculum(ctx, client, token, termID, modeID, "all")
	}()
	go func() {
		defer wg.Done()
		wk2Resp, wk2Err = p.fetchCurriculum(ctx, client, token, termID, modeID, "2")
	}()
	go func() {
		defer wg.Done()
		twInfo = p.fetchTeachingWeekInfo(ctx, client, token, termID)
	}()
	wg.Wait()

	if allErr != nil {
		return model.TermConfig{}, nil, nil, allErr
	}

	slots := extractTimeSlots(allResp, spec.TimeSlots)
	slotBySec := make(map[int]model.TimeSlot, len(slots))
	for _, s := range slots {
		slotBySec[s.Section] = s
	}

	courses := make([]model.CourseItem, 0)
	for _, block := range allResp.Data {
		for _, item := range block.Item {
			weekday, sections := parser.ParseCompactClassTime(item.ClassTime)
			if weekday == 0 || len(sections) == 0 {
				continue
			}
			weeks := parser.ParseWeekList(item.ClassWeekDetails)
			if len(weeks) == 0 {
				weeks = parser.ParseWeeks(item.ClassWeek)
			}
			if len(weeks) == 0 {
				continue
			}
			name := parser.CleanText(item.CourseName)
			if name == "" {
				continue
			}
			loc := parser.CleanLocation(item.Location)
			if loc == "" {
				loc = parser.CleanText(item.Location)
			}
			teacher := parser.CleanText(item.TeacherName)
			code := parser.CleanText(item.Kch)
			startTime := strings.TrimSpace(item.StartTime)
			endTime := strings.TrimSpace(item.EndTime)
			minSec, maxSec := sections[0], sections[0]
			for _, sec := range sections[1:] {
				if sec < minSec {
					minSec = sec
				}
				if sec > maxSec {
					maxSec = sec
				}
			}
			if startTime == "" {
				if s, ok := slotBySec[minSec]; ok {
					startTime = s.Start
				}
			}
			if endTime == "" {
				if s, ok := slotBySec[maxSec]; ok {
					endTime = s.End
				}
			}
			courses = append(courses, model.CourseItem{
				ID:         parser.ComputeCourseID(termID, code, name, loc, teacher, weekday, sections, weeks),
				TermID:     termID,
				CourseCode: code,
				PlanID:     parser.CleanText(item.Jx0408ID),
				Name:       name,
				Teacher:    teacher,
				Location:   loc,
				Weekday:    weekday,
				Sections:   sections,
				Weeks:      weeks,
				StartTime:  startTime,
				EndTime:    endTime,
			})
		}
	}

	unscheduled := make([]model.UnscheduledCourse, 0, len(allResp.NKBList))
	for _, nkb := range allResp.NKBList {
		name := parser.CleanText(nkb.Kcmc)
		if name == "" {
			continue
		}
		unscheduled = append(unscheduled, model.UnscheduledCourse{
			TermID:     termID,
			CourseCode: parser.CleanText(nkb.Kch),
			Name:       name,
			Teacher:    parser.CleanText(nkb.Jgxm),
			WeeksText:  parser.CleanText(nkb.Zc),
			NoticeType: parser.CleanText(nkb.Tzdlb),
		})
	}

	startDate := ""
	if wk2Err == nil {
		startDate = extractWeekOneMonday(wk2Resp, "2")
	}
	if startDate == "" && twInfo.FirstWeek != "" && twInfo.FirstWeek != "2" {
		if firstResp, err := p.fetchCurriculum(ctx, client, token, termID, modeID, twInfo.FirstWeek); err == nil {
			startDate = extractWeekOneMonday(firstResp, twInfo.FirstWeek)
		}
	}
	if startDate == "" {
		if curResp, err := p.fetchCurriculum(ctx, client, token, termID, modeID, ""); err == nil {
			startDate = extractWeekOneMonday(curResp, "")
		}
	}
	if startDate == "" {
		if wk1Resp, err := p.fetchCurriculum(ctx, client, token, termID, modeID, "1"); err == nil {
			startDate = extractWeekOneMonday(wk1Resp, "1")
		}
	}

	defaultWeeks := spec.DefaultWeeks
	if twInfo.MaxWeek > 0 {
		defaultWeeks = twInfo.MaxWeek
	}
	mergeable := extractMergeableSections(allResp, slots)
	cfg := model.TermConfig{
		TermID:            termID,
		Name:              firstNonEmpty(termName, termID),
		StartDate:         startDate,
		TotalWeeks:        parser.MaxWeek(courses, defaultWeeks),
		TimeSlots:         slots,
		MergeableSections: mergeable,
	}
	if isCurrentTerm {
		curWeek := twInfo.CurrentWeek
		if curWeek <= 0 {
			if nw, err := strconv.Atoi(strings.TrimSpace(string(allResp.NowWeek))); err == nil && nw > 0 {
				curWeek = nw
			}
		}
		if curWeek > 0 {
			cfg.CurrentWeek = curWeek
		}
	}
	return cfg, parser.DeduplicateAndSortCourses(courses), unscheduled, nil
}

func (p *Provider) fetchCurriculum(ctx context.Context, client *httpclient.Client, token, termID, modeID, week string) (curriculumResponse, error) {
	q := url.Values{}
	if termID != "" {
		q.Set("xnxq01id", termID)
	}
	if modeID != "" {
		q.Set("kbjcmsid", modeID)
	}
	if week != "" {
		q.Set("week", week)
	}
	raw, err := p.postAPI(ctx, client, token, "/student/curriculum", q)
	if err != nil {
		return curriculumResponse{}, err
	}
	var resp curriculumResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		return curriculumResponse{}, model.NewAPIError(http.StatusBadGateway, "UPSTREAM_ERROR", "Invalid curriculum response", err)
	}
	if err := checkEnvelopeError(string(resp.Code), string(resp.ErrorCode), firstNonEmpty(resp.Msg, resp.MsgLower)); err != nil {
		return curriculumResponse{}, err
	}
	return resp, nil
}

func extractWeekOneMonday(resp curriculumResponse, requestedWeek string) string {
	if len(resp.Data) == 0 {
		return ""
	}
	// Prefer top-level nowWeek (reflects requested week's dates even when data[0].week holds current week),
	// then explicit requestedWeek, then data[0].week.
	weekNum := parsePositiveInt(string(resp.NowWeek))
	if weekNum <= 0 {
		weekNum = parsePositiveInt(requestedWeek)
	}
	if weekNum <= 0 {
		weekNum = parsePositiveInt(string(resp.Data[0].Week))
	}
	if weekNum <= 0 {
		weekNum = 1
	}
	// Prefer explicit Monday entry first to avoid Sunday-first week offsets.
	fallbackDate := ""
	for _, d := range resp.Data[0].Date {
		dayNum := parseWeekdayToken(string(d.XQID), d.XQMC)
		dateStr := strings.TrimSpace(d.MXRQ)
		if dayNum <= 0 || dateStr == "" {
			continue
		}
		t, err := time.Parse("2006-01-02", dateStr)
		if err != nil {
			continue
		}
		if dayNum == 1 {
			return t.AddDate(0, 0, -7*(weekNum-1)).Format("2006-01-02")
		}
		if dayNum <= 6 && fallbackDate == "" {
			offsetDays := -(dayNum - 1) - 7*(weekNum-1)
			fallbackDate = t.AddDate(0, 0, offsetDays).Format("2006-01-02")
		}
	}
	return fallbackDate
}

func parsePositiveInt(raw string) int {
	n, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || n <= 0 {
		return 0
	}
	return n
}

func extractMergeableSections(resp curriculumResponse, slots []model.TimeSlot) []string {
	if len(resp.JCDataList) > 0 {
		var groups []string
		for _, jc := range resp.JCDataList {
			if len(reClockTime.FindAllString(jc.XJMC, 2)) >= 2 {
				continue
			}
			var secs []int
			for _, part := range strings.Split(jc.XJMC, ",") {
				if n := parsePositiveInt(part); n > 0 {
					secs = append(secs, n)
				}
			}
			secs = parser.UniqueSortedInts(secs)
			if len(secs) >= 2 {
				groups = append(groups, fmt.Sprintf("%d-%d", secs[0], secs[len(secs)-1]))
			}
		}
		if len(groups) > 0 {
			return groups
		}
	}
	return config.MergeableSections(slots)
}

func parseWeekdayToken(xqid, xqmc string) int {
	if n, err := strconv.Atoi(strings.TrimSpace(xqid)); err == nil {
		if n == 0 || n == 7 {
			return 7
		}
		if n >= 1 && n <= 6 {
			return n
		}
	}
	switch strings.TrimSpace(xqmc) {
	case "一", "周一", "星期一":
		return 1
	case "二", "周二", "星期二":
		return 2
	case "三", "周三", "星期三":
		return 3
	case "四", "周四", "星期四":
		return 4
	case "五", "周五", "星期五":
		return 5
	case "六", "周六", "星期六":
		return 6
	case "日", "天", "周日", "星期日", "星期天":
		return 7
	}
	return 0
}

func extractTimeSlots(resp curriculumResponse, fallback []model.TimeSlot) []model.TimeSlot {
	if len(resp.JCDataList) == 0 {
		return append([]model.TimeSlot(nil), fallback...)
	}
	groupBySection := make(map[int]int, len(fallback))
	for _, s := range fallback {
		groupBySection[s.Section] = s.PeriodGroup
	}
	var parsed []model.TimeSlot
	for _, jc := range resp.JCDataList {
		secStr := reDigits.FindString(jc.DJMC)
		sec, err := strconv.Atoi(secStr)
		if err != nil || sec <= 0 {
			continue
		}
		times := reClockTime.FindAllString(jc.XJMC, 2)
		if len(times) < 2 {
			continue
		}
		pg := groupBySection[sec]
		if pg == 0 {
			pg = (sec + 1) / 2
		}
		parsed = append(parsed, model.TimeSlot{
			Section:     sec,
			Start:       times[0],
			End:         times[1],
			PeriodGroup: pg,
		})
	}
	if len(parsed) == 0 {
		return append([]model.TimeSlot(nil), fallback...)
	}
	sort.Slice(parsed, func(i, j int) bool { return parsed[i].Section < parsed[j].Section })
	return parsed
}

func (p *Provider) FetchGrades(ctx context.Context, spec config.SchoolSpec, claims auth.SessionClaims, termID, mode string) (model.GradesResponse, error) {
	client, err := httpclient.New(spec.BaseURL)
	if err != nil {
		return model.GradesResponse{}, err
	}
	queryType := ""
	normalizedMode := "all"
	if strings.EqualFold(strings.TrimSpace(mode), "best") {
		queryType = "1"
		normalizedMode = "best"
	}

	var (
		terms []model.TermMeta
		tErr  error
		gRaw  []byte
		gErr  error
		wg    sync.WaitGroup
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		terms, tErr = p.fetchSemesterList(ctx, client, claims.UpstreamToken)
	}()
	go func() {
		defer wg.Done()
		q := url.Values{}
		q.Set("semester", termID)
		q.Set("type", queryType)
		gRaw, gErr = p.postAPI(ctx, client, claims.UpstreamToken, "/student/termGPA", q)
	}()
	wg.Wait()

	if tErr != nil {
		return model.GradesResponse{}, tErr
	}
	if gErr != nil {
		return model.GradesResponse{}, gErr
	}

	var env struct {
		Code      flexString `json:"code"`
		ErrorCode flexString `json:"errorCode"`
		Msg       string     `json:"Msg"`
		MsgLower  string     `json:"msg"`
		Data      []struct {
			Name             string     `json:"name"`
			StudentID        string     `json:"studentID"`
			InGrade          string     `json:"inGrade"`
			AvgGPA           flexString `json:"pjxfjd"`
			AvgScore         flexString `json:"pjcj"`
			TotalCredits     flexString `json:"yxzxf"`
			TotalGradePoints flexString `json:"zxfjd"`
			Achievement      []struct {
				CourseCode   string `json:"kcbh"`
				CourseName   string `json:"courseName"`
				TermID       string `json:"kkxq"`
				Credit       any    `json:"credit"`
				Fraction     any    `json:"fraction"`
				JD           any    `json:"jd"`
				GradeLevel   string `json:"cjdj"`
				ScoreFlag    string `json:"cjbs"`
				ExamName     string `json:"examName"`
				ExamNature   string `json:"examinationNature"`
				CourseAttr   string `json:"curriculumAttributes"`
				CourseNature string `json:"courseNature"`
				PassStatus   string `json:"sfjg"`
			} `json:"achievement"`
		} `json:"data"`
	}
	if err := json.Unmarshal(gRaw, &env); err != nil {
		return model.GradesResponse{}, model.NewAPIError(http.StatusBadGateway, "UPSTREAM_ERROR", "Invalid grades response", err)
	}
	if err := checkEnvelopeError(string(env.Code), string(env.ErrorCode), firstNonEmpty(env.Msg, env.MsgLower)); err != nil {
		return model.GradesResponse{}, err
	}

	if terms == nil {
		terms = []model.TermMeta{}
	}
	resp := model.GradesResponse{
		TermID:    termID,
		Mode:      normalizedMode,
		StudentID: claims.Account,
		Terms:     terms,
		Items:     []model.GradeItem{},
	}
	if len(env.Data) > 0 {
		d := env.Data[0]
		resp.Name = d.Name
		resp.StudentID = firstNonEmpty(d.StudentID, claims.Account)
		resp.Grade = d.InGrade
		resp.AvgGPA = string(d.AvgGPA)
		resp.AvgScore = string(d.AvgScore)
		resp.TotalCredits = string(d.TotalCredits)
		resp.TotalGradePoints = string(d.TotalGradePoints)
		for _, a := range d.Achievement {
			resp.Items = append(resp.Items, model.GradeItem{
				CourseCode:   a.CourseCode,
				CourseName:   a.CourseName,
				TermID:       a.TermID,
				Credit:       anyToString(a.Credit),
				Score:        anyToString(a.Fraction),
				GPA:          anyToString(a.JD),
				GradeLevel:   a.GradeLevel,
				ScoreFlag:    a.ScoreFlag,
				ExamMethod:   a.ExamName,
				ExamNature:   a.ExamNature,
				CourseAttr:   a.CourseAttr,
				CourseNature: a.CourseNature,
				PassStatus:   a.PassStatus,
			})
		}
	}
	return resp, nil
}

func (p *Provider) FetchExams(ctx context.Context, spec config.SchoolSpec, claims auth.SessionClaims, termID, query string) (model.ExamsResponse, error) {
	client, err := httpclient.New(spec.BaseURL)
	if err != nil {
		return model.ExamsResponse{}, err
	}
	q := url.Values{}
	q.Set("semester", termID)
	q.Set("nameOrNumber", query)
	raw, err := p.postAPI(ctx, client, claims.UpstreamToken, "/student/examinationArrangement", q)
	if err != nil {
		return model.ExamsResponse{}, err
	}
	var env struct {
		Code      flexString `json:"code"`
		ErrorCode flexString `json:"errorCode"`
		Msg       string     `json:"Msg"`
		Data      []struct {
			CourseCode string `json:"courseNumber"`
			CourseName string `json:"courseName"`
			Place      string `json:"examinationPlace"`
			Time       string `json:"time"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return model.ExamsResponse{}, model.NewAPIError(http.StatusBadGateway, "UPSTREAM_ERROR", "Invalid exam arrangement response", err)
	}
	if err := checkEnvelopeError(string(env.Code), string(env.ErrorCode), env.Msg); err != nil {
		return model.ExamsResponse{}, err
	}
	items := make([]model.ExamItem, 0, len(env.Data))
	for _, d := range env.Data {
		items = append(items, model.ExamItem{
			CourseCode: d.CourseCode,
			CourseName: d.CourseName,
			Location:   d.Place,
			Time:       d.Time,
		})
	}
	return model.ExamsResponse{TermID: termID, Items: items}, nil
}

func (p *Provider) FetchSocialGrades(ctx context.Context, spec config.SchoolSpec, claims auth.SessionClaims, query string) (model.SocialGradesResponse, error) {
	client, err := httpclient.New(spec.BaseURL)
	if err != nil {
		return model.SocialGradesResponse{}, err
	}
	q := url.Values{}
	q.Set("examName", query)
	raw, err := p.postAPI(ctx, client, claims.UpstreamToken, "/student/socialTestScores", q)
	if err != nil {
		return model.SocialGradesResponse{}, err
	}
	var env struct {
		Code      flexString `json:"code"`
		ErrorCode flexString `json:"errorCode"`
		Msg       string     `json:"Msg"`
		Data      []struct {
			ID              string     `json:"skcjid"`
			CourseName      string     `json:"courseName"`
			GradeName       string     `json:"socialExaminationGradeName"`
			ExamDate        string     `json:"date"`
			OverallResult   flexString `json:"overallResult"`
			WrittenScore    flexString `json:"writtenTestScore"`
			PracticeScore   flexString `json:"practiceScore"`
			AdmissionTicket string     `json:"admissionTicketNumber"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return model.SocialGradesResponse{}, model.NewAPIError(http.StatusBadGateway, "UPSTREAM_ERROR", "Invalid social test scores response", err)
	}
	if err := checkEnvelopeError(string(env.Code), string(env.ErrorCode), env.Msg); err != nil {
		return model.SocialGradesResponse{}, err
	}
	items := make([]model.SocialGradeItem, 0, len(env.Data))
	for _, d := range env.Data {
		items = append(items, model.SocialGradeItem{
			ID:              d.ID,
			CourseName:      d.CourseName,
			GradeName:       d.GradeName,
			ExamDate:        d.ExamDate,
			OverallScore:    string(d.OverallResult),
			WrittenScore:    string(d.WrittenScore),
			PracticeScore:   string(d.PracticeScore),
			AdmissionTicket: d.AdmissionTicket,
		})
	}
	return model.SocialGradesResponse{Items: items}, nil
}

func (p *Provider) FetchTrainingPlan(ctx context.Context, spec config.SchoolSpec, claims auth.SessionClaims, source, nature, attr, query string) (model.TrainingPlanResponse, error) {
	client, err := httpclient.New(spec.BaseURL)
	if err != nil {
		return model.TrainingPlanResponse{}, err
	}
	normalizedSource := "guidance"
	endpoint := "/student/guidanceTeaching"
	q := url.Values{}
	q.Set("kcxz", nature)
	q.Set("kcsx", attr)
	if strings.EqualFold(strings.TrimSpace(source), "execution") {
		normalizedSource = "execution"
		endpoint = "/student/executionPlan"
	} else {
		q.Set("kcmc", query)
	}
	raw, err := p.postAPI(ctx, client, claims.UpstreamToken, endpoint, q)
	if err != nil {
		return model.TrainingPlanResponse{}, err
	}
	var env struct {
		Code      flexString       `json:"code"`
		ErrorCode flexString       `json:"errorCode"`
		Msg       string           `json:"Msg"`
		Data      []map[string]any `json:"data"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return model.TrainingPlanResponse{}, model.NewAPIError(http.StatusBadGateway, "UPSTREAM_ERROR", "Invalid training plan response", err)
	}
	if err := checkEnvelopeError(string(env.Code), string(env.ErrorCode), env.Msg); err != nil {
		return model.TrainingPlanResponse{}, err
	}
	queryLower := strings.ToLower(strings.TrimSpace(query))
	items := make([]model.TrainingPlanItem, 0, len(env.Data))
	for _, m := range env.Data {
		name := lookupAny(m, "courseName", "COURSENAME", "kcmc")
		code := lookupAny(m, "courseCode", "COURSECODE", "kch")
		if normalizedSource == "execution" && queryLower != "" &&
			!strings.Contains(strings.ToLower(name), queryLower) &&
			!strings.Contains(strings.ToLower(code), queryLower) {
			continue
		}
		var breakdown []model.HourBreakdownItem
		if rawList, ok := m["classHourClassification"].([]any); ok {
			for _, elem := range rawList {
				if row, ok := elem.(map[string]any); ok {
					breakdown = append(breakdown, model.HourBreakdownItem{
						Code:  lookupAny(row, "xsflid"),
						Name:  lookupAny(row, "name"),
						Hours: lookupAny(row, "classHour"),
					})
				}
			}
		}
		items = append(items, model.TrainingPlanItem{
			CourseCode:    code,
			CourseName:    name,
			Credit:        lookupAny(m, "credit", "CREDIT", "xf"),
			TotalHours:    lookupAny(m, "totalHours", "TOTALHOURS", "zxs"),
			OpenSemester:  lookupAny(m, "openSemester", "OPENSEMESTER", "kkxq"),
			CourseAttr:    lookupAny(m, "courseAttribute", "COURSEATTRIBUTE", "kclbmc", "kcsx"),
			CourseNature:  lookupAny(m, "courseNature", "COURSENATURE", "kcxz"),
			CourseSystem:  lookupAny(m, "courseSystem", "COURSESYSTEM", "kctx"),
			EvalMethod:    lookupAny(m, "evaluationMode", "EVALUATIONMODE", "khfs"),
			Department:    lookupAny(m, "courseUnits", "COURSEUNITS", "kkdw"),
			WhetherToTest: lookupAny(m, "whetherTest", "WHETHERTOTEST"),
			HourBreakdown: breakdown,
		})
	}
	return model.TrainingPlanResponse{Source: normalizedSource, Items: items}, nil
}

func (p *Provider) FetchTeachingProgress(ctx context.Context, spec config.SchoolSpec, claims auth.SessionClaims, termID string) (model.TeachingProgressResponse, error) {
	client, err := httpclient.New(spec.BaseURL)
	if err != nil {
		return model.TeachingProgressResponse{}, err
	}
	targetTerm := strings.TrimSpace(termID)
	if targetTerm == "" {
		targetTerm, _ = p.fetchCurrentTermID(ctx, client, claims.UpstreamToken)
	}
	q := url.Values{}
	if targetTerm != "" {
		q.Set("semester", targetTerm)
	}
	raw, err := p.postAPI(ctx, client, claims.UpstreamToken, "/student/teachingProgress", q)
	if err != nil {
		return model.TeachingProgressResponse{}, err
	}
	var env struct {
		Code      flexString `json:"code"`
		ErrorCode flexString `json:"errorCode"`
		Msg       string     `json:"Msg"`
		Data      []struct {
			Week         string     `json:"Week"`
			ProgressName string     `json:"ProgressName"`
			CurrentZc    flexString `json:"CurrentZc"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return model.TeachingProgressResponse{}, model.NewAPIError(http.StatusBadGateway, "UPSTREAM_ERROR", "Invalid teaching progress response", err)
	}
	if err := checkEnvelopeError(string(env.Code), string(env.ErrorCode), env.Msg); err != nil {
		return model.TeachingProgressResponse{}, err
	}
	items := make([]model.TeachingProgressItem, 0, len(env.Data))
	for _, d := range env.Data {
		items = append(items, model.TeachingProgressItem{
			Week:         d.Week,
			ProgressName: d.ProgressName,
			IsCurrent:    string(d.CurrentZc) == "1",
		})
	}
	return model.TeachingProgressResponse{TermID: targetTerm, Items: items}, nil
}

func (p *Provider) FetchAcademicWarnings(ctx context.Context, spec config.SchoolSpec, claims auth.SessionClaims) (model.AcademicWarningsResponse, error) {
	client, err := httpclient.New(spec.BaseURL)
	if err != nil {
		return model.AcademicWarningsResponse{}, err
	}
	raw, err := p.postAPI(ctx, client, claims.UpstreamToken, "/student/statueWaring", nil)
	if err != nil {
		return model.AcademicWarningsResponse{}, err
	}
	var env struct {
		Code      flexString `json:"code"`
		ErrorCode flexString `json:"errorCode"`
		Msg       string     `json:"Msg"`
		Current   struct {
			TermID string `json:"xnxq01id"`
		} `json:"dqxnxqdata"`
		Data []struct {
			ID          string `json:"warningId"`
			TermID      string `json:"semester"`
			MajorName   string `json:"majorName"`
			WarningName string `json:"warningName"`
			ResultName  string `json:"resultName"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return model.AcademicWarningsResponse{}, model.NewAPIError(http.StatusBadGateway, "UPSTREAM_ERROR", "Invalid academic warnings response", err)
	}
	if err := checkEnvelopeError(string(env.Code), string(env.ErrorCode), env.Msg); err != nil {
		return model.AcademicWarningsResponse{}, err
	}
	items := make([]model.AcademicWarningItem, 0, len(env.Data))
	for _, d := range env.Data {
		items = append(items, model.AcademicWarningItem{
			ID:          d.ID,
			TermID:      d.TermID,
			MajorName:   d.MajorName,
			WarningName: d.WarningName,
			ResultName:  d.ResultName,
		})
	}
	return model.AcademicWarningsResponse{CurrentTermID: env.Current.TermID, Items: items}, nil
}

func (p *Provider) FetchTextbooks(ctx context.Context, spec config.SchoolSpec, claims auth.SessionClaims, termID, query, course string) (model.TextbooksResponse, error) {
	client, err := httpclient.New(spec.BaseURL)
	if err != nil {
		return model.TextbooksResponse{}, err
	}
	targetTerm := strings.TrimSpace(termID)
	if targetTerm == "" {
		targetTerm, _ = p.fetchCurrentTermID(ctx, client, claims.UpstreamToken)
	}
	q := url.Values{}
	q.Set("semester", targetTerm)
	q.Set("nameOrAuthor", query)
	q.Set("courseName", course)
	raw, err := p.postAPI(ctx, client, claims.UpstreamToken, "/student/teachingMaterial", q)
	if err != nil {
		return model.TextbooksResponse{}, err
	}
	var env struct {
		Code      flexString `json:"code"`
		ErrorCode flexString `json:"errorCode"`
		Msg       string     `json:"Msg"`
		Data      []struct {
			CourseName   string     `json:"courseName"`
			CourseNature string     `json:"courseNature"`
			TextbookName string     `json:"teachingMaterialName"`
			Author       string     `json:"author"`
			ISBN         string     `json:"isbn"`
			Publisher    string     `json:"publishingHouse"`
			Edition      string     `json:"edition"`
			UnitPrice    flexString `json:"unitPrice"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return model.TextbooksResponse{}, model.NewAPIError(http.StatusBadGateway, "UPSTREAM_ERROR", "Invalid textbooks response", err)
	}
	if err := checkEnvelopeError(string(env.Code), string(env.ErrorCode), env.Msg); err != nil {
		return model.TextbooksResponse{}, err
	}
	items := make([]model.TextbookItem, 0, len(env.Data))
	for _, d := range env.Data {
		items = append(items, model.TextbookItem{
			CourseName:   d.CourseName,
			CourseNature: d.CourseNature,
			TextbookName: d.TextbookName,
			Author:       d.Author,
			ISBN:         d.ISBN,
			Publisher:    d.Publisher,
			Edition:      d.Edition,
			UnitPrice:    string(d.UnitPrice),
		})
	}
	return model.TextbooksResponse{TermID: targetTerm, Items: items}, nil
}

func (p *Provider) FetchClassroomMeta(ctx context.Context, spec config.SchoolSpec, claims auth.SessionClaims, campusID, termID string) (model.ClassroomMetaResponse, error) {
	client, err := httpclient.New(spec.BaseURL)
	if err != nil {
		return model.ClassroomMetaResponse{}, err
	}
	var (
		campuses   []model.NamedOption
		buildings  []model.NamedOption
		roomTypes  []model.NamedOption
		targetTerm = strings.TrimSpace(termID)
		startDate  string
		endDate    string
		campErr    error
		bldgErr    error
		rtErr      error
		dateErr    error
		wg         sync.WaitGroup
	)
	wg.Add(4)
	go func() {
		defer wg.Done()
		raw, err := p.postAPI(ctx, client, claims.UpstreamToken, "/campusList", nil)
		if err != nil {
			campErr = err
			return
		}
		var env struct {
			Code flexString `json:"code"`
			Msg  string     `json:"Msg"`
			Data []struct {
				ID   string `json:"campusId"`
				Name string `json:"campusName"`
			} `json:"data"`
		}
		if err := json.Unmarshal(raw, &env); err == nil {
			if cErr := checkEnvelopeError(string(env.Code), "", env.Msg); cErr != nil {
				campErr = cErr
				return
			}
			for _, d := range env.Data {
				campuses = append(campuses, model.NamedOption{ID: d.ID, Name: d.Name})
			}
		}
	}()
	go func() {
		defer wg.Done()
		q := url.Values{}
		if campusID != "" {
			q.Set("xqid", campusID)
		}
		raw, err := p.postAPI(ctx, client, claims.UpstreamToken, "/tchBuildingList", q)
		if err != nil {
			bldgErr = err
			return
		}
		var env struct {
			Code     flexString `json:"code"`
			Msg      string     `json:"Msg"`
			MsgLower string     `json:"msg"`
			Data     []struct {
				ID   string `json:"buildingId"`
				Name string `json:"buildingName"`
			} `json:"data"`
		}
		if err := json.Unmarshal(raw, &env); err == nil {
			if cErr := checkEnvelopeError(string(env.Code), "", firstNonEmpty(env.Msg, env.MsgLower)); cErr != nil {
				bldgErr = cErr
				return
			}
			for _, d := range env.Data {
				buildings = append(buildings, model.NamedOption{ID: d.ID, Name: d.Name})
			}
		}
	}()
	go func() {
		defer wg.Done()
		raw, err := p.postAPI(ctx, client, claims.UpstreamToken, "/resource/findZzd?zzd=jslx", nil)
		if err != nil {
			rtErr = err
			return
		}
		var env struct {
			Code     flexString `json:"code"`
			Msg      string     `json:"Msg"`
			MsgLower string     `json:"msg"`
			Data     []struct {
				Value string `json:"value"`
				Text  string `json:"text"`
			} `json:"data"`
		}
		if err := json.Unmarshal(raw, &env); err == nil {
			if cErr := checkEnvelopeError(string(env.Code), "", firstNonEmpty(env.Msg, env.MsgLower)); cErr != nil {
				rtErr = cErr
				return
			}
			for _, d := range env.Data {
				roomTypes = append(roomTypes, model.NamedOption{ID: d.Value, Name: d.Text})
			}
		}
	}()
	go func() {
		defer wg.Done()
		if targetTerm == "" {
			var tErr error
			targetTerm, tErr = p.fetchCurrentTermID(ctx, client, claims.UpstreamToken)
			if tErr != nil {
				dateErr = tErr
				if apiErr, ok := tErr.(*model.APIError); ok && apiErr.HTTPStatus == http.StatusUnauthorized {
					return
				}
			}
		}
		q := url.Values{}
		if targetTerm != "" {
			q.Set("semester", targetTerm)
		}
		raw, err := p.postAPI(ctx, client, claims.UpstreamToken, "/getGgjxzlDate", q)
		if err != nil {
			if dateErr == nil {
				dateErr = err
			}
			return
		}
		var env struct {
			Code     flexString `json:"code"`
			Msg      string     `json:"Msg"`
			MsgLower string     `json:"msg"`
			Data     []struct {
				Start string `json:"startDate"`
				End   string `json:"endDate"`
			} `json:"data"`
		}
		if err := json.Unmarshal(raw, &env); err == nil {
			if cErr := checkEnvelopeError(string(env.Code), "", firstNonEmpty(env.Msg, env.MsgLower)); cErr != nil {
				if dateErr == nil {
					dateErr = cErr
				}
				return
			}
			if len(env.Data) > 0 {
				startDate = strings.ReplaceAll(strings.TrimSpace(env.Data[0].Start), ",", "-")
				endDate = strings.ReplaceAll(strings.TrimSpace(env.Data[0].End), ",", "-")
			}
		}
	}()
	wg.Wait()

	if campErr != nil {
		return model.ClassroomMetaResponse{}, campErr
	}
	for _, gErr := range []error{bldgErr, rtErr, dateErr} {
		if apiErr, ok := gErr.(*model.APIError); ok && apiErr.HTTPStatus == http.StatusUnauthorized {
			return model.ClassroomMetaResponse{}, gErr
		}
	}
	return model.ClassroomMetaResponse{
		TermID:    targetTerm,
		StartDate: startDate,
		EndDate:   endDate,
		Campuses:  nonNilOptions(campuses),
		Buildings: nonNilOptions(buildings),
		RoomTypes: nonNilOptions(roomTypes),
		TimeSlots: append([]model.TimeSlot(nil), spec.TimeSlots...),
	}, nil
}

func (p *Provider) FetchIdleClassrooms(ctx context.Context, spec config.SchoolSpec, claims auth.SessionClaims, date, startNode, endNode, campusID, buildingID, roomType string) (model.IdleClassroomsResponse, error) {
	client, err := httpclient.New(spec.BaseURL)
	if err != nil {
		return model.IdleClassroomsResponse{}, err
	}
	sNode := padTwoDigits(startNode)
	eNode := padTwoDigits(endNode)
	q := url.Values{}
	q.Set("date", date)
	q.Set("nodeId", sNode+eNode)
	q.Set("campusId", campusID)
	q.Set("buildingId", buildingID)
	q.Set("jslx", roomType)

	raw, err := p.postAPI(ctx, client, claims.UpstreamToken, "/student/getIdleClassroom", q)
	if err != nil {
		return model.IdleClassroomsResponse{}, err
	}
	var env struct {
		Code      flexString `json:"code"`
		ErrorCode flexString `json:"errorCode"`
		Msg       string     `json:"Msg"`
		Data      []struct {
			Name       string     `json:"classroomname"`
			SeatNumber flexString `json:"seatnumber"`
			Floor      flexString `json:"lc"`
			Occupied   string     `json:"zyjc"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return model.IdleClassroomsResponse{}, model.NewAPIError(http.StatusBadGateway, "UPSTREAM_ERROR", "Invalid idle classrooms response", err)
	}
	if err := checkEnvelopeError(string(env.Code), string(env.ErrorCode), env.Msg); err != nil {
		return model.IdleClassroomsResponse{}, err
	}
	items := make([]model.IdleClassroomItem, 0, len(env.Data))
	for _, d := range env.Data {
		items = append(items, model.IdleClassroomItem{
			Name:             d.Name,
			SeatCount:        string(d.SeatNumber),
			Floor:            string(d.Floor),
			OccupiedSections: d.Occupied,
		})
	}
	return model.IdleClassroomsResponse{
		Date:       date,
		StartNode:  sNode,
		EndNode:    eNode,
		CampusID:   campusID,
		BuildingID: buildingID,
		RoomType:   roomType,
		Items:      items,
	}, nil
}

func padTwoDigits(v string) string {
	s := strings.TrimSpace(v)
	if n, err := strconv.Atoi(s); err == nil && n > 0 && n < 10 {
		return fmt.Sprintf("%02d", n)
	}
	return s
}

func nonNilOptions(in []model.NamedOption) []model.NamedOption {
	if in == nil {
		return []model.NamedOption{}
	}
	return in
}

func (p *Provider) postAPI(ctx context.Context, client *httpclient.Client, token, path string, query url.Values) ([]byte, error) {
	if strings.TrimSpace(token) == "" {
		return nil, model.NewAPIError(http.StatusUnauthorized, "SESSION_EXPIRED", "Missing upstream token", nil)
	}
	fullPath := path
	if len(query) > 0 {
		fullPath += "?" + query.Encode()
	}
	res, err := client.PostEmpty(ctx, fullPath, map[string]string{
		"Accept": "application/json",
		"token":  token,
	})
	if err != nil {
		return nil, err
	}
	if res.Status == http.StatusUnauthorized || res.Status == http.StatusForbidden {
		return nil, model.NewAPIError(http.StatusUnauthorized, "SESSION_EXPIRED", "Upstream rejected session token", nil)
	}
	if res.Status < 200 || res.Status >= 300 {
		return nil, model.NewAPIError(http.StatusBadGateway, "UPSTREAM_ERROR", "Upstream API returned unexpected HTTP status", nil)
	}
	return res.Bytes, nil
}

func selectTargetTerms(resp model.TermsResponse, termID, scope string) []string {
	if strings.EqualFold(strings.TrimSpace(scope), "all") {
		out := make([]string, 0, len(resp.Terms))
		for _, t := range resp.Terms {
			out = append(out, t.TermID)
		}
		return out
	}
	target := strings.TrimSpace(termID)
	if target == "" {
		target = resp.CurrentTermID
	}
	if target == "" && len(resp.Terms) > 0 {
		target = resp.Terms[0].TermID
	}
	if target == "" {
		return nil
	}
	return []string{target}
}

func normalizeTermMetas(items []rawXnxq) []model.TermMeta {
	seen := map[string]bool{}
	out := make([]model.TermMeta, 0, len(items))
	for _, it := range items {
		id := strings.TrimSpace(it.ID)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, model.TermMeta{
			TermID: id,
			Name:   firstNonEmpty(strings.TrimSpace(it.Name), id),
		})
	}
	sort.SliceStable(out, func(i, j int) bool {
		return config.SemesterSortKey(out[i].TermID) > config.SemesterSortKey(out[j].TermID)
	})
	return out
}

func checkEnvelopeError(code, errorCode, msg string) error {
	if code == "1" && errorCode != "fail" {
		return nil
	}
	if isSessionExpiredMsg(msg) {
		return model.NewAPIError(http.StatusUnauthorized, "SESSION_EXPIRED", firstNonEmpty(msg, "Upstream session expired"), nil)
	}
	if strings.Contains(msg, "锁定") || strings.Contains(msg, "禁用") {
		return model.NewAPIError(http.StatusForbidden, "ACCOUNT_LOCKED", msg, nil)
	}
	if isCredentialError(msg) {
		return model.NewAPIError(http.StatusUnauthorized, "INVALID_CREDENTIALS", msg, nil)
	}
	if code == "" && errorCode == "" && strings.TrimSpace(msg) == "" {
		return nil
	}
	return model.NewAPIError(http.StatusBadGateway, "UPSTREAM_ERROR", firstNonEmpty(msg, "Upstream API returned failure"), nil)
}

func isCredentialError(msg string) bool {
	return strings.Contains(msg, "密码") ||
		strings.Contains(msg, "账号") ||
		strings.Contains(msg, "帐号") ||
		strings.Contains(msg, "用户名") ||
		strings.Contains(msg, "不存在")
}

func isSessionExpiredMsg(msg string) bool {
	lower := strings.ToLower(msg)
	return strings.Contains(lower, "token") || strings.Contains(msg, "登录") || strings.Contains(msg, "失效") || strings.Contains(msg, "过期") || strings.Contains(msg, "认证")
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func anyToString(v any) string {
	if v == nil {
		return ""
	}
	return strings.TrimSpace(fmt.Sprint(v))
}

func lookupAny(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := m[k]; ok && v != nil {
			if s := strings.TrimSpace(fmt.Sprint(v)); s != "" {
				return s
			}
		}
	}
	return ""
}
