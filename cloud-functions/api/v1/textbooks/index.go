package handler

import (
	"net/http"

	"xykcb-server/internal/api"
)

// Handler serves GET /api/v1/textbooks.
func Handler(w http.ResponseWriter, r *http.Request) {
	api.ServeFixedRoute("/api/v1/textbooks", w, r)
}
