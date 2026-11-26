// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package edgeclient

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/filelock"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/userbotpool"
	"golang.org/x/crypto/argon2"
)

type Access struct {
	MaxDays int              `json:"days"`
	Invite  string           `json:"invite,omitempty"`
	Peer    userbotpool.Peer `json:"peer"`
}
type Profile struct {
	Origin     string
	Device     string
	Generation int64
	TelegramID int64
	Key        ed25519.PrivateKey
	Pending    ed25519.PrivateKey
	Session    []byte
	Allowed    map[int64]Access
}
type encrypted struct {
	Version int    `json:"version"`
	Salt    []byte `json:"salt"`
	Nonce   []byte `json:"nonce"`
	Data    []byte `json:"ciphertext"`
}
type Vault struct {
	path    string
	file    *os.File
	salt    []byte
	cipher  cipher.AEAD
	Profile Profile
}

var errState = errors.New("cannot open encrypted Edge state with this passphrase")

const stateFormat = "sakura-edge-local-v1"

func OpenVault(ctx context.Context, path string, password []byte, create bool) (*Vault, error) {
	if len(password) < 12 {
		return nil, errors.New("local passphrase must contain at least 12 bytes")
	}
	p, e := filepath.Abs(path)
	if e != nil {
		return nil, e
	}
	if create {
		if e = os.MkdirAll(filepath.Dir(p), 0700); e != nil {
			return nil, e
		}
	}
	lock, stop := context.WithTimeout(ctx, 2*time.Second)
	defer stop()
	f, e := filelock.Acquire(lock, p+".lock")
	if e != nil {
		return nil, errors.New("Edge state is unavailable or another relay process holds its lock")
	}
	ok := false
	defer func() {
		if !ok {
			f.Close()
		}
	}()
	var header encrypted
	var data []byte
	input, e := os.Open(p)
	existing := !errors.Is(e, os.ErrNotExist)
	if existing {
		if e != nil {
			return nil, e
		}
		data, e = io.ReadAll(io.LimitReader(input, 4<<20))
		_ = input.Close()
		if e != nil || len(data) >= 4<<20 || json.Unmarshal(data, &header) != nil || header.Version != 1 || len(header.Salt) != 16 || len(header.Nonce) != 12 {
			return nil, errState
		}
	} else if !create {
		return nil, errState
	} else {
		header.Salt = make([]byte, 16)
		if _, e = rand.Read(header.Salt); e != nil {
			return nil, e
		}
	}
	key := argon2.IDKey(password, header.Salt, 2, 64*1024, 1, 32)
	defer clear(key)
	block, e := aes.NewCipher(key)
	if e != nil {
		return nil, e
	}
	box, e := cipher.NewGCM(block)
	if e != nil {
		return nil, e
	}
	v := &Vault{path: p, file: f, salt: header.Salt, cipher: box}
	if existing {
		plain, e := box.Open(nil, header.Nonce, header.Data, []byte(stateFormat))
		if e != nil {
			return nil, errState
		}
		defer clear(plain)
		if json.Unmarshal(plain, &v.Profile) != nil || len(v.Profile.Key) != ed25519.PrivateKeySize || v.Profile.Generation < 1 {
			return nil, errState
		}
	}
	if v.Profile.Allowed == nil {
		v.Profile.Allowed = map[int64]Access{}
	}
	ok = true
	return v, nil
}
func (v *Vault) Save() error {
	if len(v.Profile.Key) != ed25519.PrivateKeySize {
		return errState
	}
	plain, e := json.Marshal(v.Profile)
	if e != nil {
		return e
	}
	defer clear(plain)
	nonce := make([]byte, v.cipher.NonceSize())
	if _, e := rand.Read(nonce); e != nil {
		return e
	}
	content, e := json.Marshal(encrypted{1, v.salt, nonce, v.cipher.Seal(nil, nonce, plain, []byte(stateFormat))})
	if e != nil {
		return e
	}
	if len(content) >= 4<<20 {
		return errors.New("local Edge state exceeds 4 MiB")
	}
	f, e := os.CreateTemp(filepath.Dir(v.path), ".edge-*")
	if e != nil {
		return e
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if e = f.Chmod(0600); e == nil {
		_, e = f.Write(content)
	}
	if e == nil {
		e = f.Sync()
	}
	if ce := f.Close(); e == nil {
		e = ce
	}
	if e != nil {
		return e
	}
	return os.Rename(tmp, v.path)
}
func (v *Vault) Close() {
	clear(v.Profile.Key)
	clear(v.Profile.Pending)
	clear(v.Profile.Session)
	if v.file != nil {
		_ = v.file.Close()
	}
}
func (v *Vault) Forget() error { return os.Remove(v.path) }
