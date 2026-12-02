package api

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"xykcb-server/internal/auth"
	"xykcb-server/internal/bridge"
	"xykcb-server/internal/cache"
	"xykcb-server/internal/config"
	"xykcb-server/internal/model"
	"xykcb-server/internal/providers"
	"xykcb-server/internal/providers/qzjsxsd"
	"xykcb-server/internal/providers/qznjwhd"
)

const (
	maxRequestBodyBytes    = 1 << 20 // 1 MiB
	minGzipBytes           = 1024
	maxPooledBufferBytes   = 256 << 10
	headerCredential       = "X-XYKCB-Credential"
	headerRefresh          = "X-XYKCB-Refresh"
	headerSessionToken     = "X-XYKCB-Session-Token"
	headerSessionExpiresAt = "X-XYKCB-Session-Expires-At"
)

var (
	jsonBufPool = sync.Pool{
		New: func() any {
			return new(bytes.Buffer)
		},
	}
	gzipWriterPool = sync.Pool{
		New: func() any {
			gw, _ := gzip.NewWriterLevel(io.Discard, gzip.BestSpeed)
			return gw
		},
	}
)

// Dependencies holds injectable components for the v1 HTTP router.
type Dependencies struct {
	Codec                *auth.Codec
	CredentialCipher     *auth.CredentialCipher
	LookupSchool         func(string) (config.SchoolSpec, bool)
	ListSchools          func() []model.SchoolSummary
	Registry             *providers.Registry
	Bridge               *bridge.Client
	BridgeAllowedOrigins []string
	BridgeRateLimitMax   int
	Now                  func() time.Time
}

var (
	defaultHandlerOnce sync.Once
	defaultHandlerInst http.Handler
)

func loadBridgeAllowedOriginsFromEnv() []string {
	raw := strings.TrimSpace(os.Getenv("XYKCB_BRIDGE_ALLOWED_ORIGINS"))
	if raw == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		trimmed := strings.TrimSpace(p)
		if trimmed != "" {
			out = append(out, trimmed)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func validatePartialBridgeEnv(bridgeClient *bridge.Client, allowedOrigins []string) {
	repeaterURL := strings.TrimSpace(os.Getenv("XYKCB_REPEATER_URL"))
	apiKey := strings.TrimSpace(os.Getenv("XYKCB_REPEATER_API_KEY"))
	publicWSURL := strings.TrimSpace(os.Getenv("XYKCB_REPEATER_PUBLIC_WS_URL"))
	rawOrigins := strings.TrimSpace(os.Getenv("XYKCB_BRIDGE_ALLOWED_ORIGINS"))

	anySet := repeaterURL != "" || apiKey != "" || publicWSURL != "" || rawOrigins != ""
	if !anySet {
		return
	}

	var issues []string
	if repeaterURL == "" {
		issues = append(issues, "XYKCB_REPEATER_URL(missing)")
	} else if u, err := url.Parse(repeaterURL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		issues = append(issues, "XYKCB_REPEATER_URL(invalid)")
	}
	if apiKey == "" {
		issues = append(issues, "XYKCB_REPEATER_API_KEY(missing)")
	}
	if publicWSURL == "" {
		issues = append(issues, "XYKCB_REPEATER_PUBLIC_WS_URL(missing)")
	} else if bridgeClient == nil || !bridgeClient.Enabled() {
		if repeaterURL != "" && apiKey != "" {
			issues = append(issues, "XYKCB_REPEATER_PUBLIC_WS_URL(invalid)")
		} else if pu, err := url.Parse(publicWSURL); err != nil || (!strings.EqualFold(pu.Scheme, "ws") && !strings.EqualFold(pu.Scheme, "wss")) || pu.Host == "" {
			issues = append(issues, "XYKCB_REPEATER_PUBLIC_WS_URL(invalid)")
		}
	}
	if len(allowedOrigins) == 0 {
		issues = append(issues, "XYKCB_BRIDGE_ALLOWED_ORIGINS(missing)")
	}
	if len(issues) > 0 {
		slog.Error("miniapp bridge is partially configured and disabled; missing or invalid env vars", "issues", strings.Join(issues, ", "))
	}
}

// NewDefaultHandler constructs (and caches) the production HTTP handler for Cloud Functions.
func NewDefaultHandler() http.Handler {
	defaultHandlerOnce.Do(func() {
		codec := auth.DefaultCodec()
		credCipher := auth.DefaultCredentialCipher()
		bridgeClient := bridge.DefaultClient()
		allowedOrigins := loadBridgeAllowedOriginsFromEnv()
		validatePartialBridgeEnv(bridgeClient, allowedOrigins)
		reg := providers.NewRegistry(map[config.DriverType]providers.Provider{
			config.DriverQZNJWHD: qznjwhd.New(codec),
			config.DriverQZJXSXD: qzjsxsd.New(codec),
		})
		defaultHandlerInst = NewHandler(Dependencies{
			Codec:                codec,
			CredentialCipher:     credCipher,
			LookupSchool:         config.Lookup,
			ListSchools:          config.ListSummaries,
			Registry:             reg,
			Bridge:               bridgeClient,
			BridgeAllowedOrigins: allowedOrigins,
		})
	})
	return defaultHandlerInst
}

// ServeFixedRoute serves a specific v1 route regardless of whether the hosting gateway
// passes the full path or strips the directory mount prefix.
func ServeFixedRoute(routePath string, w http.ResponseWriter, r *http.Request) {
	if r == nil {
		http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
		return
	}
	reqCopy := *r
	if r.URL != nil {
		u := *r.URL
		u.Path = routePath
		reqCopy.URL = &u
	} else {
		reqCopy.URL = &url.URL{Path: routePath}
	}
	NewDefaultHandler().ServeHTTP(w, &reqCopy)
}

// NewHandler creates an HTTP handler backed by the provided dependencies.
func NewHandler(deps Dependencies) http.Handler {
	if deps.CredentialCipher == nil {
		panic("api.NewHandler requires non-nil CredentialCipher")
	}
	var schools []model.SchoolSummary
	if deps.ListSchools != nil {
		schools = deps.ListSchools()
	}
	healthResp := buildCachedStaticResponse(map[string]string{
		"service": "xykcb-server",
		"version": "v1",
		"status":  "healthy",
	})
	healthResp.etag = ""
	s := &server{
		deps:            deps,
		reloginInFlight: make(map[string]*reloginCall),
		bridgeHitsByIP:  make(map[string][]time.Time),
		healthResp:      healthResp,
		schoolsResp:     buildCachedStaticResponse(model.SchoolsResponse{Schools: schools}),
		publicKeyResp:   buildCachedStaticResponse(deps.CredentialCipher.PublicKey()),
	}
	return s.withMiddleware(http.HandlerFunc(s.route))
}

type cachedStaticResponse struct {
	body     []byte
	gzipBody []byte
	etag     string
}

type reloginResult struct {
	claims    auth.SessionClaims
	token     string
	expiresAt int64
	err       error
}

type reloginCall struct {
	done chan struct{}
	res  reloginResult
}

type server struct {
	deps             Dependencies
	reloginMu        sync.Mutex
	reloginInFlight  map[string]*reloginCall
	bridgeLimitMu    sync.Mutex
	bridgeHitsByIP   map[string][]time.Time
	bridgeGlobalHits []time.Time
	healthResp       cachedStaticResponse
	schoolsResp      cachedStaticResponse
	publicKeyResp    cachedStaticResponse
}

func wantsForceRefresh(r *http.Request) bool {
	if r == nil {
		return false
	}
	if r.URL != nil {
		q := strings.TrimSpace(r.URL.Query().Get("refresh"))
		if q == "1" || strings.EqualFold(q, "true") {
			return true
		}
	}
	h := strings.TrimSpace(r.Header.Get(headerRefresh))
	return h == "1" || strings.EqualFold(h, "true")
}

func (s *server) withMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := "/"
		if r.URL != nil {
			path = strings.TrimRight(r.URL.Path, "/")
			if path == "" {
				path = "/"
			}
		}
		if path == "/api/v1/miniapp/bridge/session" {
			s.setBridgeCORSHeaders(w, r)
		} else {
			setCORSHeaders(w)
		}
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if wantsForceRefresh(r) {
			r = r.WithContext(cache.WithForceRefresh(r.Context()))
		}
		defer func() {
			if rec := recover(); rec != nil {
				slog.Error("panic recovered in handler", "panic", rec, "path", path)
				writeError(w, r, model.NewAPIError(http.StatusInternalServerError, "INTERNAL_ERROR", "Internal server error", nil))
			}
		}()
		next.ServeHTTP(w, r)
	})
}

