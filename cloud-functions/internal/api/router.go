package api

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"xykcb-server/internal/auth"
	"xykcb-server/internal/config"
	"xykcb-server/internal/model"
	"xykcb-server/internal/providers"
	"xykcb-server/internal/providers/qzjsxsd"
	"xykcb-server/internal/providers/qznjwhd"
)

const maxRequestBodyBytes = 1 << 20 // 1 MiB

// Dependencies holds injectable components for the v1 HTTP router.
type Dependencies struct {
	Codec        *auth.Codec
	LookupSchool func(string) (config.SchoolSpec, bool)
	ListSchools  func() []model.SchoolSummary
	Registry     *providers.Registry
}

var (
	defaultHandlerOnce sync.Once
	defaultHandlerInst http.Handler
)

// NewDefaultHandler constructs (and caches) the production HTTP handler for Cloud Functions.
func NewDefaultHandler() http.Handler {
	defaultHandlerOnce.Do(func() {
		codec := auth.DefaultCodec()
		reg := providers.NewRegistry(map[config.DriverType]providers.Provider{
			config.DriverQZNJWHD: qznjwhd.New(codec),
			config.DriverQZJXSXD: qzjsxsd.New(codec),
		})
		defaultHandlerInst = NewHandler(Dependencies{
			Codec:        codec,
			LookupSchool: config.Lookup,
			ListSchools:  config.ListSummaries,
			Registry:     reg,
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
	cloned := r.Clone(r.Context())
	if r.URL != nil {
		u := *r.URL
		u.Path = routePath
		cloned.URL = &u
	} else {
		cloned.URL = &url.URL{Path: routePath}
	}
	NewDefaultHandler().ServeHTTP(w, cloned)
}

// NewHandler creates an HTTP handler backed by the provided dependencies.
func NewHandler(deps Dependencies) http.Handler {
	s := &server{deps: deps}
	return s.withMiddleware(http.HandlerFunc(s.route))
}

type server struct {
	deps Dependencies
}

func (s *server) withMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		setCORSHeaders(w)
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		defer func() {
			if rec := recover(); rec != nil {
				slog.Error("panic recovered in handler", "panic", rec, "path", r.URL.Path)
				writeError(w, model.NewAPIError(http.StatusInternalServerError, "INTERNAL_ERROR", "Internal server error", nil))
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
			writeMethodNotAllowed(w)
			return
		}
		if r.Method == http.MethodHead {
			setCORSHeaders(w)
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("X-Content-Type-Options", "nosniff")
			w.WriteHeader(http.StatusOK)
			return
		}
		writeOK(w, map[string]string{
			"service": "xykcb-server",
			"version": "v1",
			"status":  "healthy",
		})
	case "/api/v1/schools":
		if r.Method != http.MethodGet {
			writeMethodNotAllowed(w)
			return
		}
		writeOK(w, model.SchoolsResponse{Schools: s.deps.ListSchools()})
	case "/api/v1/auth/captcha":
		if r.Method != http.MethodGet {
			writeMethodNotAllowed(w)
			return
		}
		s.handleCaptcha(w, r)
	case "/api/v1/auth/login":
		if r.Method != http.MethodPost {
			writeMethodNotAllowed(w)
			return
		}
		s.handleLogin(w, r)
	case "/api/v1/me":
		if r.Method != http.MethodGet {
			writeMethodNotAllowed(w)
			return
		}
		s.handleProfile(w, r)
	case "/api/v1/terms":
		if r.Method != http.MethodGet {
			writeMethodNotAllowed(w)
			return
		}
		s.handleTerms(w, r)
	case "/api/v1/schedule":
		if r.Method != http.MethodGet {
			writeMethodNotAllowed(w)
			return
		}
		s.handleSchedule(w, r)
	case "/api/v1/grades":
		if r.Method != http.MethodGet {
			writeMethodNotAllowed(w)
			return
		}
		s.handleGrades(w, r)
	case "/api/v1/social-grades":
		if r.Method != http.MethodGet {
			writeMethodNotAllowed(w)
			return
		}
		s.handleSocialGrades(w, r)
	case "/api/v1/exams":
		if r.Method != http.MethodGet {
			writeMethodNotAllowed(w)
			return
		}
		s.handleExams(w, r)
	case "/api/v1/training-plan":
		if r.Method != http.MethodGet {
			writeMethodNotAllowed(w)
			return
		}
		s.handleTrainingPlan(w, r)
	case "/api/v1/teaching-progress":
		if r.Method != http.MethodGet {
			writeMethodNotAllowed(w)
			return
		}
		s.handleTeachingProgress(w, r)
	case "/api/v1/academic-warnings":
		if r.Method != http.MethodGet {
			writeMethodNotAllowed(w)
			return
		}
		s.handleAcademicWarnings(w, r)
	case "/api/v1/textbooks":
		if r.Method != http.MethodGet {
			writeMethodNotAllowed(w)
			return
		}
		s.handleTextbooks(w, r)
	case "/api/v1/classrooms/meta":
		if r.Method != http.MethodGet {
			writeMethodNotAllowed(w)
			return
		}
		s.handleClassroomMeta(w, r)
	case "/api/v1/classrooms/idle":
		if r.Method != http.MethodGet {
			writeMethodNotAllowed(w)
			return
		}
		s.handleIdleClassrooms(w, r)
	default:
		if r.Method == http.MethodGet && !strings.HasPrefix(path, "/api/") && strings.Contains(r.Header.Get("Accept"), "text/html") {
			http.Redirect(w, r, "/404.html", http.StatusFound)
			return
		}
		writeError(w, model.NewAPIError(http.StatusNotFound, "NOT_FOUND", "Endpoint not found", nil))
	}
}

func (s *server) handleCaptcha(w http.ResponseWriter, r *http.Request) {
	schoolID := strings.TrimSpace(r.URL.Query().Get("school"))
	if schoolID == "" {
		writeError(w, model.NewAPIError(http.StatusBadRequest, "BAD_REQUEST", "Missing required query parameter: school", nil))
		return
	}
	spec, prov, err := s.resolveProvider(schoolID)
	if err != nil {
		writeError(w, err)
		return
	}
	ch, err := prov.FetchCaptcha(r.Context(), spec)
	if err != nil {
		writeError(w, err)
		return
	}
	writeOK(w, ch)
}

func (s *server) handleLogin(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBodyBytes)
	var req model.LoginRequest
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(&req); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeError(w, model.NewAPIError(http.StatusRequestEntityTooLarge, "PAYLOAD_TOO_LARGE", "Request body exceeds maximum allowed size", err))
			return
		}
		writeError(w, model.NewAPIError(http.StatusBadRequest, "BAD_REQUEST", "Invalid JSON request body", err))
		return
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		writeError(w, model.NewAPIError(http.StatusBadRequest, "BAD_REQUEST", "Request body must contain a single JSON object", nil))
		return
	}

	req.School = strings.TrimSpace(req.School)
	req.Account = strings.TrimSpace(req.Account)
	if req.School == "" || req.Account == "" || req.Password == "" {
		writeError(w, model.NewAPIError(http.StatusBadRequest, "BAD_REQUEST", "school, account, and password are required", nil))
		return
	}

	spec, prov, err := s.resolveProvider(req.School)
	if err != nil {
		writeError(w, err)
		return
	}
	claims, profile, err := prov.Login(r.Context(), spec, req)
	if err != nil {
		writeError(w, err)
		return
	}

	sessionToken, exp, err := s.deps.Codec.SealSession(claims)
	if err != nil {
		writeError(w, model.NewAPIError(http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to issue session token", err))
		return
	}
	writeOK(w, model.LoginResponse{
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
	spec, prov, claims, err := s.authenticate(r)
	if err != nil {
		writeError(w, err)
		return
	}
	if err := requireCapability(spec, "profile", "Profile"); err != nil {
		writeError(w, err)
		return
	}
	data, err := prov.FetchProfile(r.Context(), spec, claims)
	if err != nil {
		writeError(w, err)
		return
	}
	writeOK(w, data)
}

func (s *server) handleTerms(w http.ResponseWriter, r *http.Request) {
	spec, prov, claims, err := s.authenticate(r)
	if err != nil {
		writeError(w, err)
		return
	}
	if err := requireCapability(spec, "terms", "Terms"); err != nil {
		writeError(w, err)
		return
	}
	data, err := prov.FetchTerms(r.Context(), spec, claims)
	if err != nil {
		writeError(w, err)
		return
	}
	writeOK(w, data)
}

func (s *server) handleSchedule(w http.ResponseWriter, r *http.Request) {
	spec, prov, claims, err := s.authenticate(r)
	if err != nil {
		writeError(w, err)
		return
	}
	if err := requireCapability(spec, "schedule", "Schedule"); err != nil {
		writeError(w, err)
		return
	}
	q := r.URL.Query()
	termID := strings.TrimSpace(q.Get("termId"))
	scope := strings.ToLower(strings.TrimSpace(q.Get("scope")))
	if scope == "" {
		scope = "term"
	}
	if scope != "term" && scope != "all" {
		writeError(w, model.NewAPIError(http.StatusBadRequest, "BAD_REQUEST", "Invalid scope parameter; expected 'term' or 'all'", nil))
		return
	}
	data, err := prov.FetchSchedule(r.Context(), spec, claims, termID, scope)
	if err != nil {
		writeError(w, err)
		return
	}
	writeOK(w, data)
}

func (s *server) handleGrades(w http.ResponseWriter, r *http.Request) {
	spec, prov, claims, err := s.authenticate(r)
	if err != nil {
		writeError(w, err)
		return
	}
	if err := requireCapability(spec, "grades", "Grades"); err != nil {
		writeError(w, err)
		return
	}
	q := r.URL.Query()
	termID := strings.TrimSpace(q.Get("termId"))
	mode := strings.ToLower(strings.TrimSpace(q.Get("mode")))
	if mode == "" {
		mode = "all"
	}
	if mode != "all" && mode != "best" {
		writeError(w, model.NewAPIError(http.StatusBadRequest, "BAD_REQUEST", "Invalid mode parameter; expected 'all' or 'best'", nil))
		return
	}
	data, err := prov.FetchGrades(r.Context(), spec, claims, termID, mode)
	if err != nil {
		writeError(w, err)
		return
	}
	writeOK(w, data)
}

func (s *server) handleExams(w http.ResponseWriter, r *http.Request) {
	spec, prov, claims, err := s.authenticate(r)
	if err != nil {
		writeError(w, err)
		return
	}
	if err := requireCapability(spec, "exams", "Exams"); err != nil {
		writeError(w, err)
		return
	}
	q := r.URL.Query()
	termID := strings.TrimSpace(q.Get("termId"))
	query := strings.TrimSpace(q.Get("q"))
	data, err := prov.FetchExams(r.Context(), spec, claims, termID, query)
	if err != nil {
		writeError(w, err)
		return
	}
	writeOK(w, data)
}

func (s *server) handleTrainingPlan(w http.ResponseWriter, r *http.Request) {
	spec, prov, claims, err := s.authenticate(r)
	if err != nil {
		writeError(w, err)
		return
	}
	if err := requireCapability(spec, "training_plan", "Training plan"); err != nil {
		writeError(w, err)
		return
	}
	q := r.URL.Query()
	source := strings.ToLower(strings.TrimSpace(q.Get("source")))
	if source == "" {
		source = "guidance"
	}
	if source != "guidance" && source != "execution" {
		writeError(w, model.NewAPIError(http.StatusBadRequest, "BAD_REQUEST", "Invalid source parameter; expected 'guidance' or 'execution'", nil))
		return
	}
	nature := strings.TrimSpace(q.Get("nature"))
	attr := strings.TrimSpace(q.Get("attr"))
	query := strings.TrimSpace(q.Get("q"))
	data, err := prov.FetchTrainingPlan(r.Context(), spec, claims, source, nature, attr, query)
	if err != nil {
		writeError(w, err)
		return
	}
	writeOK(w, data)
}

func (s *server) handleSocialGrades(w http.ResponseWriter, r *http.Request) {
	spec, prov, claims, err := s.authenticate(r)
	if err != nil {
		writeError(w, err)
		return
	}
	if err := requireCapability(spec, "social_grades", "Social grades"); err != nil {
		writeError(w, err)
		return
	}
	query := strings.TrimSpace(r.URL.Query().Get("q"))
	data, err := prov.FetchSocialGrades(r.Context(), spec, claims, query)
	if err != nil {
		writeError(w, err)
		return
	}
	writeOK(w, data)
}

func (s *server) handleTeachingProgress(w http.ResponseWriter, r *http.Request) {
	spec, prov, claims, err := s.authenticate(r)
	if err != nil {
		writeError(w, err)
		return
	}
	if err := requireCapability(spec, "teaching_progress", "Teaching progress"); err != nil {
		writeError(w, err)
		return
	}
	termID := strings.TrimSpace(r.URL.Query().Get("termId"))
	data, err := prov.FetchTeachingProgress(r.Context(), spec, claims, termID)
	if err != nil {
		writeError(w, err)
		return
	}
	writeOK(w, data)
}

func (s *server) handleAcademicWarnings(w http.ResponseWriter, r *http.Request) {
	spec, prov, claims, err := s.authenticate(r)
	if err != nil {
		writeError(w, err)
		return
	}
	if err := requireCapability(spec, "academic_warnings", "Academic warnings"); err != nil {
		writeError(w, err)
		return
	}
	data, err := prov.FetchAcademicWarnings(r.Context(), spec, claims)
	if err != nil {
		writeError(w, err)
		return
	}
	writeOK(w, data)
}

func (s *server) handleTextbooks(w http.ResponseWriter, r *http.Request) {
	spec, prov, claims, err := s.authenticate(r)
	if err != nil {
		writeError(w, err)
		return
	}
	if err := requireCapability(spec, "textbooks", "Textbooks"); err != nil {
		writeError(w, err)
		return
	}
	q := r.URL.Query()
	termID := strings.TrimSpace(q.Get("termId"))
	query := strings.TrimSpace(q.Get("q"))
	course := strings.TrimSpace(q.Get("course"))
	data, err := prov.FetchTextbooks(r.Context(), spec, claims, termID, query, course)
	if err != nil {
		writeError(w, err)
		return
	}
	writeOK(w, data)
}

func (s *server) handleClassroomMeta(w http.ResponseWriter, r *http.Request) {
	spec, prov, claims, err := s.authenticate(r)
	if err != nil {
		writeError(w, err)
		return
	}
	if err := requireCapability(spec, "classrooms", "Classroom metadata"); err != nil {
		writeError(w, err)
		return
	}
	q := r.URL.Query()
	campusID := strings.TrimSpace(q.Get("campusId"))
	termID := strings.TrimSpace(q.Get("termId"))
	data, err := prov.FetchClassroomMeta(r.Context(), spec, claims, campusID, termID)
	if err != nil {
		writeError(w, err)
		return
	}
	writeOK(w, data)
}

func (s *server) handleIdleClassrooms(w http.ResponseWriter, r *http.Request) {
	spec, prov, claims, err := s.authenticate(r)
	if err != nil {
		writeError(w, err)
		return
	}
	if err := requireCapability(spec, "classrooms", "Idle classrooms"); err != nil {
		writeError(w, err)
		return
	}
	q := r.URL.Query()
	date := strings.TrimSpace(q.Get("date"))
	startNode := strings.TrimSpace(q.Get("startNode"))
	endNode := strings.TrimSpace(q.Get("endNode"))
	if date == "" || startNode == "" || endNode == "" {
		writeError(w, model.NewAPIError(http.StatusBadRequest, "BAD_REQUEST", "date, startNode, and endNode are required", nil))
		return
	}
	if _, err := time.Parse("2006-01-02", date); err != nil {
		writeError(w, model.NewAPIError(http.StatusBadRequest, "BAD_REQUEST", "Invalid date format; expected YYYY-MM-DD", err))
		return
	}
	sNum, sErr := strconv.Atoi(startNode)
	eNum, eErr := strconv.Atoi(endNode)
	if sErr != nil || eErr != nil || sNum < 1 || eNum < sNum || eNum > 12 {
		writeError(w, model.NewAPIError(http.StatusBadRequest, "BAD_REQUEST", "Invalid startNode or endNode (expected 1..12 with startNode <= endNode)", nil))
		return
	}
	campusID := strings.TrimSpace(q.Get("campusId"))
	buildingID := strings.TrimSpace(q.Get("buildingId"))
	roomType := strings.TrimSpace(q.Get("roomType"))
	data, err := prov.FetchIdleClassrooms(r.Context(), spec, claims, date, startNode, endNode, campusID, buildingID, roomType)
	if err != nil {
		writeError(w, err)
		return
	}
	writeOK(w, data)
}

func (s *server) authenticate(r *http.Request) (config.SchoolSpec, providers.Provider, auth.SessionClaims, error) {
	rawAuth := strings.TrimSpace(r.Header.Get("Authorization"))
	if rawAuth == "" {
		return config.SchoolSpec{}, nil, auth.SessionClaims{}, model.NewAPIError(http.StatusUnauthorized, "UNAUTHORIZED", "Missing Authorization Bearer token", nil)
	}
	const prefix = "Bearer "
	if len(rawAuth) <= len(prefix) || !strings.EqualFold(rawAuth[:len(prefix)], prefix) {
		return config.SchoolSpec{}, nil, auth.SessionClaims{}, model.NewAPIError(http.StatusUnauthorized, "UNAUTHORIZED", "Authorization header must use Bearer scheme", nil)
	}
	token := strings.TrimSpace(rawAuth[len(prefix):])
	claims, err := s.deps.Codec.OpenSession(token)
	if err != nil {
		return config.SchoolSpec{}, nil, auth.SessionClaims{}, err
	}
	spec, prov, err := s.resolveProvider(claims.School)
	if err != nil {
		return config.SchoolSpec{}, nil, auth.SessionClaims{}, err
	}
	return spec, prov, claims, nil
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

func setCORSHeaders(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Access-Control-Allow-Origin", "*")
	h.Set("Access-Control-Allow-Methods", "GET, POST, HEAD, OPTIONS")
	h.Set("Access-Control-Allow-Headers", "Content-Type, Authorization")
	h.Set("Access-Control-Max-Age", "86400")
}

func writeMethodNotAllowed(w http.ResponseWriter) {
	writeError(w, model.NewAPIError(http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "HTTP method not allowed for this route", nil))
}

func writeOK(w http.ResponseWriter, data any) {
	writeJSON(w, http.StatusOK, model.Response{
		Code: "OK",
		Data: data,
	})
}

func writeError(w http.ResponseWriter, err error) {
	var apiErr *model.APIError
	if errors.As(err, &apiErr) {
		writeJSON(w, apiErr.HTTPStatus, model.Response{
			Code:    apiErr.Code,
			Message: apiErr.Message,
			Data:    apiErr.Data,
		})
		return
	}
	writeJSON(w, http.StatusInternalServerError, model.Response{
		Code:    "INTERNAL_ERROR",
		Message: "Unexpected server error",
	})
}

func writeJSON(w http.ResponseWriter, status int, payload model.Response) {
	setCORSHeaders(w)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}
