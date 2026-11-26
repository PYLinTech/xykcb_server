package handler

import (
	"net/http"

	"xykcb-server/internal/api"
)

// Handler serves GET /health.
func Handler(w http.ResponseWriter, r *http.Request) {
	api.ServeFixedRoute("/health", w, r)
}
