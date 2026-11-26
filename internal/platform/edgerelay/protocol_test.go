// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package edgerelay

import (
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"net/http"
	"testing"
	"time"
)

func TestSignatureScopeAndWindow(t *testing.T) {
	pub, key, e := ed25519.GenerateKey(rand.Reader)
	if e != nil {
		t.Fatal(e)
	}
	now := time.Now()
	h := http.Header{}
	p := Prefix + "00000000000070008000000000000001/poll"
	body := []byte(`{"instance":"00000000000070008000000000000003"}`)
	if e := Sign(h, p, 1, body, key, now); e != nil {
		t.Fatal(e)
	}
	if _, e := verify(h, p, 1, body, pub, now); e != nil {
		t.Fatal(e)
	}
	for _, v := range []struct {
		path       string
		generation int64
		data       []byte
		at         time.Time
	}{
		{p + "-other", 1, body, now}, {p, 2, body, now}, {p, 1, []byte("{}"), now}, {p, 1, body, now.Add(ClockSkew + 2*time.Second)},
	} {
		if _, e := verify(h, v.path, v.generation, v.data, pub, v.at); !errors.Is(e, ErrAuth) {
			t.Fatal("invalid signature input accepted")
		}
	}
	h.Add("X-Sakura-Edge-Nonce", h.Get("X-Sakura-Edge-Nonce"))
	if _, e := verify(h, p, 1, body, pub, now); !errors.Is(e, ErrAuth) {
		t.Fatal("duplicate auth header accepted")
	}
}
