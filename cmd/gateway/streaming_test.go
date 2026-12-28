package main

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/LasseLegarth/community-teslafleet/internal/config"
	"github.com/LasseLegarth/community-teslafleet/internal/fleetapi"
	"github.com/LasseLegarth/community-teslafleet/internal/store"
)

func TestStreamingRoutes(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	router := fleetapi.NewServer(store.New("VIN1"), &config.Config{}, nil, nil, "", log).Routes()
	registerStreaming(router, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusSwitchingProtocols)
	}))
	for path, want := range map[string]int{
		"/streaming":            http.StatusSwitchingProtocols,
		"/streaming/":           http.StatusSwitchingProtocols,
		"/streaming/VIN1":       http.StatusSwitchingProtocols,
		"/streaming/VIN1/extra": http.StatusSwitchingProtocols,
		"/streaming-other":      http.StatusNotFound,
	} {
		rr := httptest.NewRecorder()
		router.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, path, nil))
		if rr.Code != want {
			t.Errorf("GET %s = %d, want %d", path, rr.Code, want)
		}
	}
}
