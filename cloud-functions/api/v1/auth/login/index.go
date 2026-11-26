package handler

import (
	"net/http"

	"xykcb-server/internal/api"
)

// Handler serves POST /api/v1/auth/login.
func Handler(w http.ResponseWriter, r *http.Request) {
	api.ServeFixedRoute("/api/v1/auth/login", w, r)
}
