package qzjsxsd

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"

	"golang.org/x/net/html"

	"xykcb-server/internal/auth"
	"xykcb-server/internal/cache"
	"xykcb-server/internal/config"
	"xykcb-server/internal/httpclient"
	"xykcb-server/internal/model"
	"xykcb-server/internal/parser"
)

const (
	scheduleRequestInterval = 800 * time.Millisecond
	calendarBoundsTTL       = 6 * time.Hour
	classroomFormMetaTTL    = 30 * time.Minute
	currentTermTTL          = 15 * time.Minute
	homeWeekMaxTTL          = 15 * time.Minute
)

var (
	reTermCode     = regexp.MustCompile(`^[0-9]{4}-[0-9]{4}-[123]$`)
	reDivider      = regexp.MustCompile(`(?is)(?:</?br\s*/?>\s*)?-{5,}(?:\s*</?br\s*/?>)?`)
	reTrailingType = regexp.MustCompile(`[\s\x{00a0}]+[OPop]$`)
	rePrefixCode   = regexp.MustCompile(`^通知单编号[:：]?`)
	reBrackets     = regexp.MustCompile(`【.*?】`)
	reParenSection = regexp.MustCompile(`[(（]\s*([0-9,，、;；\-\s]+?)\s*小?节?\s*[)）]`)
	reDirectSec    = regexp.MustCompile(`^(?:第)?\s*([0-9,，、;；\-\s]+?)\s*(?:小?节)?$`)
	rePeriodPrefix = regexp.MustCompile(`^(?:上午|下午|晚上|中午|早自习|晚自习|第?[一二三四五六七八九十\d]+[大小]?节)`)
	reVarZc        = regexp.MustCompile(`\bvar\s+zc\s*=\s*["']?(\d+)["']?\s*;`)
	reRemarkEntry  = regexp.MustCompile(`^(.*?)\s+([^\s]+)\s+((?:第?\s*[0-9,\-、~～]+(?:\s*周)?(?:\([单双周]+\))?(?:[,，、;；]\s*)?)+)$`)
)

type calendarBounds struct {
	StartDate string
	EndDate   string
	MaxWeeks  int
}

type classroomFormMeta struct {
	Campuses     []model.NamedOption
	AllTerms     []model.TermMeta
	SelectedTerm string
	KbjcmsID     string
}

type homeWeekInfo struct {
	CurrentWeek int
	TotalWeeks  int
}

// Provider implements Qiangzhi PC /Logon.do + /jsxsd/ HTML protocol (used by HYNU & USC).
type Provider struct {
	codec          *auth.Codec
	calCache       *cache.TTLCache[calendarBounds]
	classFormCache *cache.TTLCache[classroomFormMeta]
	termCache      *cache.TTLCache[string]
	homeWeekCache  *cache.TTLCache[homeWeekInfo]
}

// New creates a qzjsxsd provider instance.
func New(codec *auth.Codec) *Provider {
	return &Provider{
		codec:          codec,
		calCache:       cache.New[calendarBounds](128),
		classFormCache: cache.New[classroomFormMeta](64),
		termCache:      cache.New[string](64),
		homeWeekCache:  cache.New[homeWeekInfo](64),
	}
}

func (p *Provider) setCachedCurrentTerm(baseURL, termID string) {
	tid := strings.TrimSpace(termID)
	if tid == "" {
		return
	}
	baseKey := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	p.termCache.Set("curTerm|"+baseKey, tid, currentTermTTL)
}

func (p *Provider) getCachedCurrentTerm(ctx context.Context, baseURL string) (string, bool) {
	baseKey := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	return p.termCache.GetWithContext(ctx, "curTerm|"+baseKey)
}

func (p *Provider) getHomeCurrentWeek(ctx context.Context, client *httpclient.Client, spec config.SchoolSpec) (homeWeekInfo, error) {
	key := "homeWeek|" + strings.TrimRight(strings.TrimSpace(spec.BaseURL), "/")
	ttl := cache.UntilNextShanghaiMidnight(time.Now(), homeWeekMaxTTL)
	return p.homeWeekCache.GetOrFetch(ctx, key, ttl, func(fetchCtx context.Context) (homeWeekInfo, error) {
		cw, tw, err := p.fetchHomeCurrentWeek(fetchCtx, client)
		if err != nil {
			return homeWeekInfo{}, err
		}
		if cw == 0 && tw == 0 {
			return homeWeekInfo{}, errors.New("empty home week info")
		}
		return homeWeekInfo{CurrentWeek: cw, TotalWeeks: tw}, nil
	})
}

// EncodeSessionLogin reproduces Qiangzhi's loginajax() scode#sxh interleaving algorithm
// using UTF-16 code units to match browser JavaScript String semantics.
func EncodeSessionLogin(account, password, sessStr string) (string, error) {
	parts := strings.SplitN(strings.TrimSpace(sessStr), "#", 2)
	if len(parts) != 2 {
		return "", model.NewAPIError(http.StatusBadGateway, "UPSTREAM_ERROR", "Invalid session challenge format from school login endpoint", nil)
	}
	scodeStr, sxh := parts[0], parts[1]
	if scodeStr == "" || len(sxh) < 20 {
		return "", model.NewAPIError(http.StatusBadGateway, "UPSTREAM_ERROR", "Empty session challenge values from school login endpoint", nil)
	}
	codeUnits := utf16.Encode([]rune(account + "%%%" + password))
	scodeUnits := utf16.Encode([]rune(scodeStr))

	out := make([]uint16, 0, len(codeUnits)+len(scodeUnits))
	for i := 0; i < len(codeUnits); i++ {
		if i < 20 {
			n := int(sxh[i] - '0')
			if n < 0 || n > 9 || n > len(scodeUnits) {
				return "", model.NewAPIError(http.StatusBadGateway, "UPSTREAM_ERROR", "Malformed session challenge offsets", nil)
			}
			out = append(out, codeUnits[i])
			out = append(out, scodeUnits[:n]...)
			scodeUnits = scodeUnits[n:]
		} else {
			out = append(out, codeUnits[i:]...)
			break
		}
	}
	return string(utf16.Decode(out)), nil
}

func (p *Provider) FetchCaptcha(ctx context.Context, spec config.SchoolSpec) (model.CaptchaChallenge, error) {
	if !spec.RequiresCaptcha || spec.CaptchaPath == "" {
		return model.CaptchaChallenge{}, model.NewAPIError(http.StatusBadRequest, "BAD_REQUEST", "This school does not use captcha verification", nil)
	}
	client, err := httpclient.New(spec.BaseURL)
	if err != nil {
		return model.CaptchaChallenge{}, err
	}
	return p.fetchCaptchaWithClient(ctx, client, spec)
}

