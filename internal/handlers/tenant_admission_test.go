package handlers

import (
	"context"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/contracts"
	"github.com/Sakura520222/Sakura-Bot/internal/engine"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

func TestQuotaAdmissionDoesNotBlockAnotherTenant(t *testing.T) {
	p := NewAIPool(t.Context(), 1, 3, time.Minute)
	defer p.Close()
	p.PerUser = 1
	scope := func(id string) context.Context {
		return tenant.WithContext(t.Context(), tenant.Context{TenantID: id, CommunityID: "community-" + id})
	}
	a, b := scope("tenant-a"), scope("tenant-b")
	old, _, e := p.AcquireInContext(a, 42, "private")
	if e != nil {
		t.Fatal(e)
	}
	defer old.Release()
	slow := make(chan struct{})
	entered := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		old.Admit(engine.TurnInput{Query: "a"}, "same", func() contracts.QuotaCheckResult {
			close(entered)
			<-slow
			return contracts.QuotaCheckResult{Allowed: true}
		})
	}()
	<-entered
	other := make(chan error, 1)
	go func() {
		j, shared, e := p.AcquireInContext(b, 42, "private")
		if e == nil && shared {
			t.Error("other tenant joined existing turn")
		}
		if e == nil {
			defer j.Release()
			_, ok := j.Admit(engine.TurnInput{Query: "b"}, "same", func() contracts.QuotaCheckResult { return contracts.QuotaCheckResult{Allowed: true} })
			if !ok {
				t.Error("independent turn refused")
			}
		}
		other <- e
	}()
	select {
	case e := <-other:
		if e != nil {
			t.Error(e)
		}
	case <-time.After(time.Second):
		t.Error("independent wallet blocked by another reservation")
	}
	close(slow)
	<-done
	if n := len(old.ReservationIDs()); n != 1 {
		t.Fatal("turns shared reservation IDs", n)
	}
}
