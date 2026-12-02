package main

import (
	"log"
	"net/http"

	"github.com/go-chi/chi/v5"

	"xykcb-server/internal/api"
)

func newAppRouter() http.Handler {
	r := chi.NewRouter()
	r.Handle("/*", api.NewDefaultHandler())
	return r
}

func main() {
	log.Fatal(http.ListenAndServe(":9000", newAppRouter()))
}
