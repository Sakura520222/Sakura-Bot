package sharedcache

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/config"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
)

func TestRedisSharedWindowAndNotification(t *testing.T) {
	uri := os.Getenv("SAKURA_TEST_REDIS_URL")
	if uri == "" {
		t.Skip("SAKURA_TEST_REDIS_URL is not configured")
	}
	env := filepath.Join(t.TempDir(), ".env")
	if err := os.WriteFile(env, []byte("REDIS_URL="+uri+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	a, err := Open(config.New(env, ""))
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	b, err := Open(config.New(env, ""))
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	key := database.NewUUIDv7Hex()
	var wg sync.WaitGroup
	results := make(chan bool, 24)
	for i := range 24 {
		svc := a
		if i%2 == 1 {
			svc = b
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			ok, err := svc.Allow(t.Context(), "fixture", key, 5, time.Minute)
			if err != nil {
				t.Error(err)
			}
			results <- ok
		}()
	}
	wg.Wait()
	close(results)
	count := 0
	for ok := range results {
		if ok {
			count++
		}
	}
	if count != 5 {
		t.Fatalf("admitted %d", count)
	}
	if ok, err := a.Allow(t.Context(), "fixture", key+"other", 5, time.Minute); err != nil || !ok {
		t.Fatal("unrelated subject", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	received := make(chan struct{}, 1)
	joined := make(chan struct{})
	go func() {
		defer close(joined)
		b.Watch(ctx, key, func() {
			select {
			case received <- struct{}{}:
			default:
			}
		})
	}()
	timer := time.NewTimer(3 * time.Second)
	defer timer.Stop()
	for {
		if err := a.Notify(ctx, key); err != nil {
			t.Fatal(err)
		}
		select {
		case <-received:
			cancel()
			<-joined
			return
		case <-timer.C:
			t.Fatal("no invalidation")
		case <-time.After(20 * time.Millisecond):
		}
	}
}
