package qznjwhd

import (
	"bytes"
	"context"
	"crypto/aes"
	"encoding/base64"
	"encoding/json"
	"errors"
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
	"xykcb-server/internal/cache"
	"xykcb-server/internal/config"
	"xykcb-server/internal/httpclient"
	"xykcb-server/internal/model"
	"xykcb-server/internal/parser"
)

const (
	// Captured from official frontend chunk 1 (xJsL / g="qzkj1kjghd=876&*").
	loginAESKey            = "qzkj1kjghd=876&*"
	maxConcurrentTerms     = 4
	maxConcurrentBuildings = 6

	termMetaTTL      = 15 * time.Minute
	staticOptionsTTL = 30 * time.Minute
	termBoundsTTL    = 6 * time.Hour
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

type termDateRange struct {
	StartDate string
	EndDate   string
}

// Provider implements the Qiangzhi mobile H5 JSON API (/njwhd) observed on jw.hnit.edu.cn/dist/#/.
type Provider struct {
	codec                *auth.Codec
	clientMu             sync.RWMutex
	clients              map[string]*httpclient.Client
	strCache             *cache.TTLCache[string]
	twCache              *cache.TTLCache[teachingWeekInfo]
	optCache             *cache.TTLCache[[]model.NamedOption]
	dateBoundsCache      *cache.TTLCache[termDateRange]
	idleRequiresBuilding sync.Map
}

// New creates a qznjwhd provider instance.
func New(codec *auth.Codec) *Provider {
	return &Provider{
		codec:           codec,
		clients:         make(map[string]*httpclient.Client),
		strCache:        cache.New[string](256),
		twCache:         cache.New[teachingWeekInfo](128),
		optCache:        cache.New[[]model.NamedOption](64),
		dateBoundsCache: cache.New[termDateRange](128),
	}
}

func (p *Provider) statelessClient(baseURL string) (*httpclient.Client, error) {
	key := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	p.clientMu.RLock()
	if p.clients != nil {
		if c, ok := p.clients[key]; ok {
			p.clientMu.RUnlock()
			return c, nil
		}
	}
	p.clientMu.RUnlock()

	p.clientMu.Lock()
	defer p.clientMu.Unlock()
	if p.clients == nil {
		p.clients = make(map[string]*httpclient.Client)
	}
	if c, ok := p.clients[key]; ok {
		return c, nil
	}
	c, err := httpclient.NewStateless(baseURL)
	if err != nil {
		return nil, err
	}
	p.clients[key] = c
	return c, nil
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
	client, err := p.statelessClient(spec.BaseURL)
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
		envelopeMeta
		Data struct {
			Token    string     `json:"token"`
			UserType flexString `json:"userType"`
			Name     string     `json:"name"`
			UserName string     `json:"userName"`
		} `json:"data"`
	}
	if err := json.Unmarshal(res.Bytes, &loginEnv); err != nil {
		return auth.SessionClaims{}, nil, model.NewAPIError(http.StatusBadGateway, "UPSTREAM_ERROR", "Invalid login JSON from upstream", err)
	}

	msg := firstNonEmpty(loginEnv.Msg, loginEnv.MsgLower, loginEnv.Message, loginEnv.ErrorMessage)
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
	if !req.SkipProfile {
		if fetched, err := p.fetchProfileWithClient(ctx, client, spec, claims); err == nil {
			profile = &fetched
		}
	}
	return claims, profile, nil
}

func (p *Provider) FetchProfile(ctx context.Context, spec config.SchoolSpec, claims auth.SessionClaims) (model.UserProfile, error) {
	client, err := p.statelessClient(spec.BaseURL)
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
		envelopeMeta
		Data []struct {
			School    string `json:"school"`
			Academy   string `json:"academy"`
			MajorName string `json:"majorName"`
			Major     string `json:"major"`
			ClassName string `json:"className"`
			Name      string `json:"name"`
			DateBirth string `json:"dateBirth"`
			Gender    string `json:"gender"`
			StudentID string `json:"studentID"`
		} `json:"data"`
	}
	if err := decodeAPIResponse(raw, &env, "Invalid profile response"); err != nil {
		return model.UserProfile{}, err
	}
	if err := env.checkError(); err != nil {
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
		Major:     firstNonEmpty(d.MajorName, d.Major),
		ClassName: d.ClassName,
		BirthDate: d.DateBirth,
	}, nil
}

func (p *Provider) FetchTerms(ctx context.Context, spec config.SchoolSpec, claims auth.SessionClaims) (model.TermsResponse, error) {
	client, err := p.statelessClient(spec.BaseURL)
	if err != nil {
		return model.TermsResponse{}, err
	}
	return p.fetchTermsWithClient(ctx, client, spec.BaseURL, claims.UpstreamToken)
}

