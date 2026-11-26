package webapi

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type failingRateBackend struct{}

func (failingRateBackend) Allow(context.Context, string, string, int, time.Duration) (bool, error) {
	return false, errors.New("backend unavailable")
}
func TestSharedAuthenticationLimitFailsClosed(t *testing.T) {
	s := New(Deps{Config: newTestConfigWithEnv(t, "SAKURA_DEPLOY_MODE=saas\n"), RateGate: failingRateBackend{}})
	for _, path := range []string{"/api/v1/auth/login", "/api/v1/auth/register", "/api/auth/login"} {
		r := httptest.NewRequest(http.MethodPost, path, strings.NewReader("{}"))
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		if w.Code != 503 || w.Header().Get("Retry-After") != "3" {
			t.Fatalf("%s: %d", path, w.Code)
		}
	}
}
func TestMetricsRequiresDedicatedBearer(t *testing.T) {
	s := New(Deps{Config: newTestConfigWithEnv(t, "SAKURA_METRICS_TOKEN=metrics-fixture\n")})
	for _, tc := range []struct {
		header, path string
		want         int
	}{{"", "/metrics", 401}, {"", "/metrics?token=metrics-fixture", 401}, {"Bearer incorrect", "/metrics", 401}, {"Bearer metrics-fixture", "/metrics", 503}} {
		r := httptest.NewRequest(http.MethodGet, tc.path, nil)
		r.Header.Set("Authorization", tc.header)
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, r)
		if rec.Code != tc.want {
			t.Fatal(tc.path, rec.Code)
		}
	}
}
