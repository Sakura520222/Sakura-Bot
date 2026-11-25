// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package webapi

import (
	"context"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	"github.com/Sakura520222/Sakura-Bot/internal/telegram/botapi"
	"net/http"
	"net/http/httptest"
	"testing"
)

type fakeWebhookQueue struct{ replayed int64 }

func (*fakeWebhookQueue) AccountID() string { return "main" }
func (*fakeWebhookQueue) Counts(context.Context) (map[string]int64, error) {
	return map[string]int64{"failed": 1}, nil
}
func (*fakeWebhookQueue) RecentIssues(context.Context) ([]botapi.DeliveryIssue, error) {
	return []botapi.DeliveryIssue{{UpdateID: 16, Status: "failed", Retryable: true}}, nil
}
func (q *fakeWebhookQueue) RetryFailed(_ context.Context, id int64) (bool, error) {
	if id == 16 {
		q.replayed = id
		return true, nil
	}
	return false, nil
}

func TestWebhookQueueOperatorPermissions(t *testing.T) {
	q := &fakeWebhookQueue{}
	s := &Server{deps: Deps{WebhookQueue: q}}
	req := func(method, account, id string, owner bool) int {
		r := httptest.NewRequest(method, "/", nil)
		ctx := tenant.WithContext(r.Context(), tenant.Context{TenantID: "tenant", ActorID: "owner", Roles: []string{tenant.RoleTenantOwner}})
		r = r.WithContext(ContextWithUser(ctx, WebUIUser{UserID: "owner", IsPlatformOwner: owner}))
		r.SetPathValue("account_id", account)
		r.SetPathValue("update_id", id)
		w := httptest.NewRecorder()
		if method == http.MethodGet {
			s.handleWebhookQueue(w, r)
		} else {
			s.handleWebhookRetry(w, r)
		}
		return w.Code
	}
	if req("GET", "main", "", false) != 403 || req("POST", "main", "16", false) != 403 || q.replayed != 0 {
		t.Fatal("tenant accessed global delivery queue")
	}
	if req("GET", "main", "", true) != 200 || req("GET", "other", "", true) != 404 || req("POST", "other", "16", true) != 404 {
		t.Fatal("account mapping")
	}
	if req("POST", "main", "-1", true) != 400 || req("POST", "main", "17", true) != 409 || req("POST", "main", "16", true) != 200 || q.replayed != 16 {
		t.Fatal("retry status")
	}
}