func (p *Provider) fetchTermsWithClient(ctx context.Context, client *httpclient.Client, baseURL, token string) (model.TermsResponse, error) {
	subCtx, cancel := context.WithCancel(ctx)
	defer cancel()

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
		terms, termsEr = p.fetchTermList(subCtx, client, token)
		if termsEr != nil {
			cancel()
		}
	}()
	go func() {
		defer wg.Done()
		currID, currEr = p.fetchCurrentTermID(subCtx, client, baseURL, token)
		if isUnauthorizedErr(currEr) {
			cancel()
		}
	}()
	wg.Wait()

	if isUnauthorizedErr(currEr) {
		return model.TermsResponse{}, currEr
	}
	if termsEr != nil {
		return model.TermsResponse{}, termsEr
	}
	baseKey := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if currEr == nil && len(terms) > 0 && !cache.IsForceRefresh(ctx) {
		inTerms := false
		for _, t := range terms {
			if t.TermID == currID {
				inTerms = true
				break
			}
		}
		if !inTerms || (currID != "" && config.SemesterSortKey(terms[0].TermID) > config.SemesterSortKey(currID)) {
			p.strCache.Delete("curTerm|" + baseKey)
			if freshID, fErr := p.fetchCurrentTermID(cache.WithForceRefresh(ctx), client, baseURL, token); fErr == nil && freshID != "" {
				currID = freshID
			} else if fErr != nil {
				var apiErr *model.APIError
				if errors.As(fErr, &apiErr) && apiErr.HTTPStatus == http.StatusUnauthorized {
					return model.TermsResponse{}, fErr
				}
			}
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
	trimmed := bytes.TrimSpace(raw)
	// Official /getXnxqList returns a bare array in newTable chunk; also tolerate wrapped {code,data}.
	if len(trimmed) > 0 && trimmed[0] == '[' {
		var direct []rawXnxq
		if err := json.Unmarshal(trimmed, &direct); err == nil && len(direct) > 0 {
			return normalizeTermMetas(direct), nil
		}
	} else {
		var env struct {
			envelopeMeta
			Data []rawXnxq `json:"data"`
		}
		if err := decodeAPIResponse(trimmed, &env, "Invalid term list response"); err != nil {
			if isUnauthorizedErr(err) {
				return nil, err
			}
		} else {
			if err := env.checkError(); err != nil {
				return nil, err
			}
			if len(env.Data) > 0 {
				return normalizeTermMetas(env.Data), nil
			}
		}
	}
	if ctx.Err() != nil {
		return nil, classifyContextErr(ctx.Err())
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
		envelopeMeta
		Data []struct {
			SemesterID   string `json:"semesterId"`
			SemesterName string `json:"semesterName"`
		} `json:"data"`
	}
	if err := decodeAPIResponse(raw, &env, "Invalid semester list response"); err != nil {
		return nil, err
	}
	if err := env.checkError(); err != nil {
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

func (p *Provider) fetchCurrentTermID(ctx context.Context, client *httpclient.Client, baseURL, token string) (string, error) {
	key := "curTerm|" + strings.TrimRight(strings.TrimSpace(baseURL), "/")
	return p.strCache.GetOrFetch(ctx, key, termMetaTTL, func(fetchCtx context.Context) (string, error) {
		raw, err := p.postAPI(fetchCtx, client, token, "/currentTerm", nil)
		if err != nil {
			return "", err
		}
		var env struct {
			envelopeMeta
			Data []struct {
				SemesterID string `json:"semesterId"`
			} `json:"data"`
		}
		if err := decodeAPIResponse(raw, &env, "Invalid current term response"); err != nil {
			return "", err
		}
		if err := env.checkError(); err != nil {
			return "", err
		}
		if len(env.Data) == 0 {
			return "", errors.New("empty current term")
		}
		id := strings.TrimSpace(env.Data[0].SemesterID)
		if id == "" {
			return "", errors.New("empty current term id")
		}
		return id, nil
	})
}

func (p *Provider) fetchDefaultTimeModeID(ctx context.Context, client *httpclient.Client, baseURL, token string) string {
	key := "timeMode|" + strings.TrimRight(strings.TrimSpace(baseURL), "/")
	modeID, err := p.strCache.GetOrFetch(ctx, key, staticOptionsTTL, func(fetchCtx context.Context) (string, error) {
		raw, err := p.postAPI(fetchCtx, client, token, "/Get_sjkbms", nil)
		if err != nil {
			return "", err
		}
		var env struct {
			envelopeMeta
			Data []struct {
				ID        string     `json:"kbjcmsid"`
				IsDefault flexString `json:"mrms"`
			} `json:"data"`
		}
		if err := decodeAPIResponse(raw, &env, "invalid time mode response"); err != nil {
			return "", err
		}
		if err := env.checkError(); err != nil {
			return "", err
		}
		for _, item := range env.Data {
			if string(item.IsDefault) == "1" {
				if id := strings.TrimSpace(item.ID); id != "" {
					return id, nil
				}
			}
		}
		if len(env.Data) > 0 {
			if id := strings.TrimSpace(env.Data[0].ID); id != "" {
				return id, nil
			}
		}
		return "", errors.New("empty time mode list")
	})
	if err != nil {
		return ""
	}
	return modeID
}

func (p *Provider) FetchSchedule(ctx context.Context, spec config.SchoolSpec, claims auth.SessionClaims, termID, scope string) (model.ScheduleResponse, error) {
	client, err := p.statelessClient(spec.BaseURL)
	if err != nil {
		return model.ScheduleResponse{}, err
	}

	baseKey := strings.TrimRight(strings.TrimSpace(spec.BaseURL), "/")
	cachedMode, hadCachedMode := p.strCache.GetWithContext(ctx, "timeMode|"+baseKey)

	metaCtx, cancelMeta := context.WithCancel(ctx)
	defer cancelMeta()

	var (
		termsResp model.TermsResponse
		modeID    string
		termsErr  error
		wg        sync.WaitGroup
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		termsResp, termsErr = p.fetchTermsWithClient(metaCtx, client, spec.BaseURL, claims.UpstreamToken)
		if termsErr != nil {
			cancelMeta()
		}
	}()
	go func() {
		defer wg.Done()
		if hadCachedMode && cachedMode != "" {
			modeID = cachedMode
			return
		}
		modeID = p.fetchDefaultTimeModeID(metaCtx, client, spec.BaseURL, claims.UpstreamToken)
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

	isAllScope := strings.EqualFold(strings.TrimSpace(scope), "all")

	type termResult struct {
		termID         string
		cfg            model.TermConfig
		courses        []model.CourseItem
		unscheduled    []model.UnscheduledCourse
		hasCustomSlots bool
		emptyHist      bool
		err            error
	}
	results := make([]termResult, len(targetTermIDs))
	sem := make(chan struct{}, maxConcurrentTerms)
	loopCtx, cancelLoop := context.WithCancel(ctx)
	defer cancelLoop()

	var termWG sync.WaitGroup
	for idx, tid := range targetTermIDs {
		termWG.Add(1)
		go func(i int, targetID string) {
			defer termWG.Done()
			select {
			case sem <- struct{}{}:
			case <-loopCtx.Done():
				results[i] = termResult{termID: targetID, err: classifyContextErr(loopCtx.Err())}
				return
			}
			defer func() { <-sem }()
			cfg, courses, unsched, hasCustomSlots, emptyHist, err := p.fetchSingleTermSchedule(
				loopCtx, client, claims.UpstreamToken, spec, targetID, termNames[targetID], modeID, targetID == termsResp.CurrentTermID, isAllScope,
			)
			if err != nil && (isUnauthorizedErr(err) || !isAllScope || len(targetTermIDs) == 1) {
				cancelLoop()
			}
			results[i] = termResult{
				termID:         targetID,
				cfg:            cfg,
				courses:        courses,
				unscheduled:    unsched,
				hasCustomSlots: hasCustomSlots,
				emptyHist:      emptyHist,
				err:            err,
			}
		}(idx, tid)
	}
	termWG.Wait()

	// Check for auth failure across all goroutines first so sibling context cancellation cannot mask 401.
	for _, res := range results {
		if isUnauthorizedErr(res.err) {
			return model.ScheduleResponse{}, res.err
		}
	}

	// If cached time mode produced an empty current-term schedule without JCDataList, refresh modeID once.
	if hadCachedMode && cachedMode != "" && !cache.IsForceRefresh(ctx) {
		for idx, res := range results {
			isCur := res.termID == termsResp.CurrentTermID || len(results) == 1
			if !isCur || res.err != nil {
				continue
			}
			if len(res.courses) == 0 && len(res.unscheduled) == 0 && !res.hasCustomSlots {
				p.strCache.Delete("timeMode|" + baseKey)
				forceCtx := cache.WithForceRefresh(ctx)
				freshMode := p.fetchDefaultTimeModeID(forceCtx, client, spec.BaseURL, claims.UpstreamToken)
				if freshMode != "" && freshMode != modeID {
					modeID = freshMode
					cfg, courses, unsched, hasCustomSlots, emptyHist, rErr := p.fetchSingleTermSchedule(
						forceCtx, client, claims.UpstreamToken, spec, res.termID, termNames[res.termID], modeID, res.termID == termsResp.CurrentTermID, isAllScope,
					)
					results[idx] = termResult{
						termID:         res.termID,
						cfg:            cfg,
						courses:        courses,
						unscheduled:    unsched,
						hasCustomSlots: hasCustomSlots,
						emptyHist:      emptyHist,
						err:            rErr,
					}
				}
			}
			break
		}
	}

	allTerms := make([]model.TermConfig, 0, len(targetTermIDs))
	allCourses := make([]model.CourseItem, 0)
	allUnscheduled := make([]model.UnscheduledCourse, 0)
	for _, res := range results {
		if res.err != nil {
			if isAllScope && len(targetTermIDs) > 1 {
				// Ignore historical terms that fail to yield data when scanning all terms unless auth failed.
				var apiErr *model.APIError
				if errors.As(res.err, &apiErr) && apiErr.HTTPStatus == http.StatusUnauthorized {
					return model.ScheduleResponse{}, res.err
				}
				continue
			}
			return model.ScheduleResponse{}, res.err
		}
		if res.emptyHist {
			continue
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

func (p *Provider) fetchTeachingWeekInfo(ctx context.Context, client *httpclient.Client, baseURL, token, termID string) (teachingWeekInfo, error) {
	key := "tw|" + strings.TrimRight(strings.TrimSpace(baseURL), "/") + "|" + termID
	ttl := cache.UntilNextShanghaiMidnight(time.Now(), termMetaTTL)
	return p.twCache.GetOrFetch(ctx, key, ttl, func(fetchCtx context.Context) (teachingWeekInfo, error) {
		q := url.Values{}
		if termID != "" {
			q.Set("semester", termID)
		}
		raw, err := p.postAPI(fetchCtx, client, token, "/teachingWeek", q)
		if err != nil {
			return teachingWeekInfo{}, err
		}
		var env struct {
			envelopeMeta
			IsNowWeek flexString `json:"isNowWeek"`
			NowWeek   flexString `json:"nowWeek"`
			Data      []struct {
				Week flexString `json:"week"`
			} `json:"data"`
		}
		if err := decodeAPIResponse(raw, &env, "invalid teachingWeek response"); err != nil {
			return teachingWeekInfo{}, err
		}
		if err := env.checkError(); err != nil {
			return teachingWeekInfo{}, err
		}
		res := teachingWeekInfo{}
		if string(env.IsNowWeek) == "1" {
			res.CurrentWeek = parsePositiveInt(string(env.NowWeek))
		}
		for i, w := range env.Data {
			wStr := strings.TrimSpace(string(w.Week))
			if i == 0 && wStr != "" {
				res.FirstWeek = wStr
			}
			if n := parsePositiveInt(wStr); n > res.MaxWeek {
				res.MaxWeek = n
			}
		}
		if res.FirstWeek == "" && res.MaxWeek == 0 && res.CurrentWeek == 0 {
			return teachingWeekInfo{}, errors.New("empty teachingWeek info")
		}
		return res, nil
	})
}

type curriculumResponse struct {
	envelopeMeta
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

func (p *Provider) fetchSingleTermSchedule(
	ctx context.Context,
	client *httpclient.Client,
	token string,
	spec config.SchoolSpec,
	termID, termName, modeID string,
	isCurrentTerm, isAllScope bool,
) (model.TermConfig, []model.CourseItem, []model.UnscheduledCourse, bool, bool, error) {
	startKey := "startDate|" + strings.TrimRight(strings.TrimSpace(spec.BaseURL), "/") + "|" + termID
	cachedStart, hasStart := p.strCache.GetWithContext(ctx, startKey)

	var (
		allResp curriculumResponse
		wk2Resp curriculumResponse
		twInfo  teachingWeekInfo
		allErr  error
		wk2Err  error
		twErr   error
	)

	isHistoricalAll := !isCurrentTerm && isAllScope
	if isHistoricalAll {
		allResp, allErr = p.fetchCurriculum(ctx, client, token, termID, modeID, "all")
		if allErr != nil {
			return model.TermConfig{}, nil, nil, false, false, allErr
		}
	} else {
		subCtx, cancel := context.WithCancel(ctx)
		defer cancel()

		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			allResp, allErr = p.fetchCurriculum(subCtx, client, token, termID, modeID, "all")
			if allErr != nil {
				cancel()
			}
		}()
		go func() {
			defer wg.Done()
			twInfo, twErr = p.fetchTeachingWeekInfo(subCtx, client, spec.BaseURL, token, termID)
			if isUnauthorizedErr(twErr) {
				cancel()
			}
		}()
		if !hasStart {
			wg.Add(1)
			go func() {
				defer wg.Done()
				wk2Resp, wk2Err = p.fetchCurriculum(subCtx, client, token, termID, modeID, "2")
				if isUnauthorizedErr(wk2Err) {
					cancel()
				}
			}()
		}
		wg.Wait()
		if isUnauthorizedErr(twErr) {
			return model.TermConfig{}, nil, nil, false, false, twErr
		}
		if isUnauthorizedErr(wk2Err) {
			return model.TermConfig{}, nil, nil, false, false, wk2Err
		}
		if allErr != nil {
			return model.TermConfig{}, nil, nil, false, false, allErr
		}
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

	if isHistoricalAll && len(courses) == 0 && len(unscheduled) == 0 {
		return model.TermConfig{}, nil, nil, false, true, nil
	}

	startDate := cachedStart
	if startDate == "" {
		if !isHistoricalAll && wk2Err == nil {
			startDate = extractWeekOneMonday(wk2Resp, "2")
		}
		if startDate == "" {
			startDate = extractWeekOneMonday(allResp, "")
		}
		if isHistoricalAll {
			if startDate == "" {
				if resp, err := p.fetchCurriculum(ctx, client, token, termID, modeID, "2"); err == nil {
					startDate = extractWeekOneMonday(resp, "2")
				}
			}
			if startDate == "" {
				if resp, err := p.fetchCurriculum(ctx, client, token, termID, modeID, "1"); err == nil {
					startDate = extractWeekOneMonday(resp, "1")
				}
			}
		} else {
			if startDate == "" && twInfo.FirstWeek != "" && twInfo.FirstWeek != "2" {
				if firstResp, err := p.fetchCurriculum(ctx, client, token, termID, modeID, twInfo.FirstWeek); err == nil {
					startDate = extractWeekOneMonday(firstResp, twInfo.FirstWeek)
				}
			}
			if startDate == "" && twInfo.FirstWeek != "1" {
				if wk1Resp, err := p.fetchCurriculum(ctx, client, token, termID, modeID, "1"); err == nil {
					startDate = extractWeekOneMonday(wk1Resp, "1")
				}
			}
		}
		if startDate != "" {
			p.strCache.Set(startKey, startDate, termBoundsTTL)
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
	return cfg, parser.DeduplicateAndSortCourses(courses), unscheduled, len(allResp.JCDataList) > 0, false, nil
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
	if err := decodeAPIResponse(raw, &resp, "Invalid curriculum response"); err != nil {
		return curriculumResponse{}, err
	}
	if err := resp.checkError(); err != nil {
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
	client, err := p.statelessClient(spec.BaseURL)
	if err != nil {
		return model.GradesResponse{}, err
	}
	queryType := ""
	normalizedMode := "all"
	if strings.EqualFold(strings.TrimSpace(mode), "best") {
		queryType = "1"
		normalizedMode = "best"
	}

	subCtx, cancel := context.WithCancel(ctx)
	defer cancel()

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
		terms, tErr = p.fetchSemesterList(subCtx, client, claims.UpstreamToken)
		if tErr != nil {
			cancel()
		}
	}()
	go func() {
		defer wg.Done()
		q := url.Values{}
		q.Set("semester", termID)
		q.Set("type", queryType)
		gRaw, gErr = p.postAPI(subCtx, client, claims.UpstreamToken, "/student/termGPA", q)
		if gErr != nil {
			cancel()
		}
	}()
	wg.Wait()

	if isUnauthorizedErr(gErr) {
		return model.GradesResponse{}, gErr
	}
	if tErr != nil {
		return model.GradesResponse{}, tErr
	}
	if gErr != nil {
		return model.GradesResponse{}, gErr
	}

	var env struct {
		envelopeMeta
		Data []struct {
			Name             string     `json:"name"`
			StudentID        string     `json:"studentID"`
			AvgGPA           flexString `json:"pjxfjd"`
			AvgScore         flexString `json:"pjcj"`
			TotalCredits     flexString `json:"yxzxf"`
			TotalGradePoints flexString `json:"zxfjd"`
			Achievement      []struct {
				CourseCode   string     `json:"kcbh"`
				CourseName   string     `json:"courseName"`
				TermID       string     `json:"kkxq"`
				Credit       flexString `json:"credit"`
				Fraction     flexString `json:"fraction"`
				JD           flexString `json:"jd"`
				GradeLevel   string     `json:"cjdj"`
				ScoreFlag    string     `json:"cjbs"`
				ExamName     string     `json:"examName"`
				ExamNature   string     `json:"examinationNature"`
				CourseAttr   string     `json:"curriculumAttributes"`
				CourseNature string     `json:"courseNature"`
				PassStatus   string     `json:"sfjg"`
			} `json:"achievement"`
		} `json:"data"`
	}
	if err := decodeAPIResponse(gRaw, &env, "Invalid grades response"); err != nil {
		return model.GradesResponse{}, err
	}
	if err := env.checkError(); err != nil {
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
		resp.AvgGPA = string(d.AvgGPA)
		resp.AvgScore = string(d.AvgScore)
		resp.TotalCredits = string(d.TotalCredits)
		resp.TotalGradePoints = string(d.TotalGradePoints)
		for _, a := range d.Achievement {
			resp.Items = append(resp.Items, model.GradeItem{
				CourseCode:   a.CourseCode,
				CourseName:   a.CourseName,
				TermID:       a.TermID,
				Credit:       string(a.Credit),
				Score:        string(a.Fraction),
				GPA:          string(a.JD),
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
	client, err := p.statelessClient(spec.BaseURL)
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
		envelopeMeta
		Data []struct {
			CourseCode string `json:"courseNumber"`
			CourseName string `json:"courseName"`
			Place      string `json:"examinationPlace"`
			Time       string `json:"time"`
		} `json:"data"`
	}
	if err := decodeAPIResponse(raw, &env, "Invalid exam arrangement response"); err != nil {
		return model.ExamsResponse{}, err
	}
	if err := env.checkError(); err != nil {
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
	client, err := p.statelessClient(spec.BaseURL)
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
		envelopeMeta
		Data []struct {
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
	if err := decodeAPIResponse(raw, &env, "Invalid social test scores response"); err != nil {
		return model.SocialGradesResponse{}, err
	}
	if err := env.checkError(); err != nil {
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

type rawTrainingPlanItem struct {
	CourseName   flexString `json:"courseName"`
	CourseNamePy flexString `json:"kcmc"`
	CourseCode   flexString `json:"courseCode"`
	CourseCodePy flexString `json:"kch"`
	Credit       flexString `json:"credit"`
	CreditPy     flexString `json:"xf"`
	TotalHours   flexString `json:"totalHours"`
	TotalHoursPy flexString `json:"zxs"`
	OpenSem      flexString `json:"openSemester"`
	OpenSemPy    flexString `json:"kkxq"`
	CourseAttr   flexString `json:"courseAttribute"`
	CourseAttrLb flexString `json:"kclbmc"`
	CourseAttrPy flexString `json:"kcsx"`
	CourseNat    flexString `json:"courseNature"`
	CourseNatPy  flexString `json:"kcxz"`
	CourseSys    flexString `json:"courseSystem"`
	CourseSysPy  flexString `json:"kctx"`
	EvalMode     flexString `json:"evaluationMode"`
	EvalModePy   flexString `json:"khfs"`
	Dept         flexString `json:"courseUnits"`
	DeptPy       flexString `json:"kkdw"`
	WhetherTest  flexString `json:"whetherTest"`
	Hours        []struct {
		Xsflid    flexString `json:"xsflid"`
		Name      flexString `json:"name"`
		ClassHour flexString `json:"classHour"`
	} `json:"classHourClassification"`
}

func (p *Provider) FetchTrainingPlan(ctx context.Context, spec config.SchoolSpec, claims auth.SessionClaims, source, termID, nature, attr, query string) (model.TrainingPlanResponse, error) {
	client, err := p.statelessClient(spec.BaseURL)
	if err != nil {
		return model.TrainingPlanResponse{}, err
	}
	normalizedSource := "guidance"
	endpoint := "/student/guidanceTeaching"
	trimmedTerm := strings.TrimSpace(termID)
	q := url.Values{}
	q.Set("kcxz", nature)
	q.Set("kcsx", attr)
	if strings.EqualFold(strings.TrimSpace(source), "execution") {
		normalizedSource = "execution"
		endpoint = "/student/executionPlan"
		if trimmedTerm != "" {
			q.Set("semester", trimmedTerm)
		}
	} else {
		q.Set("kcmc", query)
	}
	raw, err := p.postAPI(ctx, client, claims.UpstreamToken, endpoint, q)
	if err != nil {
		return model.TrainingPlanResponse{}, err
	}
	var env struct {
		envelopeMeta
		Data []rawTrainingPlanItem `json:"data"`
	}
	if err := decodeAPIResponse(raw, &env, "Invalid training plan response"); err != nil {
		return model.TrainingPlanResponse{}, err
	}
	if err := env.checkError(); err != nil {
		return model.TrainingPlanResponse{}, err
	}
	queryLower := strings.ToLower(strings.TrimSpace(query))
	items := make([]model.TrainingPlanItem, 0, len(env.Data))
	for _, d := range env.Data {
		name := firstNonEmpty(string(d.CourseName), string(d.CourseNamePy))
		code := firstNonEmpty(string(d.CourseCode), string(d.CourseCodePy))
		if normalizedSource == "execution" && queryLower != "" &&
			!strings.Contains(strings.ToLower(name), queryLower) &&
			!strings.Contains(strings.ToLower(code), queryLower) {
			continue
		}
		var breakdown []model.HourBreakdownItem
		if len(d.Hours) > 0 {
			breakdown = make([]model.HourBreakdownItem, 0, len(d.Hours))
			for _, h := range d.Hours {
				breakdown = append(breakdown, model.HourBreakdownItem{
					Code:  string(h.Xsflid),
					Name:  string(h.Name),
					Hours: string(h.ClassHour),
				})
			}
		}
		items = append(items, model.TrainingPlanItem{
			CourseCode:    code,
			CourseName:    name,
			Credit:        firstNonEmpty(string(d.Credit), string(d.CreditPy)),
			TotalHours:    firstNonEmpty(string(d.TotalHours), string(d.TotalHoursPy)),
			OpenSemester:  parser.NormalizeOpenSemester(firstNonEmpty(string(d.OpenSem), string(d.OpenSemPy))),
			CourseAttr:    firstNonEmpty(string(d.CourseAttr), string(d.CourseAttrLb), string(d.CourseAttrPy)),
			CourseNature:  firstNonEmpty(string(d.CourseNat), string(d.CourseNatPy)),
			CourseSystem:  firstNonEmpty(string(d.CourseSys), string(d.CourseSysPy)),
			EvalMethod:    firstNonEmpty(string(d.EvalMode), string(d.EvalModePy)),
			Department:    firstNonEmpty(string(d.Dept), string(d.DeptPy)),
			WhetherToTest: string(d.WhetherTest),
			HourBreakdown: breakdown,
		})
	}
	respTermID := ""
	if normalizedSource == "execution" {
		respTermID = trimmedTerm
	}
	return model.TrainingPlanResponse{Source: normalizedSource, TermID: respTermID, Items: items}, nil
}

func (p *Provider) FetchTeachingProgress(ctx context.Context, spec config.SchoolSpec, claims auth.SessionClaims, termID string) (model.TeachingProgressResponse, error) {
	client, err := p.statelessClient(spec.BaseURL)
	if err != nil {
		return model.TeachingProgressResponse{}, err
	}
	targetTerm := strings.TrimSpace(termID)
	if targetTerm == "" {
		tID, tErr := p.fetchCurrentTermID(ctx, client, spec.BaseURL, claims.UpstreamToken)
		if isUnauthorizedErr(tErr) {
			return model.TeachingProgressResponse{}, tErr
		}
		targetTerm = tID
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
		envelopeMeta
		Data []struct {
			Week         string     `json:"Week"`
			ProgressName string     `json:"ProgressName"`
			CurrentZc    flexString `json:"CurrentZc"`
		} `json:"data"`
	}
	if err := decodeAPIResponse(raw, &env, "Invalid teaching progress response"); err != nil {
		return model.TeachingProgressResponse{}, err
	}
	if err := env.checkError(); err != nil {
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
	client, err := p.statelessClient(spec.BaseURL)
	if err != nil {
		return model.AcademicWarningsResponse{}, err
	}
	raw, err := p.postAPI(ctx, client, claims.UpstreamToken, "/student/statueWaring", nil)
	if err != nil {
		return model.AcademicWarningsResponse{}, err
	}
	var env struct {
		envelopeMeta
		Current struct {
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
	if err := decodeAPIResponse(raw, &env, "Invalid academic warnings response"); err != nil {
		return model.AcademicWarningsResponse{}, err
	}
	if err := env.checkError(); err != nil {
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
	client, err := p.statelessClient(spec.BaseURL)
	if err != nil {
		return model.TextbooksResponse{}, err
	}
	targetTerm := strings.TrimSpace(termID)
	if targetTerm == "" {
		tID, tErr := p.fetchCurrentTermID(ctx, client, spec.BaseURL, claims.UpstreamToken)
		if isUnauthorizedErr(tErr) {
			return model.TextbooksResponse{}, tErr
		}
		targetTerm = tID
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
		envelopeMeta
		Data []struct {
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
	if err := decodeAPIResponse(raw, &env, "Invalid textbooks response"); err != nil {
		return model.TextbooksResponse{}, err
	}
	if err := env.checkError(); err != nil {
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

func (p *Provider) fetchCampusOptions(ctx context.Context, client *httpclient.Client, baseKey, token string) ([]model.NamedOption, error) {
	return p.optCache.GetOrFetch(ctx, "campuses|"+baseKey, staticOptionsTTL, func(fetchCtx context.Context) ([]model.NamedOption, error) {
		raw, err := p.postAPI(fetchCtx, client, token, "/campusList", nil)
		if err != nil {
			return nil, err
		}
		var env struct {
			envelopeMeta
			Data []struct {
				ID   string `json:"campusId"`
				Name string `json:"campusName"`
			} `json:"data"`
		}
		if err := decodeAPIResponse(raw, &env, "Invalid campusList response"); err != nil {
			return nil, err
		}
		if cErr := env.checkError(); cErr != nil {
			return nil, cErr
		}
		if len(env.Data) == 0 {
			return nil, errors.New("empty campusList")
		}
		out := make([]model.NamedOption, 0, len(env.Data))
		for _, d := range env.Data {
			out = append(out, model.NamedOption{ID: d.ID, Name: d.Name})
		}
		return out, nil
	})
}

func (p *Provider) fetchBuildingOptions(ctx context.Context, client *httpclient.Client, baseKey, token, campusID string) ([]model.NamedOption, error) {
	trimmedCampus := strings.TrimSpace(campusID)
	key := "buildings|" + baseKey + "|" + trimmedCampus
	list, err := p.optCache.GetOrFetch(ctx, key, staticOptionsTTL, func(fetchCtx context.Context) ([]model.NamedOption, error) {
		q := url.Values{}
		if trimmedCampus != "" {
			q.Set("xqid", trimmedCampus)
		}
		raw, err := p.postAPI(fetchCtx, client, token, "/tchBuildingList", q)
		if err != nil {
			return nil, err
		}
		var env struct {
			envelopeMeta
			Data []struct {
				ID   string `json:"buildingId"`
				Name string `json:"buildingName"`
			} `json:"data"`
		}
		if err := decodeAPIResponse(raw, &env, "Invalid building list response"); err != nil {
			return nil, err
		}
		if cErr := env.checkError(); cErr != nil {
			return nil, cErr
		}
		out := make([]model.NamedOption, 0, len(env.Data))
		for _, d := range env.Data {
			id := strings.TrimSpace(d.ID)
			if id == "" {
				continue
			}
			out = append(out, model.NamedOption{ID: id, Name: strings.TrimSpace(d.Name)})
		}
		return out, nil
	})
	if err == nil && trimmedCampus != "" && len(list) == 0 {
		p.optCache.Delete(key)
	}
	return list, err
}

func normalizeCommaDate(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	parts := strings.Split(trimmed, ",")
	if len(parts) == 3 {
		y, yErr := strconv.Atoi(strings.TrimSpace(parts[0]))
		m, mErr := strconv.Atoi(strings.TrimSpace(parts[1]))
		d, dErr := strconv.Atoi(strings.TrimSpace(parts[2]))
		if yErr == nil && mErr == nil && dErr == nil && y > 0 && m >= 1 && m <= 12 && d >= 1 && d <= 31 {
			return fmt.Sprintf("%04d-%02d-%02d", y, m, d)
		}
	}
	return strings.ReplaceAll(trimmed, ",", "-")
}

func hasOptionID(items []model.NamedOption, targetID string) bool {
	for _, it := range items {
		if it.ID == targetID {
			return true
		}
	}
	return false
}

func (p *Provider) FetchClassroomMeta(ctx context.Context, spec config.SchoolSpec, claims auth.SessionClaims, campusID, termID string) (model.ClassroomMetaResponse, error) {
	client, err := p.statelessClient(spec.BaseURL)
	if err != nil {
		return model.ClassroomMetaResponse{}, err
	}
	subCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var (
		campuses   []model.NamedOption
		buildings  []model.NamedOption
		targetTerm = strings.TrimSpace(termID)
		bounds     termDateRange
		campErr    error
		bldgErr    error
		dateErr    error
		liveHit    bool
		hitMu      sync.Mutex
		wg         sync.WaitGroup
	)
	baseKey := strings.TrimRight(strings.TrimSpace(spec.BaseURL), "/")
	if cache.IsForceRefresh(ctx) {
		liveHit = true
	} else {
		if _, ok := p.optCache.Get("campuses|" + baseKey); !ok {
			liveHit = true
		}
		if _, ok := p.optCache.Get("buildings|" + baseKey + "|" + strings.TrimSpace(campusID)); !ok {
			liveHit = true
		}
		if targetTerm == "" {
			if _, ok := p.strCache.Get("curTerm|" + baseKey); !ok {
				liveHit = true
			}
		} else if _, ok := p.dateBoundsCache.Get("dates|" + baseKey + "|" + targetTerm); !ok {
			liveHit = true
		}
	}
	wg.Add(3)
	go func() {
		defer wg.Done()
		campuses, campErr = p.fetchCampusOptions(subCtx, client, baseKey, claims.UpstreamToken)
		if isUnauthorizedErr(campErr) {
			cancel()
		}
	}()
	go func() {
		defer wg.Done()
		buildings, bldgErr = p.fetchBuildingOptions(subCtx, client, baseKey, claims.UpstreamToken, campusID)
		if isUnauthorizedErr(bldgErr) {
			cancel()
		}
	}()
	go func() {
		defer wg.Done()
		if targetTerm == "" {
			var tErr error
			targetTerm, tErr = p.fetchCurrentTermID(subCtx, client, spec.BaseURL, claims.UpstreamToken)
			if tErr != nil {
				dateErr = tErr
				if isUnauthorizedErr(tErr) {
					cancel()
					return
				}
			}
		}
		if _, ok := p.dateBoundsCache.Get("dates|" + baseKey + "|" + targetTerm); !ok {
			hitMu.Lock()
			liveHit = true
			hitMu.Unlock()
		}
		bounds, dateErr = p.dateBoundsCache.GetOrFetch(subCtx, "dates|"+baseKey+"|"+targetTerm, termBoundsTTL, func(fetchCtx context.Context) (termDateRange, error) {
			q := url.Values{}
			if targetTerm != "" {
				q.Set("semester", targetTerm)
			}
			raw, err := p.postAPI(fetchCtx, client, claims.UpstreamToken, "/getGgjxzlDate", q)
			if err != nil {
				return termDateRange{}, err
			}
			var env struct {
				envelopeMeta
				Data []struct {
					Start string `json:"startDate"`
					End   string `json:"endDate"`
				} `json:"data"`
			}
			if err := decodeAPIResponse(raw, &env, "Invalid term date bounds response"); err != nil {
				return termDateRange{}, err
			}
			if cErr := env.checkError(); cErr != nil {
				return termDateRange{}, cErr
			}
			if len(env.Data) == 0 {
				return termDateRange{}, errors.New("empty term date bounds")
			}
			sDate := normalizeCommaDate(env.Data[0].Start)
			eDate := normalizeCommaDate(env.Data[0].End)
			if sDate == "" && eDate == "" {
				return termDateRange{}, errors.New("empty startDate and endDate")
			}
			return termDateRange{StartDate: sDate, EndDate: eDate}, nil
		})
		if isUnauthorizedErr(dateErr) {
			cancel()
		}
	}()
	wg.Wait()

	for _, gErr := range []error{campErr, bldgErr, dateErr} {
		if isUnauthorizedErr(gErr) {
			return model.ClassroomMetaResponse{}, gErr
		}
	}
	if !liveHit {
		// Verify upstream session token even when all metadata subcalls served from cache.
		if _, liveErr := p.postAPI(ctx, client, claims.UpstreamToken, "/currentTerm", nil); isUnauthorizedErr(liveErr) {
			return model.ClassroomMetaResponse{}, liveErr
		}
	}
	if bldgErr != nil && campErr != nil && dateErr != nil {
		return model.ClassroomMetaResponse{}, bldgErr
	}
	if trimmedCampus := strings.TrimSpace(campusID); trimmedCampus != "" && campErr == nil && !hasOptionID(campuses, trimmedCampus) && !cache.IsForceRefresh(ctx) {
		p.optCache.Delete("campuses|" + baseKey)
		if freshCampuses, fErr := p.fetchCampusOptions(cache.WithForceRefresh(ctx), client, baseKey, claims.UpstreamToken); fErr == nil {
			campuses = freshCampuses
		} else if isUnauthorizedErr(fErr) {
			return model.ClassroomMetaResponse{}, fErr
		}
	}
	return model.ClassroomMetaResponse{
		TermID:    targetTerm,
		CampusID:  strings.TrimSpace(campusID),
		StartDate: bounds.StartDate,
		EndDate:   bounds.EndDate,
		Campuses:  nonNilOptions(append([]model.NamedOption(nil), campuses...)),
		Buildings: nonNilOptions(append([]model.NamedOption(nil), buildings...)),
		TimeSlots: append([]model.TimeSlot(nil), spec.TimeSlots...),
	}, nil
}

type rawIdleClassroomLeaf struct {
	Name       string     `json:"classroomname"`
	SeatNumber flexString `json:"seatnumber"`
	Floor      flexString `json:"lc"`
	Occupied   string     `json:"zyjc"`
}

func (p *Provider) fetchIdleClassroomsSingle(
	ctx context.Context,
	client *httpclient.Client,
	token, date, nodeID, campusID, buildingID string,
) ([]model.IdleClassroomItem, error) {
	q := url.Values{}
	q.Set("date", date)
	q.Set("nodeId", nodeID)
	q.Set("campusId", campusID)
	q.Set("buildingId", buildingID)

	raw, err := p.postAPI(ctx, client, token, "/student/getIdleClassroom", q)
	if err != nil {
		return nil, err
	}
	var env struct {
		envelopeMeta
		Data []struct {
			rawIdleClassroomLeaf
			BuildingName  string                 `json:"teachingBuildingName"`
			ClassroomList []rawIdleClassroomLeaf `json:"classroomList"`
		} `json:"data"`
	}
	if err := decodeAPIResponse(raw, &env, "Invalid idle classrooms response"); err != nil {
		return nil, err
	}
	if err := env.checkError(); err != nil {
		return nil, err
	}
	items := make([]model.IdleClassroomItem, 0, len(env.Data))
	for _, d := range env.Data {
		if len(d.ClassroomList) > 0 {
			prefix := strings.TrimSpace(d.BuildingName)
			for _, sub := range d.ClassroomList {
				name := strings.TrimSpace(sub.Name)
				if name == "" {
					continue
				}
				if prefix != "" && !strings.HasPrefix(name, prefix) {
					name = prefix + " " + name
				}
				items = append(items, model.IdleClassroomItem{
					Name:             name,
					SeatCount:        string(sub.SeatNumber),
					Floor:            string(sub.Floor),
					OccupiedSections: sub.Occupied,
				})
			}
			continue
		}
		if strings.TrimSpace(d.Name) == "" {
			continue
		}
		items = append(items, model.IdleClassroomItem{
			Name:             d.Name,
			SeatCount:        string(d.SeatNumber),
			Floor:            string(d.Floor),
			OccupiedSections: d.Occupied,
		})
	}
	return items, nil
}

func deduplicateIdleClassrooms(items []model.IdleClassroomItem) []model.IdleClassroomItem {
	seen := make(map[string]struct{}, len(items))
	out := make([]model.IdleClassroomItem, 0, len(items))
	for _, it := range items {
		key := it.Name + "\x00" + it.Floor + "\x00" + it.SeatCount
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, it)
	}
	return out
}

func occupiedSectionsOverlap(occupied string, targetWeekday, startNode, endNode int) bool {
	if targetWeekday < 1 || targetWeekday > 7 || startNode < 1 || endNode < startNode {
		return false
	}
	trimmed := strings.TrimSpace(occupied)
	if trimmed == "" {
		return false
	}
	tokens := strings.FieldsFunc(trimmed, func(r rune) bool {
		return r == ',' || r == ';' || r == ' ' || r == '\t' || r == '、'
	})
	for _, rawTok := range tokens {
		tok := strings.TrimSpace(rawTok)
		if len(tok) != 3 {
			continue
		}
		wd, errW := strconv.Atoi(tok[:1])
		sec, errS := strconv.Atoi(tok[1:])
		if errW == nil && errS == nil && wd == targetWeekday && sec >= startNode && sec <= endNode {
			return true
		}
	}
	return false
}

func filterIdleClassrooms(items []model.IdleClassroomItem, date, startNode, endNode string) []model.IdleClassroomItem {
	out := make([]model.IdleClassroomItem, 0, len(items))
	var targetWeekday int
	if dt, err := time.Parse("2006-01-02", strings.TrimSpace(date)); err == nil {
		targetWeekday = int(dt.Weekday())
		if targetWeekday == 0 {
			targetWeekday = 7
		}
	}
	sNum, errS := strconv.Atoi(strings.TrimSpace(startNode))
	eNum, errE := strconv.Atoi(strings.TrimSpace(endNode))
	checkOverlap := targetWeekday >= 1 && targetWeekday <= 7 && errS == nil && errE == nil && sNum >= 1 && eNum >= sNum

	for _, it := range items {
		if checkOverlap && occupiedSectionsOverlap(it.OccupiedSections, targetWeekday, sNum, eNum) {
			continue
		}
		out = append(out, it)
	}
	return out
}

func (p *Provider) FetchIdleClassrooms(ctx context.Context, spec config.SchoolSpec, claims auth.SessionClaims, _termID, date, startNode, endNode, campusID, buildingID string) (model.IdleClassroomsResponse, error) {
	client, err := p.statelessClient(spec.BaseURL)
	if err != nil {
		return model.IdleClassroomsResponse{}, err
	}
	sNode := padTwoDigits(startNode)
	eNode := padTwoDigits(endNode)
	nodeID := sNode + eNode
	trimmedBuilding := strings.TrimSpace(buildingID)
	trimmedCampus := strings.TrimSpace(campusID)
	baseKey := strings.TrimRight(strings.TrimSpace(spec.BaseURL), "/")

	var items []model.IdleClassroomItem
	if trimmedBuilding != "" {
		items, err = p.fetchIdleClassroomsSingle(ctx, client, claims.UpstreamToken, date, nodeID, trimmedCampus, trimmedBuilding)
		if err != nil {
			return model.IdleClassroomsResponse{}, err
		}
	} else {
		_, needsBuilding := p.idleRequiresBuilding.Load(baseKey)
		if !needsBuilding {
			items, err = p.fetchIdleClassroomsSingle(ctx, client, claims.UpstreamToken, date, nodeID, trimmedCampus, "")
			if err != nil {
				return model.IdleClassroomsResponse{}, err
			}
		}
		if needsBuilding || len(items) == 0 {
			buildings, bErr := p.fetchBuildingOptions(ctx, client, baseKey, claims.UpstreamToken, trimmedCampus)
			if bErr != nil {
				if isUnauthorizedErr(bErr) || (needsBuilding && len(items) == 0) {
					return model.IdleClassroomsResponse{}, bErr
				}
			}
			if bErr == nil && len(buildings) > 0 {
				subCtx, cancelLoop := context.WithCancel(ctx)
				defer cancelLoop()

				results := make([][]model.IdleClassroomItem, len(buildings))
				errs := make([]error, len(buildings))
				sem := make(chan struct{}, maxConcurrentBuildings)
				var wg sync.WaitGroup
				for idx, b := range buildings {
					wg.Add(1)
					go func(i int, bID string) {
						defer wg.Done()
						select {
						case sem <- struct{}{}:
						case <-subCtx.Done():
							errs[i] = classifyContextErr(subCtx.Err())
							return
						}
						defer func() { <-sem }()
						list, qErr := p.fetchIdleClassroomsSingle(subCtx, client, claims.UpstreamToken, date, nodeID, trimmedCampus, bID)
						if qErr != nil {
							errs[i] = qErr
							if isUnauthorizedErr(qErr) {
								cancelLoop()
							}
							return
						}
						results[i] = list
					}(idx, b.ID)
				}
				wg.Wait()

				var firstErr error
				var anySucceeded bool
				for _, qErr := range errs {
					if isUnauthorizedErr(qErr) {
						return model.IdleClassroomsResponse{}, qErr
					}
					if qErr != nil && firstErr == nil {
						firstErr = qErr
					} else if qErr == nil {
						anySucceeded = true
					}
				}
				if !anySucceeded && firstErr != nil {
					return model.IdleClassroomsResponse{}, firstErr
				}
				merged := make([]model.IdleClassroomItem, 0)
				for _, list := range results {
					merged = append(merged, list...)
				}
				merged = deduplicateIdleClassrooms(merged)
				if len(merged) > 0 {
					p.idleRequiresBuilding.Store(baseKey, true)
					items = merged
				} else if needsBuilding && len(items) == 0 {
					items = []model.IdleClassroomItem{}
				}
			}
		}
	}

	items = filterIdleClassrooms(items, date, startNode, endNode)

	return model.IdleClassroomsResponse{
		Date:       date,
		StartNode:  sNode,
		EndNode:    eNode,
		CampusID:   trimmedCampus,
		BuildingID: trimmedBuilding,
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

type envelopeMeta struct {
	Code         flexString `json:"code"`
	ErrorCode    flexString `json:"errorCode"`
	Msg          string     `json:"Msg"`
	MsgLower     string     `json:"msg"`
	Message      string     `json:"message"`
	ErrorMessage string     `json:"errorMessage"`
}

func (e envelopeMeta) checkError() error {
	return checkEnvelopeError(
		string(e.Code),
		string(e.ErrorCode),
		firstNonEmpty(e.Msg, e.MsgLower, e.Message, e.ErrorMessage),
	)
}

func decodeAPIResponse(raw []byte, dst any, invalidMsg string) error {
	if err := json.Unmarshal(raw, dst); err != nil {
		if envErr := checkRawEnvelope(raw); envErr != nil {
			return envErr
		}
		return model.NewAPIError(http.StatusBadGateway, "UPSTREAM_ERROR", invalidMsg, err)
	}
	return nil
}

func isUnauthorizedErr(err error) bool {
	if err == nil {
		return false
	}
	var apiErr *model.APIError
	return errors.As(err, &apiErr) && apiErr.HTTPStatus == http.StatusUnauthorized
}

func classifyContextErr(err error) error {
	if errors.Is(err, context.DeadlineExceeded) {
		return model.NewAPIError(http.StatusGatewayTimeout, "UPSTREAM_TIMEOUT", "Upstream request timed out", err)
	}
	return model.NewAPIError(http.StatusBadGateway, "UPSTREAM_ERROR", "Upstream request canceled", err)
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

func checkRawEnvelope(raw []byte) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil
	}
	if trimmed[0] == '{' {
		var env envelopeMeta
		if err := json.Unmarshal(trimmed, &env); err == nil {
			return env.checkError()
		}
		return nil
	}
	lower := strings.ToLower(string(trimmed))
	if strings.Contains(lower, "<html") && (strings.Contains(lower, "login") || strings.Contains(lower, "登录")) {
		return model.NewAPIError(http.StatusUnauthorized, "SESSION_EXPIRED", "Upstream redirected to login page", nil)
	}
	return nil
}

func isSessionExpiredMsg(msg string) bool {
	lower := strings.ToLower(msg)
	return strings.Contains(lower, "token") ||
		strings.Contains(lower, "unauthorized") ||
		strings.Contains(msg, "未授权") ||
		strings.Contains(msg, "无权") ||
		strings.Contains(msg, "登录") ||
		strings.Contains(msg, "失效") ||
		strings.Contains(msg, "过期") ||
		strings.Contains(msg, "认证")
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}