func (s *server) route(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimRight(r.URL.Path, "/")
	if path == "" {
		path = "/"
	}

	switch path {
	case "/", "/health", "/api/v1/health":
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			writeMethodNotAllowed(w, r)
			return
		}
		if r.Method == http.MethodHead {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("X-Content-Type-Options", "nosniff")
			w.Header().Set("Vary", "Accept-Encoding")
			w.WriteHeader(http.StatusOK)
			return
		}
		s.serveCachedJSON(w, r, s.healthResp, "no-store")
	case "/api/v1/schools":
		if r.Method != http.MethodGet {
			writeMethodNotAllowed(w, r)
			return
		}
		s.serveCachedJSON(w, r, s.schoolsResp, "public, max-age=3600, s-maxage=86400")
	case "/api/v1/auth/public-key":
		if r.Method != http.MethodGet {
			writeMethodNotAllowed(w, r)
			return
		}
		s.handleAuthPublicKey(w, r)
	case "/api/v1/auth/captcha":
		if r.Method != http.MethodGet {
			writeMethodNotAllowed(w, r)
			return
		}
		s.handleCaptcha(w, r)
	case "/api/v1/auth/login":
		if r.Method != http.MethodPost {
			writeMethodNotAllowed(w, r)
			return
		}
		s.handleLogin(w, r)
	case "/api/v1/me":
		if r.Method != http.MethodGet {
			writeMethodNotAllowed(w, r)
			return
		}
		s.handleProfile(w, r)
	case "/api/v1/terms":
		if r.Method != http.MethodGet {
			writeMethodNotAllowed(w, r)
			return
		}
		s.handleTerms(w, r)
	case "/api/v1/schedule":
		if r.Method != http.MethodGet {
			writeMethodNotAllowed(w, r)
			return
		}
		s.handleSchedule(w, r)
	case "/api/v1/grades":
		if r.Method != http.MethodGet {
			writeMethodNotAllowed(w, r)
			return
		}
		s.handleGrades(w, r)
	case "/api/v1/social-grades":
		if r.Method != http.MethodGet {
			writeMethodNotAllowed(w, r)
			return
		}
		s.handleSocialGrades(w, r)
	case "/api/v1/exams":
		if r.Method != http.MethodGet {
			writeMethodNotAllowed(w, r)
			return
		}
		s.handleExams(w, r)
	case "/api/v1/training-plan":
		if r.Method != http.MethodGet {
			writeMethodNotAllowed(w, r)
			return
		}
		s.handleTrainingPlan(w, r)
	case "/api/v1/teaching-progress":
		if r.Method != http.MethodGet {
			writeMethodNotAllowed(w, r)
			return
		}
		s.handleTeachingProgress(w, r)
	case "/api/v1/academic-warnings":
		if r.Method != http.MethodGet {
			writeMethodNotAllowed(w, r)
			return
		}
		s.handleAcademicWarnings(w, r)
	case "/api/v1/textbooks":
		if r.Method != http.MethodGet {
			writeMethodNotAllowed(w, r)
			return
		}
		s.handleTextbooks(w, r)
	case "/api/v1/classrooms/meta":
		if r.Method != http.MethodGet {
			writeMethodNotAllowed(w, r)
			return
		}
		s.handleClassroomMeta(w, r)
	case "/api/v1/classrooms/idle":
		if r.Method != http.MethodGet {
			writeMethodNotAllowed(w, r)
			return
		}
		s.handleIdleClassrooms(w, r)
	case "/api/v1/miniapp/bridge/session":
		switch r.Method {
		case http.MethodPost:
			s.handleMiniappBridgeCreate(w, r)
		case http.MethodDelete:
			s.handleMiniappBridgeDelete(w, r)
		default:
			writeMethodNotAllowed(w, r)
		}
	default:
		if r.Method == http.MethodGet && !strings.HasPrefix(path, "/api/") && strings.Contains(r.Header.Get("Accept"), "text/html") {
			http.Redirect(w, r, "/404.html", http.StatusFound)
			return
		}
		writeError(w, r, model.NewAPIError(http.StatusNotFound, "NOT_FOUND", "Endpoint not found", nil))
	}
}

