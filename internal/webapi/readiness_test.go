// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package webapi

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/Sakura520222/Sakura-Bot/internal/db"
)

type readinessPing func(context.Context) error

func (p readinessPing) Open(string) (driver.Conn, error) { return readinessPingConn{p}, nil }
func (p readinessPing) Connect(context.Context) (driver.Conn, error) {
	return readinessPingConn{p}, nil
}
func (p readinessPing) Driver() driver.Driver { return p }

type readinessPingConn struct{ ping readinessPing }

func (c readinessPingConn) Ping(ctx context.Context) error { return c.ping(ctx) }
func (readinessPingConn) Prepare(string) (driver.Stmt, error) {
	return nil, driver.ErrSkip
}
func (readinessPingConn) Begin() (driver.Tx, error) { return nil, driver.ErrSkip }
func (readinessPingConn) Close() error              { return nil }

func TestReadinessProbesIndependentDependenciesConcurrently(t *testing.T) {
	mysqlStarted, qdrantStarted := make(chan struct{}), make(chan struct{})
	raw := sql.OpenDB(readinessPing(func(ctx context.Context) error {
		close(mysqlStarted)
		select {
		case <-qdrantStarted:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}))
	t.Cleanup(func() { _ = raw.Close() })
	qdrant := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(qdrantStarted)
		select {
		case <-mysqlStarted:
			fmt.Fprint(w, `{"status":"ok","result":{"collections":[]}}`)
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(qdrant.Close)
	cfg := newTestConfigWithEnv(t, "SAKURA_DEPLOY_MODE=saas\nQDRANT_URL="+qdrant.URL+"\n")
	index, err := newPrivateKnowledge(cfg)
	if err != nil {
		t.Fatal(err)
	}
	s := New(Deps{Config: cfg, DB: &db.Manager{DB: raw}, PrivateKnowledge: index})
	resp := webTestResponse(t, s, http.MethodGet, "http://127.0.0.1/api/health/ready", "", "", http.StatusOK)
	for _, status := range []string{`"mysql":"ok"`, `"qdrant":"ok"`} {
		if !strings.Contains(resp.Body.String(), status) {
			t.Fatalf("missing %s in readiness response: %s", status, resp.Body.String())
		}
	}
}

func TestReadinessReportsOnlyRequiredMissingDependencies(t *testing.T) {
	for _, tc := range []struct {
		name, env string
		want      int
		checks    []string
	}{
		{"self-hosted", "", http.StatusOK, nil},
		{"SaaS", "SAKURA_DEPLOY_MODE=saas\n", http.StatusServiceUnavailable, []string{"mysql"}},
		{"configured optional services", "SAKURA_DEPLOY_MODE=saas\nREDIS_URL=redis://fixture.test:6379\nQDRANT_URL=invalid\n", http.StatusServiceUnavailable, []string{"mysql", "redis", "qdrant"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := New(Deps{Config: newTestConfigWithEnv(t, tc.env)})
			resp := webTestResponse(t, s, http.MethodGet, "/api/health/ready", "", "", tc.want)
			body := resp.Body.String()
			for _, name := range []string{"mysql", "redis", "qdrant"} {
				wanted := slices.Contains(tc.checks, name)
				if wanted && !strings.Contains(body, fmt.Sprintf(`%q:"missing"`, name)) || !wanted && strings.Contains(body, fmt.Sprintf(`%q:`, name)) {
					t.Fatalf("unexpected readiness status for %s: %s", name, body)
				}
			}
			webTestResponse(t, s, http.MethodGet, "/api/health/live", "", "", http.StatusOK)
		})
	}
}
