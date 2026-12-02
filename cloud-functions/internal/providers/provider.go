package providers

import (
	"context"
	"net/http"

	"xykcb-server/internal/auth"
	"xykcb-server/internal/config"
	"xykcb-server/internal/model"
)

// Provider defines the unified protocol contract implemented by each school driver.
type Provider interface {
	FetchCaptcha(ctx context.Context, spec config.SchoolSpec) (model.CaptchaChallenge, error)
	Login(ctx context.Context, spec config.SchoolSpec, req model.LoginRequest) (auth.SessionClaims, *model.UserProfile, error)
	FetchProfile(ctx context.Context, spec config.SchoolSpec, claims auth.SessionClaims) (model.UserProfile, error)
	FetchTerms(ctx context.Context, spec config.SchoolSpec, claims auth.SessionClaims) (model.TermsResponse, error)
	FetchSchedule(ctx context.Context, spec config.SchoolSpec, claims auth.SessionClaims, termID, scope string) (model.ScheduleResponse, error)
	FetchGrades(ctx context.Context, spec config.SchoolSpec, claims auth.SessionClaims, termID, mode string) (model.GradesResponse, error)
	FetchSocialGrades(ctx context.Context, spec config.SchoolSpec, claims auth.SessionClaims, query string) (model.SocialGradesResponse, error)
	FetchExams(ctx context.Context, spec config.SchoolSpec, claims auth.SessionClaims, termID, query string) (model.ExamsResponse, error)
	FetchTrainingPlan(ctx context.Context, spec config.SchoolSpec, claims auth.SessionClaims, source, termID, nature, attr, query string) (model.TrainingPlanResponse, error)
	FetchTeachingProgress(ctx context.Context, spec config.SchoolSpec, claims auth.SessionClaims, termID string) (model.TeachingProgressResponse, error)
	FetchAcademicWarnings(ctx context.Context, spec config.SchoolSpec, claims auth.SessionClaims) (model.AcademicWarningsResponse, error)
	FetchTextbooks(ctx context.Context, spec config.SchoolSpec, claims auth.SessionClaims, termID, query, course string) (model.TextbooksResponse, error)
	FetchClassroomMeta(ctx context.Context, spec config.SchoolSpec, claims auth.SessionClaims, campusID, termID string) (model.ClassroomMetaResponse, error)
	FetchIdleClassrooms(ctx context.Context, spec config.SchoolSpec, claims auth.SessionClaims, termID, date, startNode, endNode, campusID, buildingID string) (model.IdleClassroomsResponse, error)
}

// Registry dispatches school specifications to their underlying protocol drivers.
type Registry struct {
	drivers map[config.DriverType]Provider
}

// NewRegistry builds a provider registry from driver implementations.
func NewRegistry(drivers map[config.DriverType]Provider) *Registry {
	return &Registry{drivers: drivers}
}

// For returns the provider implementation matching a school's driver type.
func (r *Registry) For(spec config.SchoolSpec) (Provider, error) {
	p, ok := r.drivers[spec.Driver]
	if !ok {
		return nil, model.NewAPIError(http.StatusInternalServerError, "INTERNAL_ERROR", "Missing provider driver for school", nil)
	}
	return p, nil
}
