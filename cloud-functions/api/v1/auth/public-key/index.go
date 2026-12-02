package handler

import (
	"net/http"

	"xykcb-server/internal/api"
)

// Handler serves GET /api/v1/auth/public-key.
func Handler(w http.ResponseWriter, r *http.Request) {
	api.ServeFixedRoute("/api/v1/auth/public-key", w, r)
}
