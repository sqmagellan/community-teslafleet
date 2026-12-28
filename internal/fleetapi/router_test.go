package fleetapi

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/LasseLegarth/community-teslafleet/internal/config"
	"github.com/LasseLegarth/community-teslafleet/internal/store"
)

func TestRoutes_StdlibServeMux(t *testing.T) {
	const vin = "5YJ3TESTVIN000001"
	st := store.New(vin)
	cfg := &config.Config{
		Debug:    config.Debug{StateEnabled: true, Token: "dbg"},
		Vehicles: []config.Vehicle{{VIN: vin, ID: 42, VehicleID: 99, DisplayName: "Test Car"}},
	}
	srv := NewServer(st, cfg, nil, nil, "", slog.New(slog.NewTextHandler(io.Discard, nil)))
	r := srv.Routes()
	r.Handle("/streaming/", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusSwitchingProtocols)
	}))
	r.Handle("/streaming", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusSwitchingProtocols)
	}))

	cases := []struct {
		method string
		path   string
		token  string
		want   int
	}{
		{http.MethodGet, "/api/1/vehicles/42", "", http.StatusOK},
		{http.MethodGet, "/api/1/vehicles/unknown", "", http.StatusNotFound},
		{http.MethodPost, "/api/1/vehicles/42", "", http.StatusMethodNotAllowed},
		{http.MethodGet, "/debug/state?vin=" + vin, "dbg", http.StatusOK},
		{http.MethodGet, "/debug/upstream/" + vin, "", http.StatusForbidden},
		{http.MethodGet, "/debug/upstream/" + vin, "dbg", http.StatusServiceUnavailable},
		{http.MethodHead, "/debug/upstream/" + vin, "dbg", http.StatusMethodNotAllowed},
		{http.MethodGet, "/streaming", "", http.StatusSwitchingProtocols},
		{http.MethodGet, "/streaming/", "", http.StatusSwitchingProtocols},
		{http.MethodGet, "/streaming/" + vin, "", http.StatusSwitchingProtocols},
	}
	for _, tc := range cases {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(tc.method, tc.path, nil)
		if tc.token != "" {
			req.Header.Set("Authorization", "Bearer "+tc.token)
		}
		r.ServeHTTP(rec, req)
		if rec.Code != tc.want {
			t.Errorf("%s %s (tok=%q) = %d, want %d", tc.method, tc.path, tc.token, rec.Code, tc.want)
		}
	}
}
