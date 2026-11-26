package crypto

import (
	"crypto/sha256"
	"sync"
	"testing"
)

func TestLocalEncryptionKeySurvivesBotTokenChange(t *testing.T) {
	dir := t.TempDir()
	old := "sakura-local-kek:old-fixture"
	h := sha256.Sum256([]byte(old))
	before, err := NewKeyRing("local-v1", map[string][32]byte{"local-v1": h})
	if err != nil {
		t.Fatal(err)
	}
	scope := AADScope{TenantID: "tenant", ResourceType: "test", ResourceID: "key"}
	oldSecret, err := before.EncryptString("before", scope)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	records := make(chan string, 4)
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r, err := LocalKeyRing(dir, old)
			if err != nil {
				t.Error(err)
				return
			}
			if r.ActiveVersion() != "local-v2" {
				t.Error("unexpected active key")
			}
			enc, err := r.EncryptString("after", scope)
			if err != nil {
				t.Error(err)
				return
			}
			records <- enc
		}()
	}
	wg.Wait()
	close(records)
	r, err := LocalKeyRing(dir, "sakura-local-kek:changed")
	if err != nil {
		t.Fatal(err)
	}
	if plain, err := r.DecryptString(oldSecret, scope); err != nil || plain != "before" {
		t.Fatal("legacy object", err)
	}
	for enc := range records {
		if plain, err := r.DecryptString(enc, scope); err != nil || plain != "after" {
			t.Fatal("new object", err)
		}
	}
}