func buildCachedStaticResponse(payload any) cachedStaticResponse {
	body, err := json.Marshal(model.Response{
		Code: "OK",
		Data: payload,
	})
	if err != nil {
		return cachedStaticResponse{}
	}
	var gzipBody []byte
	var gzBuf bytes.Buffer
	if gw, gzErr := gzip.NewWriterLevel(&gzBuf, gzip.BestSpeed); gzErr == nil {
		_, wErr := gw.Write(body)
		cErr := gw.Close()
		if wErr == nil && cErr == nil && gzBuf.Len() < len(body) {
			gzipBody = append([]byte(nil), gzBuf.Bytes()...)
		}
	}
	sum := sha256.Sum256(body)
	return cachedStaticResponse{
		body:     body,
		gzipBody: gzipBody,
		etag:     `W/"` + hex.EncodeToString(sum[:8]) + `"`,
	}
}

func acceptsGzip(r *http.Request) bool {
	if r == nil {
		return false
	}
	for _, item := range strings.Split(r.Header.Get("Accept-Encoding"), ",") {
		part := strings.TrimSpace(item)
		if part == "" {
			continue
		}
		enc, params, hasSemi := strings.Cut(part, ";")
		if !strings.EqualFold(strings.TrimSpace(enc), "gzip") {
			continue
		}
		if hasSemi {
			for _, p := range strings.Split(params, ";") {
				k, v, ok := strings.Cut(p, "=")
				if ok && strings.EqualFold(strings.TrimSpace(k), "q") {
					if q, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil && q <= 0 {
						return false
					}
				}
			}
		}
		return true
	}
	return false
}

func getBuffer() *bytes.Buffer {
	buf := jsonBufPool.Get().(*bytes.Buffer)
	buf.Reset()
	return buf
}

func putBuffer(buf *bytes.Buffer) {
	if buf == nil || buf.Cap() > maxPooledBufferBytes {
		return
	}
	buf.Reset()
	jsonBufPool.Put(buf)
}

func etagMatches(ifNoneMatch, target string) bool {
	if target == "" {
		return false
	}
	raw := strings.TrimSpace(ifNoneMatch)
	if raw == "" {
		return false
	}
	if raw == "*" {
		return true
	}
	normTarget := strings.TrimPrefix(target, "W/")
	for _, part := range strings.Split(raw, ",") {
		cand := strings.TrimSpace(part)
		cand = strings.TrimPrefix(cand, "W/")
		if cand == normTarget {
			return true
		}
	}
	return false
}

func (s *server) serveCachedJSON(w http.ResponseWriter, r *http.Request, cached cachedStaticResponse, cacheControl string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", cacheControl)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Vary", "Accept-Encoding")
	if cached.etag != "" {
		w.Header().Set("ETag", cached.etag)
		if etagMatches(r.Header.Get("If-None-Match"), cached.etag) {
			w.WriteHeader(http.StatusNotModified)
			return
		}
	}
	out := cached.body
	if acceptsGzip(r) && len(cached.gzipBody) > 0 {
		w.Header().Set("Content-Encoding", "gzip")
		out = cached.gzipBody
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(out)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(out)
}

func (s *server) handleAuthPublicKey(w http.ResponseWriter, r *http.Request) {
	cc := "public, max-age=60, s-maxage=60"
	if strings.TrimSpace(r.URL.Query().Get("refresh")) != "" {
		cc = "no-store"
	}
	s.serveCachedJSON(w, r, s.publicKeyResp, cc)
}

func (s *server) handleCaptcha(w http.ResponseWriter, r *http.Request) {
	schoolID := strings.TrimSpace(r.URL.Query().Get("school"))
	if schoolID == "" {
		writeError(w, r, model.NewAPIError(http.StatusBadRequest, "BAD_REQUEST", "Missing required query parameter: school", nil))
		return
	}
	spec, prov, err := s.resolveProvider(schoolID)
	if err != nil {
		writeError(w, r, err)
		return
	}
	ch, err := prov.FetchCaptcha(r.Context(), spec)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeOK(w, r, ch)
}

