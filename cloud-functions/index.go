package handler

import (
	"net/http"

	"xykcb-server/internal/api"
)

// Handler serves the root health endpoint for Tencent EdgeOne Go Cloud Functions.
func Handler(w http.ResponseWriter, r *http.Request) {
	api.NewDefaultHandler().ServeHTTP(w, r)
}
