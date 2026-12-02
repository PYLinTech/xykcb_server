package handler

import (
	"net/http"

	"xykcb-server/internal/api"
)

// Handler serves POST and DELETE /api/v1/miniapp/bridge/session.
func Handler(w http.ResponseWriter, r *http.Request) {
	api.ServeFixedRoute("/api/v1/miniapp/bridge/session", w, r)
}