func (s *server) handleLogin(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBodyBytes)
	var req model.LoginRequest
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(&req); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeError(w, r, model.NewAPIError(http.StatusRequestEntityTooLarge, "PAYLOAD_TOO_LARGE", "Request body exceeds maximum allowed size", err))
			return
		}
		writeError(w, r, model.NewAPIError(http.StatusBadRequest, "BAD_REQUEST", "Invalid JSON request body", err))
		return
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		writeError(w, r, model.NewAPIError(http.StatusBadRequest, "BAD_REQUEST", "Request body must contain a single JSON object", nil))
		return
	}

	req.EncryptedCredential = strings.TrimSpace(req.EncryptedCredential)
	if req.EncryptedCredential == "" {
		writeError(w, r, model.NewAPIError(http.StatusBadRequest, "BAD_REQUEST", "encryptedCredential is required", nil))
		return
	}

	payload, err := s.deps.CredentialCipher.DecryptPayload(req.EncryptedCredential)
	if err != nil {
		writeError(w, r, err)
		return
	}
	req.School = payload.School
	req.Account = payload.Account
	req.Password = payload.Password
	req.SkipProfile = false

	spec, prov, err := s.resolveProvider(req.School)
	if err != nil {
		writeError(w, r, err)
		return
	}
	claims, profile, err := prov.Login(r.Context(), spec, req)
	if err != nil {
		writeError(w, r, err)
		return
	}

	sessionToken, exp, err := s.deps.Codec.SealSession(claims)
	if err != nil {
		writeError(w, r, model.NewAPIError(http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to issue session token", err))
		return
	}
	writeOK(w, r, model.LoginResponse{
		SessionToken: sessionToken,
		ExpiresAt:    exp,
		School:       spec.ID,
		Account:      claims.Account,
		User:         profile,
	})
}

func requireCapability(spec config.SchoolSpec, capability, label string) error {
	if !spec.HasCapability(capability) {
		return model.NewAPIError(http.StatusNotImplemented, "UNSUPPORTED_CAPABILITY", label+" endpoint is not supported for this school", nil)
	}
	return nil
}

func (s *server) handleProfile(w http.ResponseWriter, r *http.Request) {
	authCtx, err := s.authenticateSession(r)
	if err != nil {
		writeError(w, r, err)
		return
	}
	if err := requireCapability(authCtx.spec, "profile", "Profile"); err != nil {
		writeError(w, r, err)
		return
	}
	s.runWithAutoRelogin(w, r, authCtx, func(c auth.SessionClaims) (any, error) {
		return authCtx.prov.FetchProfile(r.Context(), authCtx.spec, c)
	})
}

func (s *server) handleTerms(w http.ResponseWriter, r *http.Request) {
	authCtx, err := s.authenticateSession(r)
	if err != nil {
		writeError(w, r, err)
		return
	}
	if err := requireCapability(authCtx.spec, "terms", "Terms"); err != nil {
		writeError(w, r, err)
		return
	}
	s.runWithAutoRelogin(w, r, authCtx, func(c auth.SessionClaims) (any, error) {
		return authCtx.prov.FetchTerms(r.Context(), authCtx.spec, c)
	})
}

func (s *server) handleSchedule(w http.ResponseWriter, r *http.Request) {
	authCtx, err := s.authenticateSession(r)
	if err != nil {
		writeError(w, r, err)
		return
	}
	if err := requireCapability(authCtx.spec, "schedule", "Schedule"); err != nil {
		writeError(w, r, err)
		return
	}
	q := r.URL.Query()
	termID := strings.TrimSpace(q.Get("termId"))
	scope := strings.ToLower(strings.TrimSpace(q.Get("scope")))
	if scope == "" {
		scope = "term"
	}
	if scope != "term" && scope != "all" {
		writeError(w, r, model.NewAPIError(http.StatusBadRequest, "BAD_REQUEST", "Invalid scope parameter; expected 'term' or 'all'", nil))
		return
	}
	s.runWithAutoRelogin(w, r, authCtx, func(c auth.SessionClaims) (any, error) {
		return authCtx.prov.FetchSchedule(r.Context(), authCtx.spec, c, termID, scope)
	})
}

func (s *server) handleGrades(w http.ResponseWriter, r *http.Request) {
	authCtx, err := s.authenticateSession(r)
	if err != nil {
		writeError(w, r, err)
		return
	}
	if err := requireCapability(authCtx.spec, "grades", "Grades"); err != nil {
		writeError(w, r, err)
		return
	}
	q := r.URL.Query()
	termID := strings.TrimSpace(q.Get("termId"))
	mode := strings.ToLower(strings.TrimSpace(q.Get("mode")))
	if mode == "" {
		mode = "all"
	}
	if mode != "all" && mode != "best" {
		writeError(w, r, model.NewAPIError(http.StatusBadRequest, "BAD_REQUEST", "Invalid mode parameter; expected 'all' or 'best'", nil))
		return
	}
	s.runWithAutoRelogin(w, r, authCtx, func(c auth.SessionClaims) (any, error) {
		return authCtx.prov.FetchGrades(r.Context(), authCtx.spec, c, termID, mode)
	})
}

func (s *server) handleExams(w http.ResponseWriter, r *http.Request) {
	authCtx, err := s.authenticateSession(r)
	if err != nil {
		writeError(w, r, err)
		return
	}
	if err := requireCapability(authCtx.spec, "exams", "Exams"); err != nil {
		writeError(w, r, err)
		return
	}
	q := r.URL.Query()
	termID := strings.TrimSpace(q.Get("termId"))
	query := strings.TrimSpace(q.Get("q"))
	s.runWithAutoRelogin(w, r, authCtx, func(c auth.SessionClaims) (any, error) {
		return authCtx.prov.FetchExams(r.Context(), authCtx.spec, c, termID, query)
	})
}

func (s *server) handleTrainingPlan(w http.ResponseWriter, r *http.Request) {
	authCtx, err := s.authenticateSession(r)
	if err != nil {
		writeError(w, r, err)
		return
	}
	if err := requireCapability(authCtx.spec, "training_plan", "Training plan"); err != nil {
		writeError(w, r, err)
		return
	}
	q := r.URL.Query()
	source := strings.ToLower(strings.TrimSpace(q.Get("source")))
	if source == "" {
		source = "guidance"
	}
	if source != "guidance" && source != "execution" {
		writeError(w, r, model.NewAPIError(http.StatusBadRequest, "BAD_REQUEST", "Invalid source parameter; expected 'guidance' or 'execution'", nil))
		return
	}
	termID := strings.TrimSpace(q.Get("termId"))
	nature := strings.TrimSpace(q.Get("nature"))
	attr := strings.TrimSpace(q.Get("attr"))
	query := strings.TrimSpace(q.Get("q"))
	s.runWithAutoRelogin(w, r, authCtx, func(c auth.SessionClaims) (any, error) {
		return authCtx.prov.FetchTrainingPlan(r.Context(), authCtx.spec, c, source, termID, nature, attr, query)
	})
}

func (s *server) handleSocialGrades(w http.ResponseWriter, r *http.Request) {
	authCtx, err := s.authenticateSession(r)
	if err != nil {
		writeError(w, r, err)
		return
	}
	if err := requireCapability(authCtx.spec, "social_grades", "Social grades"); err != nil {
		writeError(w, r, err)
		return
	}
	query := strings.TrimSpace(r.URL.Query().Get("q"))
	s.runWithAutoRelogin(w, r, authCtx, func(c auth.SessionClaims) (any, error) {
		return authCtx.prov.FetchSocialGrades(r.Context(), authCtx.spec, c, query)
	})
}

func (s *server) handleTeachingProgress(w http.ResponseWriter, r *http.Request) {
	authCtx, err := s.authenticateSession(r)
	if err != nil {
		writeError(w, r, err)
		return
	}
	if err := requireCapability(authCtx.spec, "teaching_progress", "Teaching progress"); err != nil {
		writeError(w, r, err)
		return
	}
	termID := strings.TrimSpace(r.URL.Query().Get("termId"))
	s.runWithAutoRelogin(w, r, authCtx, func(c auth.SessionClaims) (any, error) {
		return authCtx.prov.FetchTeachingProgress(r.Context(), authCtx.spec, c, termID)
	})
}

func (s *server) handleAcademicWarnings(w http.ResponseWriter, r *http.Request) {
	authCtx, err := s.authenticateSession(r)
	if err != nil {
		writeError(w, r, err)
		return
	}
	if err := requireCapability(authCtx.spec, "academic_warnings", "Academic warnings"); err != nil {
		writeError(w, r, err)
		return
	}
	s.runWithAutoRelogin(w, r, authCtx, func(c auth.SessionClaims) (any, error) {
		return authCtx.prov.FetchAcademicWarnings(r.Context(), authCtx.spec, c)
	})
}

func (s *server) handleTextbooks(w http.ResponseWriter, r *http.Request) {
	authCtx, err := s.authenticateSession(r)
	if err != nil {
		writeError(w, r, err)
		return
	}
	if err := requireCapability(authCtx.spec, "textbooks", "Textbooks"); err != nil {
		writeError(w, r, err)
		return
	}
	q := r.URL.Query()
	termID := strings.TrimSpace(q.Get("termId"))
	query := strings.TrimSpace(q.Get("q"))
	course := strings.TrimSpace(q.Get("course"))
	s.runWithAutoRelogin(w, r, authCtx, func(c auth.SessionClaims) (any, error) {
		return authCtx.prov.FetchTextbooks(r.Context(), authCtx.spec, c, termID, query, course)
	})
}

func (s *server) handleClassroomMeta(w http.ResponseWriter, r *http.Request) {
	authCtx, err := s.authenticateSession(r)
	if err != nil {
		writeError(w, r, err)
		return
	}
	if err := requireCapability(authCtx.spec, "classrooms", "Classroom metadata"); err != nil {
		writeError(w, r, err)
		return
	}
	q := r.URL.Query()
	campusID := strings.TrimSpace(q.Get("campusId"))
	termID := strings.TrimSpace(q.Get("termId"))
	s.runWithAutoRelogin(w, r, authCtx, func(c auth.SessionClaims) (any, error) {
		return authCtx.prov.FetchClassroomMeta(r.Context(), authCtx.spec, c, campusID, termID)
	})
}

func (s *server) handleIdleClassrooms(w http.ResponseWriter, r *http.Request) {
	authCtx, err := s.authenticateSession(r)
	if err != nil {
		writeError(w, r, err)
		return
	}
	if err := requireCapability(authCtx.spec, "classrooms", "Idle classrooms"); err != nil {
		writeError(w, r, err)
		return
	}
	q := r.URL.Query()
	date := strings.TrimSpace(q.Get("date"))
	startNode := strings.TrimSpace(q.Get("startNode"))
	endNode := strings.TrimSpace(q.Get("endNode"))
	if date == "" || startNode == "" || endNode == "" {
		writeError(w, r, model.NewAPIError(http.StatusBadRequest, "BAD_REQUEST", "date, startNode, and endNode are required", nil))
		return
	}
	if _, err := time.Parse("2006-01-02", date); err != nil {
		writeError(w, r, model.NewAPIError(http.StatusBadRequest, "BAD_REQUEST", "Invalid date format; expected YYYY-MM-DD", err))
		return
	}
	sNum, sErr := strconv.Atoi(startNode)
	eNum, eErr := strconv.Atoi(endNode)
	if sErr != nil || eErr != nil || sNum < 1 || eNum < sNum || eNum > 12 {
		writeError(w, r, model.NewAPIError(http.StatusBadRequest, "BAD_REQUEST", "Invalid startNode or endNode (expected 1..12 with startNode <= endNode)", nil))
		return
	}
	campusID := strings.TrimSpace(q.Get("campusId"))
	buildingID := strings.TrimSpace(q.Get("buildingId"))
	termID := strings.TrimSpace(q.Get("termId"))
	s.runWithAutoRelogin(w, r, authCtx, func(c auth.SessionClaims) (any, error) {
		return authCtx.prov.FetchIdleClassrooms(r.Context(), authCtx.spec, c, termID, date, startNode, endNode, campusID, buildingID)
	})
}

type authSessionContext struct {
	spec         config.SchoolSpec
	prov         providers.Provider
	claims       auth.SessionClaims
	hasToken     bool
	rawCred      string
	loginPayload *auth.CredentialPayload
}

func (s *server) authenticateSession(r *http.Request) (authSessionContext, error) {
	rawCred := strings.TrimSpace(r.Header.Get(headerCredential))
	if rawCred == "" {
		return authSessionContext{}, model.NewAPIError(http.StatusUnauthorized, "UNAUTHORIZED", "Missing X-XYKCB-Credential header", nil)
	}
	if err := s.deps.CredentialCipher.ValidateFormatAndKeyID(rawCred); err != nil {
		return authSessionContext{}, err
	}

	rawAuth := strings.TrimSpace(r.Header.Get("Authorization"))
	const prefix = "Bearer "
	if len(rawAuth) > len(prefix) && strings.EqualFold(rawAuth[:len(prefix)], prefix) {
		token := strings.TrimSpace(rawAuth[len(prefix):])
		if claims, err := s.deps.Codec.OpenSession(token); err == nil {
			spec, prov, err := s.resolveProvider(claims.School)
			if err != nil {
				return authSessionContext{}, err
			}
			return authSessionContext{
				spec:     spec,
				prov:     prov,
				claims:   claims,
				hasToken: true,
				rawCred:  rawCred,
			}, nil
		}
	}

	payload, err := s.deps.CredentialCipher.DecryptPayload(rawCred)
	if err != nil {
		return authSessionContext{}, err
	}
	spec, prov, err := s.resolveProvider(payload.School)
	if err != nil {
		return authSessionContext{}, err
	}
	return authSessionContext{
		spec:         spec,
		prov:         prov,
		hasToken:     false,
		rawCred:      rawCred,
		loginPayload: &payload,
	}, nil
}

func isSessionExpiredError(err error) bool {
	var apiErr *model.APIError
	if !errors.As(err, &apiErr) {
		return false
	}
	return apiErr.Code == "SESSION_EXPIRED" ||
		apiErr.Code == "UNAUTHORIZED" ||
		apiErr.HTTPStatus == http.StatusUnauthorized
}

func (s *server) loginSingleFlight(
	ctx context.Context,
	spec config.SchoolSpec,
	prov providers.Provider,
	payload auth.CredentialPayload,
) (reloginResult, error) {
	sum := sha256.Sum256([]byte(payload.Password))
	key := payload.School + "\x00" + payload.Account + "\x00" + hex.EncodeToString(sum[:])

	s.reloginMu.Lock()
	if s.reloginInFlight == nil {
		s.reloginInFlight = make(map[string]*reloginCall)
	}
	call, existing := s.reloginInFlight[key]
	if !existing {
		call = &reloginCall{done: make(chan struct{})}
		s.reloginInFlight[key] = call
	}
	s.reloginMu.Unlock()

	if !existing {
		go func() {
			defer func() {
				if rec := recover(); rec != nil {
					slog.Error("panic recovered in single-flight relogin", "panic", rec, "school", spec.ID)
					call.res = reloginResult{
						err: model.NewAPIError(http.StatusInternalServerError, "INTERNAL_ERROR", "Internal server error during session refresh", nil),
					}
				}
				s.reloginMu.Lock()
				if s.reloginInFlight[key] == call {
					delete(s.reloginInFlight, key)
				}
				s.reloginMu.Unlock()
				close(call.done)
			}()

			loginCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 25*time.Second)
			defer cancel()

			newClaims, _, err := prov.Login(loginCtx, spec, model.LoginRequest{
				School:      payload.School,
				Account:     payload.Account,
				Password:    payload.Password,
				SkipProfile: true,
			})
			if err != nil {
				call.res = reloginResult{err: err}
				return
			}
			newToken, newExp, err := s.deps.Codec.SealSession(newClaims)
			if err != nil {
				call.res = reloginResult{
					err: model.NewAPIError(http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to issue refreshed session token", err),
				}
				return
			}
			call.res = reloginResult{
				claims:    newClaims,
				token:     newToken,
				expiresAt: newExp,
			}
		}()
	}

	select {
	case <-call.done:
		return call.res, nil
	case <-ctx.Done():
		return reloginResult{}, model.NewAPIError(http.StatusRequestTimeout, "UPSTREAM_TIMEOUT", "Request canceled while refreshing session", ctx.Err())
	}
}

func emitSessionHeaders(w http.ResponseWriter, res reloginResult) {
	w.Header().Set(headerSessionToken, res.token)
	w.Header().Set(headerSessionExpiresAt, strconv.FormatInt(res.expiresAt, 10))
}

func (s *server) writeCaptchaRequiredOrSessionExpired(w http.ResponseWriter, r *http.Request, spec config.SchoolSpec, prov providers.Provider) {
	ch, err := prov.FetchCaptcha(r.Context(), spec)
	if err == nil {
		apiErr := model.NewAPIError(http.StatusPreconditionRequired, "CAPTCHA_REQUIRED", "Captcha verification is required to refresh session", nil)
		apiErr.Data = ch
		writeError(w, r, apiErr)
		return
	}
	writeError(w, r, model.NewAPIError(http.StatusUnauthorized, "SESSION_EXPIRED", "Session token expired", nil))
}

func (s *server) runWithAutoRelogin(
	w http.ResponseWriter,
	r *http.Request,
	ctx authSessionContext,
	fn func(auth.SessionClaims) (any, error),
) {
	if !ctx.hasToken {
		if ctx.spec.RequiresCaptcha {
			s.writeCaptchaRequiredOrSessionExpired(w, r, ctx.spec, ctx.prov)
			return
		}
		res, waitErr := s.loginSingleFlight(r.Context(), ctx.spec, ctx.prov, *ctx.loginPayload)
		if waitErr != nil {
			writeError(w, r, waitErr)
			return
		}
		if res.err != nil {
			writeError(w, r, res.err)
			return
		}
		emitSessionHeaders(w, res)
		data, err := fn(res.claims)
		if err != nil {
			writeError(w, r, err)
			return
		}
		writeOK(w, r, data)
		return
	}

	data, err := fn(ctx.claims)
	if err == nil {
		writeOK(w, r, data)
		return
	}
	if isSessionExpiredError(err) {
		if ctx.spec.RequiresCaptcha {
			s.writeCaptchaRequiredOrSessionExpired(w, r, ctx.spec, ctx.prov)
			return
		}
		password, decErr := s.deps.CredentialCipher.Decrypt(ctx.rawCred, ctx.claims.School, ctx.claims.Account)
		if decErr != nil {
			writeError(w, r, decErr)
			return
		}
		res, waitErr := s.loginSingleFlight(r.Context(), ctx.spec, ctx.prov, auth.CredentialPayload{
			School:   ctx.claims.School,
			Account:  ctx.claims.Account,
			Password: password,
		})
		if waitErr != nil {
			writeError(w, r, waitErr)
			return
		}
		if res.err != nil {
			writeError(w, r, res.err)
			return
		}
		emitSessionHeaders(w, res)
		retryData, retryErr := fn(res.claims)
		if retryErr != nil {
			writeError(w, r, retryErr)
			return
		}
		writeOK(w, r, retryData)
		return
	}
	writeError(w, r, err)
}

func (s *server) resolveProvider(schoolID string) (config.SchoolSpec, providers.Provider, error) {
	spec, ok := s.deps.LookupSchool(schoolID)
	if !ok {
		return config.SchoolSpec{}, nil, model.NewAPIError(http.StatusNotFound, "UNSUPPORTED_SCHOOL", "Unsupported school identifier", nil)
	}
	prov, err := s.deps.Registry.For(spec)
	if err != nil {
		return config.SchoolSpec{}, nil, err
	}
	return spec, prov, nil
}

func setCORSCommonHeaders(h http.Header) {
	h.Set("Access-Control-Allow-Methods", "GET, POST, DELETE, HEAD, OPTIONS")
	h.Set("Access-Control-Allow-Headers", "Content-Type, Authorization, X-XYKCB-Credential, X-XYKCB-Refresh")
	h.Set("Access-Control-Expose-Headers", "X-XYKCB-Session-Token, X-XYKCB-Session-Expires-At")
	h.Set("Access-Control-Max-Age", "86400")
}

func setCORSHeaders(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Access-Control-Allow-Origin", "*")
	setCORSCommonHeaders(h)
}

func containsWildcardOrigin(origins []string) bool {
	for _, o := range origins {
		if strings.TrimSpace(o) == "*" {
			return true
		}
	}
	return false
}

func originMatchesPattern(rawOrigin, pattern string) bool {
	rawOrigin = strings.TrimSpace(rawOrigin)
	pattern = strings.TrimSpace(pattern)
	if rawOrigin == "" || pattern == "" {
		return false
	}
	if pattern == "*" {
		return true
	}
	ou, err := url.Parse(rawOrigin)
	if err != nil || ou.Scheme == "" || ou.Host == "" {
		return false
	}
	pu, err := url.Parse(pattern)
	if err != nil || pu.Scheme == "" || pu.Host == "" {
		return false
	}
	if !strings.EqualFold(ou.Scheme, pu.Scheme) || !strings.EqualFold(ou.Hostname(), pu.Hostname()) {
		return false
	}
	// If pattern specifies an explicit port, require exact match; for localhost/127.0.0.1 without explicit port, allow any dev port.
	if pu.Port() != "" {
		return ou.Port() == pu.Port()
	}
	hostLower := strings.ToLower(ou.Hostname())
	if hostLower == "localhost" || hostLower == "127.0.0.1" {
		return true
	}
	return ou.Port() == "" || (strings.EqualFold(ou.Scheme, "https") && ou.Port() == "443") || (strings.EqualFold(ou.Scheme, "http") && ou.Port() == "80")
}

func (s *server) isOriginAllowed(rawOrigin string) bool {
	if len(s.deps.BridgeAllowedOrigins) == 0 {
		return false
	}
	if containsWildcardOrigin(s.deps.BridgeAllowedOrigins) {
		return true
	}
	for _, p := range s.deps.BridgeAllowedOrigins {
		if originMatchesPattern(rawOrigin, p) {
			return true
		}
	}
	return false
}

func (s *server) isBridgeCallerAuthorized(r *http.Request) bool {
	if len(s.deps.BridgeAllowedOrigins) == 0 {
		return false
	}
	if containsWildcardOrigin(s.deps.BridgeAllowedOrigins) {
		return true
	}
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin != "" {
		return s.isOriginAllowed(origin)
	}
	referer := strings.TrimSpace(r.Header.Get("Referer"))
	if referer != "" {
		if ru, err := url.Parse(referer); err == nil && ru.Scheme != "" && ru.Host != "" {
			refOrigin := ru.Scheme + "://" + ru.Host
			if s.isOriginAllowed(refOrigin) {
				return true
			}
			if strings.EqualFold(ru.Scheme, "https") && strings.EqualFold(ru.Hostname(), "servicewechat.com") {
				return true
			}
		}
	}
	if strings.TrimSpace(r.Header.Get(headerCredential)) != "" && strings.TrimSpace(r.Header.Get("Authorization")) != "" {
		return true
	}
	return false
}

func (s *server) setBridgeCORSHeaders(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	setCORSCommonHeaders(h)
	if len(s.deps.BridgeAllowedOrigins) == 0 {
		h.Add("Vary", "Origin")
		return
	}
	if containsWildcardOrigin(s.deps.BridgeAllowedOrigins) {
		h.Set("Access-Control-Allow-Origin", "*")
		return
	}
	h.Add("Vary", "Origin")
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin != "" && s.isOriginAllowed(origin) {
		h.Set("Access-Control-Allow-Origin", origin)
	}
}

func extractClientIP(r *http.Request) string {
	if xff := strings.TrimSpace(r.Header.Get("X-Forwarded-For")); xff != "" {
		first, _, _ := strings.Cut(xff, ",")
		if ip := strings.TrimSpace(first); ip != "" {
			return ip
		}
	}
	if xrip := strings.TrimSpace(r.Header.Get("X-Real-IP")); xrip != "" {
		return xrip
	}
	host, _, err := net.SplitHostPort(strings.TrimSpace(r.RemoteAddr))
	if err == nil && host != "" {
		return host
	}
	if r.RemoteAddr != "" {
		return strings.TrimSpace(r.RemoteAddr)
	}
	return "unknown"
}

func (s *server) allowBridgeCreate(r *http.Request) bool {
	now := time.Now()
	if s.deps.Now != nil {
		now = s.deps.Now()
	}
	perIPMax := s.deps.BridgeRateLimitMax
	if perIPMax <= 0 {
		perIPMax = 15
	}
	const (
		ipWindow     = 5 * time.Minute
		globalWindow = time.Minute
		globalMax    = 60
	)
	ip := extractClientIP(r)
	ipCutoff := now.Add(-ipWindow)
	globalCutoff := now.Add(-globalWindow)

	s.bridgeLimitMu.Lock()
	defer s.bridgeLimitMu.Unlock()

	filteredGlobal := s.bridgeGlobalHits[:0]
	for _, ts := range s.bridgeGlobalHits {
		if ts.After(globalCutoff) {
			filteredGlobal = append(filteredGlobal, ts)
		}
	}
	s.bridgeGlobalHits = filteredGlobal
	if len(s.bridgeGlobalHits) >= globalMax {
		return false
	}

	hits := s.bridgeHitsByIP[ip]
	filteredIP := hits[:0]
	for _, ts := range hits {
		if ts.After(ipCutoff) {
			filteredIP = append(filteredIP, ts)
		}
	}
	if len(filteredIP) >= perIPMax {
		s.bridgeHitsByIP[ip] = filteredIP
		return false
	}
	filteredIP = append(filteredIP, now)
	s.bridgeHitsByIP[ip] = filteredIP
	s.bridgeGlobalHits = append(s.bridgeGlobalHits, now)

	if len(s.bridgeHitsByIP) > 256 {
		for k, list := range s.bridgeHitsByIP {
			if len(list) == 0 || !list[len(list)-1].After(ipCutoff) {
				delete(s.bridgeHitsByIP, k)
			}
		}
	}
	return true
}

const bridgeNotConfiguredMsg = "Mini program file bridge requires XYKCB_REPEATER_URL, XYKCB_REPEATER_API_KEY, XYKCB_REPEATER_PUBLIC_WS_URL, and XYKCB_BRIDGE_ALLOWED_ORIGINS"

func (s *server) isBridgeConfigured() bool {
	return s.deps.Bridge != nil && s.deps.Bridge.Enabled() && len(s.deps.BridgeAllowedOrigins) > 0
}

func (s *server) handleMiniappBridgeCreate(w http.ResponseWriter, r *http.Request) {
	if !s.isBridgeConfigured() {
		writeError(w, r, model.NewAPIError(http.StatusServiceUnavailable, "BRIDGE_NOT_CONFIGURED", bridgeNotConfiguredMsg, nil))
		return
	}
	if !s.isBridgeCallerAuthorized(r) {
		writeError(w, r, model.NewAPIError(http.StatusForbidden, "FORBIDDEN", "Origin is not allowed to create bridge sessions", nil))
		return
	}
	if !s.allowBridgeCreate(r) {
		writeError(w, r, model.NewAPIError(http.StatusTooManyRequests, "RATE_LIMITED", "Too many bridge session requests; please try again later", nil))
		return
	}
	sess, err := s.deps.Bridge.CreateSession(r.Context())
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeOK(w, r, sess)
}

func (s *server) handleMiniappBridgeDelete(w http.ResponseWriter, r *http.Request) {
	if !s.isBridgeConfigured() {
		writeError(w, r, model.NewAPIError(http.StatusServiceUnavailable, "BRIDGE_NOT_CONFIGURED", bridgeNotConfiguredMsg, nil))
		return
	}
	var req struct {
		RoomID     string `json:"roomId"`
		CloseToken string `json:"closeToken"`
	}
	if r.URL != nil {
		q := r.URL.Query()
		req.RoomID = strings.TrimSpace(q.Get("roomId"))
		req.CloseToken = strings.TrimSpace(q.Get("closeToken"))
	}
	if (req.RoomID == "" || req.CloseToken == "") && r.Body != nil {
		r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
		var bodyReq struct {
			RoomID     string `json:"roomId"`
			CloseToken string `json:"closeToken"`
		}
		if err := json.NewDecoder(r.Body).Decode(&bodyReq); err == nil {
			if req.RoomID == "" {
				req.RoomID = strings.TrimSpace(bodyReq.RoomID)
			}
			if req.CloseToken == "" {
				req.CloseToken = strings.TrimSpace(bodyReq.CloseToken)
			}
		} else if !errors.Is(err, io.EOF) {
			writeError(w, r, model.NewAPIError(http.StatusBadRequest, "BAD_REQUEST", "Invalid JSON request body", err))
			return
		}
	}
	if err := s.deps.Bridge.CloseSession(r.Context(), req.RoomID, req.CloseToken); err != nil {
		writeError(w, r, err)
		return
	}
	writeOK(w, r, map[string]any{"closed": true})
}

func writeMethodNotAllowed(w http.ResponseWriter, r *http.Request) {
	writeError(w, r, model.NewAPIError(http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "HTTP method not allowed for this route", nil))
}

func writeOK(w http.ResponseWriter, r *http.Request, data any) {
	writeJSON(w, r, http.StatusOK, model.Response{
		Code: "OK",
		Data: data,
	})
}

func writeError(w http.ResponseWriter, r *http.Request, err error) {
	var apiErr *model.APIError
	if errors.As(err, &apiErr) {
		writeJSON(w, r, apiErr.HTTPStatus, model.Response{
			Code:    apiErr.Code,
			Message: apiErr.Message,
			Data:    apiErr.Data,
		})
		return
	}
	writeJSON(w, r, http.StatusInternalServerError, model.Response{
		Code:    "INTERNAL_ERROR",
		Message: "Unexpected server error",
	})
}

func writeJSON(w http.ResponseWriter, r *http.Request, status int, payload model.Response) {
	jsonBuf := getBuffer()
	defer putBuffer(jsonBuf)

	if err := json.NewEncoder(jsonBuf).Encode(payload); err != nil {
		slog.Error("failed to encode JSON response", "error", err)
		fallback := []byte(`{"code":"INTERNAL_ERROR","message":"Failed to serialize server response"}` + "\n")
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Vary", "Accept-Encoding")
		w.Header().Set("Content-Length", strconv.Itoa(len(fallback)))
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write(fallback)
		return
	}

	raw := jsonBuf.Bytes()
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Vary", "Accept-Encoding")

	if len(raw) >= minGzipBytes && acceptsGzip(r) {
		gzBuf := getBuffer()
		defer putBuffer(gzBuf)
		gw := gzipWriterPool.Get().(*gzip.Writer)
		gw.Reset(gzBuf)
		_, wErr := gw.Write(raw)
		cErr := gw.Close()
		gw.Reset(io.Discard)
		gzipWriterPool.Put(gw)
		if wErr == nil && cErr == nil && gzBuf.Len() < len(raw) {
			w.Header().Set("Content-Encoding", "gzip")
			w.Header().Set("Content-Length", strconv.Itoa(gzBuf.Len()))
			w.WriteHeader(status)
			_, _ = w.Write(gzBuf.Bytes())
			return
		}
	}

	w.Header().Set("Content-Length", strconv.Itoa(len(raw)))
	w.WriteHeader(status)
	_, _ = w.Write(raw)
}