func (p *Provider) fetchCaptchaWithClient(ctx context.Context, client *httpclient.Client, spec config.SchoolSpec) (model.CaptchaChallenge, error) {
	res, err := client.Get(ctx, spec.CaptchaPath, map[string]string{
		"Accept": "image/avif,image/webp,image/apng,image/*,*/*;q=0.8",
	})
	if err != nil {
		return model.CaptchaChallenge{}, err
	}
	if res.Status < 200 || res.Status >= 300 {
		return model.CaptchaChallenge{}, model.NewAPIError(http.StatusBadGateway, "UPSTREAM_ERROR", "Upstream captcha endpoint returned unexpected HTTP status", nil)
	}
	if len(res.Bytes) == 0 {
		return model.CaptchaChallenge{}, model.NewAPIError(http.StatusBadGateway, "UPSTREAM_ERROR", "Upstream returned empty captcha image", nil)
	}
	mediaType := detectImageMIME(res.ContentType, res.Bytes)
	if !strings.HasPrefix(mediaType, "image/") {
		return model.CaptchaChallenge{}, model.NewAPIError(http.StatusBadGateway, "UPSTREAM_ERROR", "Upstream captcha endpoint did not return an image", nil)
	}
	token, exp, err := p.codec.SealChallenge(spec.ID, client.ExportCookies())
	if err != nil {
		return model.CaptchaChallenge{}, model.NewAPIError(http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to seal captcha challenge token", err)
	}
	return model.CaptchaChallenge{
		ChallengeToken: token,
		ImageDataURL:   "data:" + mediaType + ";base64," + base64.StdEncoding.EncodeToString(res.Bytes),
		ExpiresAt:      exp,
	}, nil
}

func (p *Provider) Login(ctx context.Context, spec config.SchoolSpec, req model.LoginRequest) (auth.SessionClaims, *model.UserProfile, error) {
	client, err := httpclient.New(spec.BaseURL)
	if err != nil {
		return auth.SessionClaims{}, nil, err
	}

	if spec.RequiresCaptcha {
		if req.Captcha == nil || strings.TrimSpace(req.Captcha.Token) == "" || strings.TrimSpace(req.Captcha.Code) == "" {
			ch, chErr := p.fetchCaptchaWithClient(ctx, client, spec)
			if chErr != nil {
				return auth.SessionClaims{}, nil, chErr
			}
			apiErr := model.NewAPIError(http.StatusPreconditionRequired, "CAPTCHA_REQUIRED", "Captcha verification is required to log in", nil)
			apiErr.Data = ch
			return auth.SessionClaims{}, nil, apiErr
		}
		chClaims, err := p.codec.OpenChallenge(req.Captcha.Token, spec.ID)
		if err != nil {
			return auth.SessionClaims{}, nil, err
		}
		client.ImportCookies(chClaims.Cookies)
	}

	fields := url.Values{}
	fields.Set("userAccount", req.Account)
	if spec.EncodedLogin {
		sessRes, err := client.PostForm(ctx, "/Logon.do?method=logon&flag=sess", url.Values{}, map[string]string{
			"X-Requested-With": "XMLHttpRequest",
		})
		if err != nil {
			return auth.SessionClaims{}, nil, err
		}
		if sessRes.Status == http.StatusUnauthorized {
			return auth.SessionClaims{}, nil, model.NewAPIError(http.StatusUnauthorized, "SESSION_EXPIRED", "Upstream school session expired", nil)
		}
		if sessRes.Status < 200 || sessRes.Status >= 300 {
			return auth.SessionClaims{}, nil, model.NewAPIError(http.StatusBadGateway, "UPSTREAM_ERROR", "Upstream login session handshake returned unexpected HTTP status", nil)
		}
		if strings.TrimSpace(sessRes.Text()) == "no" {
			return auth.SessionClaims{}, nil, model.NewAPIError(http.StatusBadGateway, "UPSTREAM_ERROR", "Upstream refused login session handshake", nil)
		}
		encoded, err := EncodeSessionLogin(req.Account, req.Password, sessRes.Text())
		if err != nil {
			return auth.SessionClaims{}, nil, err
		}
		fields.Set("userPassword", "")
		fields.Set("encoded", encoded)
	} else {
		// Captured from http://jwzx.usc.edu.cn:8924/ where loginajax() is commented out.
		fields.Set("userPassword", req.Password)
		fields.Set("encoded", "")
	}
	if spec.RequiresCaptcha && req.Captcha != nil {
		fields.Set("RANDOMCODE", strings.TrimSpace(req.Captcha.Code))
	}

	res, err := client.PostForm(ctx, spec.LoginPath, fields, nil)
	if err != nil {
		return auth.SessionClaims{}, nil, err
	}
	if res.Status == http.StatusUnauthorized {
		return auth.SessionClaims{}, nil, model.NewAPIError(http.StatusUnauthorized, "INVALID_CREDENTIALS", "Upstream login endpoint rejected credentials", nil)
	}
	if res.Status < 200 || res.Status >= 300 {
		return auth.SessionClaims{}, nil, model.NewAPIError(http.StatusBadGateway, "UPSTREAM_ERROR", "Upstream login endpoint returned unexpected HTTP status", nil)
	}

	doc, parseErr := html.Parse(bytes.NewReader(res.Bytes))
	showMsg := ""
	if parseErr == nil {
		if msgNode := parser.FindElementByID(doc, "", "showMsg"); msgNode != nil {
			showMsg = parser.TextContent(msgNode)
		}
	}

	if strings.Contains(showMsg, "验证码") {
		apiErr := model.NewAPIError(http.StatusUnauthorized, "INVALID_CAPTCHA", "Invalid captcha code", nil)
		if freshClient, cErr := httpclient.New(spec.BaseURL); cErr == nil {
			if ch, chErr := p.fetchCaptchaWithClient(ctx, freshClient, spec); chErr == nil {
				apiErr.Data = ch
			}
		}
		return auth.SessionClaims{}, nil, apiErr
	}
	if isLockedMessage(showMsg) {
		return auth.SessionClaims{}, nil, model.NewAPIError(http.StatusForbidden, "ACCOUNT_LOCKED", showMsg, nil)
	}
	if isCredentialMessage(showMsg) {
		return auth.SessionClaims{}, nil, model.NewAPIError(http.StatusUnauthorized, "INVALID_CREDENTIALS", showMsg, nil)
	}
	if isLoginPage(res.URL, doc, res.Bytes) {
		if showMsg != "" {
			return auth.SessionClaims{}, nil, model.NewAPIError(http.StatusUnauthorized, "INVALID_CREDENTIALS", showMsg, nil)
		}
		return auth.SessionClaims{}, nil, model.NewAPIError(http.StatusUnauthorized, "INVALID_CREDENTIALS", "Login was not accepted by upstream school portal", nil)
	}

	cookies := client.ExportCookies()
	if len(cookies) == 0 {
		return auth.SessionClaims{}, nil, model.NewAPIError(http.StatusBadGateway, "UPSTREAM_ERROR", "Upstream login succeeded without setting session cookies", nil)
	}
	claims := auth.SessionClaims{
		School:  spec.ID,
		Account: req.Account,
		Cookies: cookies,
	}
	profile := &model.UserProfile{
		School:    spec.ID,
		StudentID: req.Account,
	}
	if !req.SkipProfile && spec.HasCapability("profile") {
		if fetched, pErr := p.fetchProfileWithClient(ctx, client, spec, req.Account); pErr == nil {
			profile = &fetched
		}
	}
	return claims, profile, nil
}

func (p *Provider) FetchTerms(ctx context.Context, spec config.SchoolSpec, claims auth.SessionClaims) (model.TermsResponse, error) {
	client, err := restoreClient(spec, claims)
	if err != nil {
		return model.TermsResponse{}, err
	}
	return p.fetchTermsWithClient(ctx, client, spec)
}

func (p *Provider) fetchTermsWithClient(ctx context.Context, client *httpclient.Client, spec config.SchoolSpec) (model.TermsResponse, error) {
	_, doc, err := p.fetchSchedulePage(ctx, client, spec, "", "")
	if err != nil {
		return model.TermsResponse{}, err
	}
	terms, selected := extractTermOptions(doc, spec)
	if terms == nil {
		terms = []model.TermMeta{}
	}
	p.setCachedCurrentTerm(spec.BaseURL, selected)
	return model.TermsResponse{
		CurrentTermID: selected,
		Terms:         terms,
	}, nil
}

func (p *Provider) FetchSchedule(ctx context.Context, spec config.SchoolSpec, claims auth.SessionClaims, termID, scope string) (model.ScheduleResponse, error) {
	client, err := restoreClient(spec, claims)
	if err != nil {
		return model.ScheduleResponse{}, err
	}

	reqTerm := strings.TrimSpace(termID)
	firstHTML, firstDoc, err := p.fetchSchedulePage(ctx, client, spec, reqTerm, "")
	if err != nil {
		return model.ScheduleResponse{}, err
	}
	lastSchedAt := time.Now()

	available, selected := extractTermOptions(firstDoc, spec)
	if available == nil {
		available = []model.TermMeta{}
	}
	baseKey := strings.TrimRight(strings.TrimSpace(spec.BaseURL), "/")
	if reqTerm == "" {
		p.setCachedCurrentTerm(spec.BaseURL, selected)
		if cached, ok := p.classFormCache.Get("cform|" + baseKey); ok && selected != "" && cached.SelectedTerm != selected {
			p.classFormCache.Delete("cform|" + baseKey)
		}
	}
	modeID := selectedOptionValue(firstDoc, "kbjcmsid")
	firstTermID := firstNonEmpty(reqTerm, selected)
	activeTerm := reqTerm
	if activeTerm == "" {
		activeTerm = selected
	}
	if activeTerm == "" && len(available) > 0 {
		activeTerm = available[0].TermID
	}

	fetchAll := strings.EqualFold(strings.TrimSpace(scope), "all")
	minSortKey := 0
	if fetchAll {
		enrollYear := extractEnrollmentYear("", claims.Account)
		if enrollYear == 0 && spec.HasCapability("profile") {
			if _, yr, pErr := p.fetchProfileWithEnrollYear(ctx, client, spec, claims.Account); pErr == nil {
				enrollYear = extractEnrollmentYear(yr, claims.Account)
			} else if isUnauthorizedErr(pErr) {
				return model.ScheduleResponse{}, pErr
			}
		}
		if enrollYear > 0 {
			minTerm := fmt.Sprintf("%04d-%04d-1", enrollYear-1, enrollYear)
			minSortKey = config.SemesterSortKey(minTerm)
		}
	}

	targetTerms := []string{}
	if fetchAll {
		for _, t := range available {
			sortKey := config.SemesterSortKey(t.TermID)
			if selected != "" && reqTerm == "" && sortKey > config.SemesterSortKey(selected) {
				continue
			}
			if minSortKey > 0 && sortKey < minSortKey {
				continue
			}
			targetTerms = append(targetTerms, t.TermID)
		}
		if len(targetTerms) == 0 && activeTerm != "" {
			targetTerms = append(targetTerms, activeTerm)
		}
	} else if activeTerm != "" {
		targetTerms = append(targetTerms, activeTerm)
	}

	termNames := make(map[string]string, len(available))
	for _, t := range available {
		termNames[t.TermID] = t.Name
	}

	firstCurWeek := extractCurrentWeek(firstDoc, firstHTML)
	homeCurWeek, homeTotalWeeks := 0, 0
	if reqTerm == "" {
		if firstCurWeek > 0 {
			p.homeWeekCache.Set("homeWeek|"+baseKey, homeWeekInfo{
				CurrentWeek: firstCurWeek,
				TotalWeeks:  spec.DefaultWeeks,
			}, cache.UntilNextShanghaiMidnight(time.Now(), homeWeekMaxTTL))
		} else if spec.HasCapability("teaching_progress") {
			hw, hwErr := p.getHomeCurrentWeek(ctx, client, spec)
			if isUnauthorizedErr(hwErr) {
				return model.ScheduleResponse{}, hwErr
			}
			homeCurWeek = hw.CurrentWeek
			homeTotalWeeks = hw.TotalWeeks
		}
	}

	todayUTC, _ := time.Parse("2006-01-02", time.Now().In(shanghaiLoc).Format("2006-01-02"))
	termConfigs := make([]model.TermConfig, 0, len(targetTerms))
	allCourses := make([]model.CourseItem, 0)
	allUnscheduled := make([]model.UnscheduledCourse, 0)

	for _, tid := range targetTerms {
		doc := firstDoc
		rawTermHTML := firstHTML
		if tid != firstTermID {
			if err := sleepWithContext(ctx, scheduleRequestInterval-time.Since(lastSchedAt)); err != nil {
				return model.ScheduleResponse{}, model.NewAPIError(http.StatusGatewayTimeout, "UPSTREAM_TIMEOUT", "Schedule fetch canceled", err)
			}
			termHTML, parsedDoc, err := p.fetchSchedulePage(ctx, client, spec, tid, modeID)
			lastSchedAt = time.Now()
			if err != nil {
				if fetchAll && len(targetTerms) > 1 {
					if isUnauthorizedErr(err) || httpclient.IsRateLimitedError(err) {
						return model.ScheduleResponse{}, err
					}
					continue
				}
				return model.ScheduleResponse{}, err
			}
			doc = parsedDoc
			rawTermHTML = termHTML
		}

		courses, pErr := ParseScheduleTableDOM(doc, spec, tid)
		if pErr != nil {
			if fetchAll && len(targetTerms) > 1 {
				continue
			}
			return model.ScheduleResponse{}, pErr
		}
		courses = mergeAdjacentCourses(courses)
		unscheduled := ParseRemarkCoursesDOM(doc, spec, tid)

		if fetchAll && tid != activeTerm && tid != firstTermID && len(courses) == 0 && len(unscheduled) == 0 {
			continue
		}

		startDate := ""
		endDate := ""
		calWeeks := 0
		bounds, cErr := p.fetchCalendarBounds(ctx, client, spec, tid)
		if cErr != nil {
			if isUnauthorizedErr(cErr) {
				return model.ScheduleResponse{}, cErr
			}
		} else {
			startDate = bounds.StartDate
			endDate = bounds.EndDate
			calWeeks = bounds.MaxWeeks
		}

		if fetchAll && len(targetTerms) > 1 && len(courses) == 0 && len(unscheduled) == 0 && startDate == "" {
			continue
		}

		currentWeek := 0
		baseWeeks := spec.DefaultWeeks
		if calWeeks > baseWeeks {
			baseWeeks = calWeeks
		}
		isCurrentSelected := reqTerm == "" && (tid == selected || tid == activeTerm)
		if isCurrentSelected {
			if tid == firstTermID {
				currentWeek = firstCurWeek
			} else {
				currentWeek = extractCurrentWeek(doc, rawTermHTML)
			}
			if currentWeek == 0 && homeCurWeek > 0 {
				currentWeek = homeCurWeek
			}
			if homeTotalWeeks > baseWeeks {
				baseWeeks = homeTotalWeeks
			}
		} else if startDate != "" {
			if wk, ok := weekOfDateInTerm(todayUTC, startDate, endDate, maxInt(calWeeks, baseWeeks), spec.DefaultSunday0); ok {
				currentWeek = wk
			}
		}

		slots := append([]model.TimeSlot(nil), spec.TimeSlots...)
		applySlotClockTimes(courses, slots)
		termConfigs = append(termConfigs, model.TermConfig{
			TermID:            tid,
			Name:              firstNonEmpty(termNames[tid], tid),
			StartDate:         normalizeTermStartDate(startDate, spec.DefaultSunday0),
			WeekStartDay:      spec.WeekStartDay(),
			CurrentWeek:       currentWeek,
			TotalWeeks:        parser.MaxWeek(courses, baseWeeks),
			TimeSlots:         slots,
			MergeableSections: spec.PrecomputedMergeableSections(),
		})
		allCourses = append(allCourses, courses...)
		allUnscheduled = append(allUnscheduled, unscheduled...)
	}

	return model.ScheduleResponse{
		CurrentTermID:      firstNonEmpty(selected, activeTerm),
		ActiveTermID:       activeTerm,
		Terms:              termConfigs,
		Available:          available,
		Courses:            parser.DeduplicateAndSortCourses(allCourses),
		UnscheduledCourses: allUnscheduled,
	}, nil
}

func applySlotClockTimes(courses []model.CourseItem, slots []model.TimeSlot) {
	if len(courses) == 0 || len(slots) == 0 {
		return
	}
	bySec := make(map[int]model.TimeSlot, len(slots))
	for _, s := range slots {
		bySec[s.Section] = s
	}
	for i := range courses {
		if len(courses[i].Sections) == 0 {
			continue
		}
		if courses[i].StartTime == "" {
			if st, ok := bySec[courses[i].Sections[0]]; ok {
				courses[i].StartTime = st.Start
			}
		}
		if courses[i].EndTime == "" {
			if et, ok := bySec[courses[i].Sections[len(courses[i].Sections)-1]]; ok {
				courses[i].EndTime = et.End
			}
		}
	}
}

func normalizeTermStartDate(startStr string, sundayFirst bool) string {
	if !sundayFirst || startStr == "" {
		return startStr
	}
	dt, err := time.Parse("2006-01-02", startStr)
	if err != nil {
		return startStr
	}
	if dt.Weekday() == time.Monday {
		return dt.AddDate(0, 0, -1).Format("2006-01-02")
	}
	return startStr
}

func weekOfDateInTerm(targetDate time.Time, startStr, endStr string, totalWeeks int, sundayFirst bool) (int, bool) {
	if startStr == "" {
		return 0, false
	}
	startDT, err := time.Parse("2006-01-02", startStr)
	if err != nil {
		return 0, false
	}
	origin := startDT
	if sundayFirst && startDT.Weekday() == time.Monday {
		origin = startDT.AddDate(0, 0, -1)
	}
	var endDT time.Time
	if endStr != "" {
		endDT, _ = time.Parse("2006-01-02", endStr)
	}
	if totalWeeks > 0 {
		calcEnd := origin.AddDate(0, 0, totalWeeks*7-1)
		if endDT.IsZero() || calcEnd.After(endDT) {
			endDT = calcEnd
		}
	}
	if targetDate.Before(origin) || (!endDT.IsZero() && targetDate.After(endDT)) {
		return 0, false
	}
	diffDays := int(targetDate.Sub(origin).Hours() / 24)
	return diffDays/7 + 1, true
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func extractEnrollmentYear(grade, account string) int {
	for _, cand := range []string{grade, account} {
		if len(cand) >= 4 {
			if y, err := strconv.Atoi(cand[:4]); err == nil && y >= 2000 && y <= 2100 {
				return y
			}
		}
	}
	return 0
}

func restoreClient(spec config.SchoolSpec, claims auth.SessionClaims) (*httpclient.Client, error) {
	if len(claims.Cookies) == 0 {
		return nil, model.NewAPIError(http.StatusUnauthorized, "SESSION_EXPIRED", "Session token contains no upstream cookies", nil)
	}
	client, err := httpclient.New(spec.BaseURL)
	if err != nil {
		return nil, err
	}
	client.ImportCookies(claims.Cookies)
	return client, nil
}

func (p *Provider) fetchSchedulePage(ctx context.Context, client *httpclient.Client, spec config.SchoolSpec, termID, modeID string) ([]byte, *html.Node, error) {
	fields := url.Values{}
	fields.Set("zc", "")
	fields.Set("sfFD", "1")
	fields.Set("wkbkc", "1")
	if termID != "" {
		fields.Set("xnxq01id", termID)
	}
	if modeID != "" {
		fields.Set("kbjcmsid", modeID)
	}
	res, err := client.PostForm(ctx, spec.SchedulePath, fields, nil)
	if err != nil {
		return nil, nil, err
	}
	if res.Status == http.StatusUnauthorized {
		return nil, nil, model.NewAPIError(http.StatusUnauthorized, "SESSION_EXPIRED", "Upstream school session expired", nil)
	}
	if res.Status < 200 || res.Status >= 300 {
		return nil, nil, model.NewAPIError(http.StatusBadGateway, "UPSTREAM_ERROR", "Upstream schedule endpoint returned unexpected HTTP status", nil)
	}
	doc, parseErr := html.Parse(bytes.NewReader(res.Bytes))
	if parseErr != nil {
		return nil, nil, model.NewAPIError(http.StatusBadGateway, "UPSTREAM_ERROR", "Failed to parse schedule page HTML", parseErr)
	}
	if isLoginPage(res.URL, doc, res.Bytes) {
		return nil, nil, model.NewAPIError(http.StatusUnauthorized, "SESSION_EXPIRED", "Upstream school session expired", nil)
	}
	if bytes.Contains(res.Bytes, []byte("操作系统过于频繁")) {
		return nil, nil, model.NewAPIError(http.StatusTooManyRequests, "RATE_LIMITED", "Upstream school portal rate-limited the request", nil)
	}
	return res.Bytes, doc, nil
}

func (p *Provider) fetchCalendarBounds(ctx context.Context, client *httpclient.Client, spec config.SchoolSpec, termID string) (calendarBounds, error) {
	tid := strings.TrimSpace(termID)
	key := "cal|" + strings.TrimRight(strings.TrimSpace(spec.BaseURL), "/") + "|" + tid
	return p.calCache.GetOrFetch(ctx, key, calendarBoundsTTL, func(fetchCtx context.Context) (calendarBounds, error) {
		fields := url.Values{}
		fields.Set("xnxq01id", tid)
		res, err := client.PostForm(fetchCtx, spec.CalendarPath, fields, nil)
		if err != nil {
			return calendarBounds{}, err
		}
		if res.Status == http.StatusUnauthorized {
			return calendarBounds{}, model.NewAPIError(http.StatusUnauthorized, "SESSION_EXPIRED", "Upstream school session expired", nil)
		}
		if res.Status < 200 || res.Status >= 300 {
			return calendarBounds{}, model.NewAPIError(http.StatusBadGateway, "UPSTREAM_ERROR", "Upstream calendar endpoint returned unexpected HTTP status", nil)
		}
		calDoc, parseErr := html.Parse(bytes.NewReader(res.Bytes))
		if parseErr != nil {
			return calendarBounds{}, model.NewAPIError(http.StatusBadGateway, "UPSTREAM_ERROR", "Failed to parse calendar HTML", parseErr)
		}
		if isLoginPage(res.URL, calDoc, res.Bytes) {
			return calendarBounds{}, model.NewAPIError(http.StatusUnauthorized, "SESSION_EXPIRED", "Upstream school session expired", nil)
		}
		startDate, endDate, maxWeeks := parser.CalendarBoundsFromDOM(calDoc, spec.DefaultSunday0)
		if startDate == "" && maxWeeks == 0 {
			return calendarBounds{}, errors.New("empty calendar bounds")
		}
		return calendarBounds{
			StartDate: startDate,
			EndDate:   endDate,
			MaxWeeks:  maxWeeks,
		}, nil
	})
}

type headerCol struct {
	index   int
	weekday int
}

type weekdayHeader struct {
	rowIdx    int
	cellCount int
	cols      []headerCol
}

// ParseScheduleTableDOM parses a Qiangzhi /jsxsd/xskb/xskb_list.do HTML document using DOM nodes.
func ParseScheduleTableDOM(doc *html.Node, spec config.SchoolSpec, termID string) ([]model.CourseItem, error) {
	table := findScheduleTable(doc, spec)
	if table == nil {
		return nil, model.NewAPIError(http.StatusBadGateway, "UPSTREAM_ERROR", "Schedule table not found in school HTML", nil)
	}

	rows := parser.TableRows(table)
	if len(rows) < 2 {
		return []model.CourseItem{}, nil
	}

	header := findWeekdayHeader(rows)
	dayCount := 7
	if header != nil && len(header.cols) > 0 {
		dayCount = len(header.cols)
	}

	courses := make([]model.CourseItem, 0)
	dataRowIdx := 0

	for rowIdx, row := range rows {
		if header != nil && rowIdx == header.rowIdx {
			continue
		}
		rowCells := parser.DirectChildren(row, "th", "td")
		tds := parser.DirectChildren(row, "td")
		if len(tds) == 0 {
			continue
		}
		if countUniqueWeekdays(rowCells) >= 5 {
			continue
		}
		if len(tds) < dayCount-1 && len(parser.FindElements(row, "div", "kbcontent")) == 0 {
			continue
		}

		type dayCell struct {
			cell    *html.Node
			weekday int
		}
		var leading []*html.Node
		var entries []dayCell

		if header != nil && len(rowCells) == header.cellCount {
			if len(header.cols) > 0 && header.cols[0].index > 0 {
				leading = rowCells[:header.cols[0].index]
			}
			for _, col := range header.cols {
				entries = append(entries, dayCell{
					cell:    rowCells[col.index],
					weekday: col.weekday,
				})
			}
		} else {
			trailingCols := 0
			if header != nil && len(header.cols) > 0 {
				trailingCols = header.cellCount - 1 - header.cols[len(header.cols)-1].index
				if trailingCols < 0 {
					trailingCols = 0
				}
			}
			usableTDs := tds
			if trailingCols > 0 && len(usableTDs) > dayCount && trailingCols <= len(usableTDs)-dayCount {
				usableTDs = usableTDs[:len(usableTDs)-trailingCols]
			}
			leadCells, dayTDs := splitDayCells(rowCells, usableTDs, dayCount)
			leading = leadCells
			for idx, cell := range dayTDs {
				wd := 0
				if header != nil && idx < len(header.cols) {
					wd = header.cols[idx].weekday
				} else {
					wd = defaultWeekdayForIndex(idx, spec.DefaultSunday0)
				}
				if wd >= 1 && wd <= 7 {
					entries = append(entries, dayCell{cell: cell, weekday: wd})
				}
			}
		}

		fallbackSections := parseRowFallbackSections(leading, dataRowIdx)
		dataRowIdx++

		for _, entry := range entries {
			if entry.weekday < 1 || entry.weekday > 7 {
				continue
			}
			blocks := parser.FindElements(entry.cell, "div", "kbcontent")
			for _, block := range blocks {
				blockText := parser.TextContent(block)
				if blockText == "" {
					continue
				}
				if !strings.Contains(blockText, "-----") {
					if c, ok := parseCourseNode(block, termID, entry.weekday, fallbackSections); ok {
						courses = append(courses, c)
					}
					continue
				}
				inner := innerHTML(block)
				for _, chunkHTML := range reDivider.Split(inner, -1) {
					if c, ok := parseCourseChunkHTML(chunkHTML, termID, entry.weekday, fallbackSections); ok {
						courses = append(courses, c)
					}
				}
			}
		}
	}

	return courses, nil
}

// ParseRemarkCoursesDOM extracts the bottom 备注 row of Qiangzhi schedule tables
// and enriches unscheduled courses with any #dataTables (无课表课程) metadata.
func ParseRemarkCoursesDOM(doc *html.Node, spec config.SchoolSpec, termID string) []model.UnscheduledCourse {
	table := findScheduleTable(doc, spec)
	var out []model.UnscheduledCourse
	if table != nil {
		for _, row := range parser.TableRows(table) {
			cells := parser.DirectChildren(row, "th", "td")
			if len(cells) < 2 {
				continue
			}
			if !strings.Contains(parser.TextContent(cells[0]), "备注") {
				continue
			}
			raw := strings.ReplaceAll(parser.TextContent(cells[1]), "；", ";")
			for _, part := range strings.Split(raw, ";") {
				entry := parser.CleanText(part)
				if entry == "" {
					continue
				}
				if m := reRemarkEntry.FindStringSubmatch(entry); len(m) == 4 {
					out = append(out, model.UnscheduledCourse{
						TermID:    termID,
						Name:      parser.CleanText(m[1]),
						Teacher:   parser.CleanText(m[2]),
						WeeksText: parser.CleanText(m[3]),
					})
					continue
				}
				out = append(out, model.UnscheduledCourse{
					TermID: termID,
					Name:   entry,
				})
			}
		}
	}

	// Enrich with #dataTables (无课表课程) when present (e.g. HYNU).
	if dt := parser.FindElementByID(doc, "table", "dataTables"); dt != nil {
		rows := parser.TableRows(dt)
		var cols map[string]int
		headerIdx := -1
		for idx, r := range rows {
			cells := parser.DirectChildren(r, "th", "td")
			hMap := buildHeaderIndex(cells)
			if _, hasName := hMap["课程名称"]; hasName {
				cols = hMap
				headerIdx = idx
				break
			}
		}
		if headerIdx >= 0 {
			for _, r := range rows[headerIdx+1:] {
				cells := parser.DirectChildren(r, "th", "td")
				if len(cells) < 3 || isNoDataRow(cells) {
					continue
				}
				code := cellByHeader(cells, cols, "课程编号")
				name := cellByHeader(cells, cols, "课程名称")
				teacher := cellByHeader(cells, cols, "授课教师")
				if name == "" {
					continue
				}
				matched := false
				for i := range out {
					if out[i].Name == name && (out[i].Teacher == "" || teacher == "" || out[i].Teacher == teacher) {
						if out[i].CourseCode == "" {
							out[i].CourseCode = code
						}
						if out[i].Teacher == "" {
							out[i].Teacher = teacher
						}
						matched = true
					}
				}
				if !matched {
					out = append(out, model.UnscheduledCourse{
						TermID:     termID,
						CourseCode: code,
						Name:       name,
						Teacher:    teacher,
					})
				}
			}
		}
	}

	return out
}

func findScheduleTable(doc *html.Node, spec config.SchoolSpec) *html.Node {
	table := parser.FindElementByID(doc, "table", spec.ScheduleTableID)
	if table == nil {
		altID := "kbtable"
		if spec.ScheduleTableID == "kbtable" {
			altID = "timetable"
		}
		table = parser.FindElementByID(doc, "table", altID)
	}
	return table
}

func findWeekdayHeader(rows []*html.Node) *weekdayHeader {
	for rowIdx, row := range rows {
		rowCells := parser.DirectChildren(row, "th", "td")
		seen := map[int]bool{}
		cols := make([]headerCol, 0, 7)
		for idx, cell := range rowCells {
			wd := parseChineseWeekday(parser.TextContent(cell))
			if wd > 0 && !seen[wd] {
				seen[wd] = true
				cols = append(cols, headerCol{index: idx, weekday: wd})
			}
		}
		if len(cols) >= 5 && len(cols) <= 7 {
			return &weekdayHeader{
				rowIdx:    rowIdx,
				cellCount: len(rowCells),
				cols:      cols,
			}
		}
	}
	return nil
}

func countUniqueWeekdays(cells []*html.Node) int {
	seen := map[int]bool{}
	for _, c := range cells {
		if wd := parseChineseWeekday(parser.TextContent(c)); wd > 0 {
			seen[wd] = true
		}
	}
	return len(seen)
}

func splitDayCells(rowCells, tds []*html.Node, dayCount int) (leading, dayTDs []*html.Node) {
	for _, c := range rowCells {
		if strings.EqualFold(c.Data, "th") {
			leading = append(leading, c)
		}
	}
	if len(tds) <= dayCount {
		return leading, tds
	}
	extra := len(tds) - dayCount
	hasLeadingTH := len(rowCells) > 0 && strings.EqualFold(rowCells[0].Data, "th")
	leadCount := 0
	for leadCount < extra {
		cell := tds[leadCount]
		if len(parser.FindElements(cell, "div", "kbcontent")) > 0 {
			break
		}
		if hasLeadingTH && !isPeriodLabelCell(cell) {
			break
		}
		leadCount++
	}
	leading = append(leading, tds[:leadCount]...)
	end := leadCount + dayCount
	if end > len(tds) {
		end = len(tds)
	}
	return leading, tds[leadCount:end]
}

func isPeriodLabelCell(cell *html.Node) bool {
	txt := parser.TextContent(cell)
	if txt == "" {
		return false
	}
	if len(sectionsFromLabel(txt)) > 0 {
		return true
	}
	return rePeriodPrefix.MatchString(txt)
}

func defaultWeekdayForIndex(idx int, defaultSunday0 bool) int {
	if defaultSunday0 {
		if idx == 0 {
			return 7
		}
		if idx >= 1 && idx <= 6 {
			return idx
		}
		return 0
	}
	if idx >= 0 && idx < 7 {
		return idx + 1
	}
	return 0
}

func parseRowFallbackSections(leading []*html.Node, dataRowIdx int) []int {
	for i := len(leading) - 1; i >= 0; i-- {
		txt := parser.TextContent(leading[i])
		if secs := sectionsFromLabel(txt); len(secs) > 0 {
			return secs
		}
	}
	start := dataRowIdx*2 + 1
	if start+1 <= 12 {
		return []int{start, start + 1}
	}
	return []int{start}
}

func sectionsFromLabel(txt string) []int {
	if m := reParenSection.FindStringSubmatch(txt); len(m) == 2 {
		if secs := parser.ExpandSectionExpr(m[1]); len(secs) > 0 {
			return secs
		}
	}
	if m := reDirectSec.FindStringSubmatch(strings.TrimSpace(txt)); len(m) == 2 {
		if secs := parser.ExpandSectionExpr(m[1]); len(secs) > 0 {
			return secs
		}
	}
	return nil
}

func parseCourseChunkHTML(chunkHTML string, termID string, weekday int, fallbackSections []int) (model.CourseItem, bool) {
	trimmed := strings.TrimSpace(chunkHTML)
	if trimmed == "" {
		return model.CourseItem{}, false
	}

	doc, err := html.Parse(strings.NewReader("<div>" + trimmed + "</div>"))
	if err != nil {
		return model.CourseItem{}, false
	}
	div := parser.FindElements(doc, "div", "")
	if len(div) == 0 {
		return model.CourseItem{}, false
	}
	return parseCourseNode(div[0], termID, weekday, fallbackSections)
}

func parseCourseNode(container *html.Node, termID string, weekday int, fallbackSections []int) (model.CourseItem, bool) {
	if container == nil {
		return model.CourseItem{}, false
	}

	var name, rawID, teacher, weeksRaw, location, altName string

	// Inspect <font> and <span> metadata nodes via DOM (ignoring comments/scripts/styles/links).
	var walkMeta func(*html.Node)
	walkMeta = func(n *html.Node) {
		if n.Type == html.ElementNode {
			if strings.EqualFold(n.Data, "script") || strings.EqualFold(n.Data, "style") || strings.EqualFold(n.Data, "a") {
				return
			}
			if strings.EqualFold(n.Data, "font") || strings.EqualFold(n.Data, "span") {
				title := parser.CleanText(parser.Attr(n, "title"))
				attrName := parser.CleanText(parser.Attr(n, "name"))
				val := parser.TextContent(n)
				if val != "" && !strings.HasPrefix(val, "备注") {
					switch {
					case strings.Contains(title, "老师") || strings.Contains(title, "教师"):
						if teacher == "" {
							teacher = val
						}
					case strings.Contains(title, "周次"):
						if weeksRaw == "" {
							weeksRaw = reBrackets.ReplaceAllString(val, "")
						}
					case strings.Contains(title, "教室") || strings.Contains(title, "上课地点"):
						if location == "" {
							location = val
						}
					case strings.Contains(title, "通知单编号"):
						if rawID == "" {
							rawID = strings.TrimSpace(rePrefixCode.ReplaceAllString(val, ""))
						}
					case strings.Contains(title, "课程"):
						if name == "" {
							name = val
						}
					case title == "" && attrName == "":
						if name == "" {
							name = val
						}
					case altName == "" && !strings.Contains(title, "教学楼") && !strings.Contains(title, "班级") && !strings.Contains(title, "通知单") && !strings.Contains(title, "分组") && !strings.Contains(title, "学分") && !strings.EqualFold(attrName, "xsks") && !strings.EqualFold(attrName, "tzdbh"):
						altName = val
					}
				}
				return
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walkMeta(c)
		}
	}
	walkMeta(container)

	// Extract direct text / untitled inline course name sitting before metadata elements.
	hasTypedMeta := false
	for c := container.FirstChild; c != nil; c = c.NextSibling {
		if c.Type == html.ElementNode && (strings.EqualFold(c.Data, "font") || strings.EqualFold(c.Data, "span")) && parser.Attr(c, "title") != "" && !strings.Contains(parser.Attr(c, "title"), "通知单") {
			hasTypedMeta = true
			break
		}
	}
	var headText strings.Builder
	for c := container.FirstChild; c != nil; c = c.NextSibling {
		if c.Type == html.CommentNode {
			continue
		}
		if c.Type == html.ElementNode {
			if strings.EqualFold(c.Data, "script") || strings.EqualFold(c.Data, "style") || strings.EqualFold(c.Data, "a") {
				continue
			}
			if strings.EqualFold(c.Data, "font") || strings.EqualFold(c.Data, "span") {
				title := parser.Attr(c, "title")
				attrName := parser.Attr(c, "name")
				if (title != "" || attrName != "") && parser.CleanText(headText.String()) != "" {
					break
				}
				continue
			}
		}
		if c.Type == html.ElementNode && strings.EqualFold(c.Data, "br") {
			if parser.CleanText(headText.String()) != "" && !hasTypedMeta {
				break
			}
			continue
		}
		txt := parser.TextContent(c)
		if txt != "" {
			headText.WriteString(txt)
			headText.WriteByte(' ')
		}
	}
	candidate := parser.CleanText(headText.String())
	if candidate != "" && !strings.HasPrefix(candidate, "备注") {
		name = candidate
	}

	if name == "" {
		name = altName
	}

	name = strings.TrimSpace(reTrailingType.ReplaceAllString(parser.CleanText(name), ""))
	if name == "" || weeksRaw == "" {
		return model.CourseItem{}, false
	}

	weeks := parser.ParseWeeks(weeksRaw)
	sections := parser.ParseSections(weeksRaw, fallbackSections)
	if len(weeks) == 0 || len(sections) == 0 {
		return model.CourseItem{}, false
	}

	rawLoc := parser.CleanText(reBrackets.ReplaceAllString(location, ""))
	cleanLoc := parser.CleanLocation(rawLoc)
	if cleanLoc == "" {
		cleanLoc = parser.CleanText(location)
	}
	teacher = parser.CleanText(teacher)

	return model.CourseItem{
		ID:         parser.ComputeCourseID(termID, rawID, name, cleanLoc, teacher, weekday, sections, weeks),
		TermID:     termID,
		CourseCode: rawID,
		Name:       name,
		Teacher:    teacher,
		Location:   cleanLoc,
		Weekday:    weekday,
		Sections:   sections,
		Weeks:      weeks,
	}, true
}

func extractTermOptions(doc *html.Node, spec config.SchoolSpec) ([]model.TermMeta, string) {
	rePattern := spec.TermRegex()
	if rePattern == nil {
		rePattern = reTermCode
	}
	selectNode := parser.FindElementByID(doc, "select", "xnxq01id")
	if selectNode == nil {
		selectNode = parser.FindElementByID(doc, "select", "kksj")
	}
	if selectNode == nil {
		selectNode = parser.FindElementByID(doc, "select", "xnxqid")
	}
	if selectNode == nil {
		selectNode = parser.FindElementByID(doc, "select", "xnxqh")
	}
	var options []*html.Node
	if selectNode != nil {
		options = parser.FindElements(selectNode, "option", "")
	} else {
		options = parser.FindElements(doc, "option", "")
	}

	seen := map[string]bool{}
	terms := make([]model.TermMeta, 0, len(options))
	selected := ""

	for _, opt := range options {
		val := strings.TrimSpace(parser.Attr(opt, "value"))
		if !rePattern.MatchString(val) {
			continue
		}
		if parser.HasAttr(opt, "selected") && selected == "" {
			selected = val
		}
		if seen[val] {
			continue
		}
		seen[val] = true
		label := parser.TextContent(opt)
		terms = append(terms, model.TermMeta{
			TermID: val,
			Name:   firstNonEmpty(label, val),
		})
	}
	sort.SliceStable(terms, func(i, j int) bool {
		return config.SemesterSortKey(terms[i].TermID) > config.SemesterSortKey(terms[j].TermID)
	})
	if selected == "" && len(terms) > 0 {
		selected = terms[0].TermID
	}
	return terms, selected
}

func extractCurrentWeek(doc *html.Node, rawHTML []byte) int {
	if val := selectedOptionValue(doc, "zc"); val != "" {
		if n, err := strconv.Atoi(val); err == nil && n > 0 && n <= 60 {
			return n
		}
	}
	if m := reVarZc.FindSubmatch(rawHTML); len(m) == 2 {
		if n, err := strconv.Atoi(string(m[1])); err == nil && n > 0 && n <= 60 {
			return n
		}
	}
	return 0
}

func selectedOptionValue(doc *html.Node, selectID string) string {
	sel := parser.FindElementByID(doc, "select", selectID)
	if sel == nil {
		return ""
	}
	options := parser.FindElements(sel, "option", "")
	for _, opt := range options {
		if parser.HasAttr(opt, "selected") {
			return strings.TrimSpace(parser.Attr(opt, "value"))
		}
	}
	if len(options) > 0 {
		return strings.TrimSpace(parser.Attr(options[0], "value"))
	}
	return ""
}

func mergeAdjacentCourses(courses []model.CourseItem) []model.CourseItem {
	groups := map[string][]model.CourseItem{}
	order := make([]string, 0, len(courses))
	for _, c := range courses {
		cp := c
		cp.Sections = parser.UniqueSortedInts(cp.Sections)
		if len(cp.Sections) == 0 {
			continue
		}
		key := strings.Join([]string{
			cp.TermID, cp.CourseCode, cp.Name, cp.Location, cp.Teacher,
			strconv.Itoa(cp.Weekday), joinInts(cp.Weeks),
		}, "\x00")
		if _, ok := groups[key]; !ok {
			order = append(order, key)
		}
		groups[key] = append(groups[key], cp)
	}
	out := make([]model.CourseItem, 0, len(courses))
	for _, k := range order {
		items := groups[k]
		sort.SliceStable(items, func(i, j int) bool {
			return items[i].Sections[0] < items[j].Sections[0]
		})
		cur := items[0]
		for _, next := range items[1:] {
			// Merge only overlapping or strictly contiguous section blocks (e.g. [1,2]+[3,4]);
			// preserve disjoint meetings (e.g. morning [1,2] and afternoon [5,6]) separately.
			if next.Sections[0] <= cur.Sections[len(cur.Sections)-1]+1 {
				cur.Sections = parser.UniqueSortedInts(append(cur.Sections, next.Sections...))
				cur.ID = parser.ComputeCourseID(cur.TermID, cur.CourseCode, cur.Name, cur.Location, cur.Teacher, cur.Weekday, cur.Sections, cur.Weeks)
				continue
			}
			out = append(out, cur)
			cur = next
		}
		out = append(out, cur)
	}
	return out
}

func isLoginPage(finalURL string, doc *html.Node, rawHTML []byte) bool {
	if doc != nil {
		if parser.FindElementByID(doc, "form", "loginForm") != nil || parser.FindElementByID(doc, "input", "userAccount") != nil {
			return true
		}
		for _, t := range parser.FindElements(doc, "title", "") {
			if strings.Contains(parser.TextContent(t), "登录") {
				return true
			}
		}
	}
	if bytes.Contains(rawHTML, []byte("已被注销登录")) {
		return true
	}
	if strings.Contains(finalURL, "Logon.do") && !strings.Contains(finalURL, "/jsxsd/") {
		return true
	}
	return false
}

func isLockedMessage(msg string) bool {
	return strings.Contains(msg, "锁定") || strings.Contains(msg, "禁用")
}

func isCredentialMessage(msg string) bool {
	return strings.Contains(msg, "密码") ||
		strings.Contains(msg, "账号") ||
		strings.Contains(msg, "帐号") ||
		strings.Contains(msg, "用户名") ||
		strings.Contains(msg, "不存在") ||
		strings.Contains(msg, "错误")
}

func parseChineseWeekday(text string) int {
	switch {
	case strings.Contains(text, "星期一") || text == "周一" || text == "一":
		return 1
	case strings.Contains(text, "星期二") || text == "周二" || text == "二":
		return 2
	case strings.Contains(text, "星期三") || text == "周三" || text == "三":
		return 3
	case strings.Contains(text, "星期四") || text == "周四" || text == "四":
		return 4
	case strings.Contains(text, "星期五") || text == "周五" || text == "五":
		return 5
	case strings.Contains(text, "星期六") || text == "周六" || text == "六":
		return 6
	case strings.Contains(text, "星期日") || strings.Contains(text, "星期天") || text == "周日" || text == "周天" || text == "日" || text == "天":
		return 7
	default:
		return 0
	}
}

func innerHTML(n *html.Node) string {
	var b strings.Builder
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		_ = html.Render(&b, c)
	}
	return b.String()
}

func detectImageMIME(headerType string, body []byte) string {
	if headerType != "" {
		if mediaType, _, err := mime.ParseMediaType(headerType); err == nil && strings.HasPrefix(mediaType, "image/") {
			return mediaType
		}
	}
	return http.DetectContentType(body)
}

func joinInts(in []int) string {
	var b strings.Builder
	for i, v := range in {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(strconv.Itoa(v))
	}
	return b.String()
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
