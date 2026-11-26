package handler

import (
	"net/http"

	"xykcb-server/internal/api"
)

// Handler serves GET /api/v1/health.
func Handler(w http.ResponseWriter, r *http.Request) {
	api.ServeFixedRoute("/api/v1/health", w, r)
}
