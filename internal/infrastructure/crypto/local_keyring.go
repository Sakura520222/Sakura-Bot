// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package crypto

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/filelock"
)

// LocalKeyRing creates a random encryption key on the self-hosted data volume.
// The previous derived key is retained for reads of already-encrypted data.
func LocalKeyRing(dataDir, legacySeed string) (*KeyRing, error) {
	if dataDir == "" {
		return nil, ErrInvalidKEK
	}
	dir := filepath.Join(dataDir, ".sakura-secrets")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return nil, errors.New("invalid self-hosted key directory")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	lock, err := filelock.Acquire(ctx, filepath.Join(dir, "keyring.lock"))
	if err != nil {
		return nil, err
	}
	defer lock.Close()
	path := filepath.Join(dir, "keyring")
	info, err = os.Lstat(path)
	if err == nil {
		if !info.Mode().IsRegular() || info.Size() > 4096 {
			return nil, ErrInvalidKEK
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		return ParseKEKFromEnv(string(data))
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	var active [32]byte
	if _, err := rand.Read(active[:]); err != nil {
		return nil, err
	}
	legacy := sha256.Sum256([]byte(legacySeed))
	encoded := "local-v2:" + hex.EncodeToString(active[:]) + ",local-v1:" + hex.EncodeToString(legacy[:])
	f, err := os.CreateTemp(dir, ".new-keyring-*")
	if err != nil {
		return nil, err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if _, err = f.WriteString(encoded + "\n"); err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return nil, err
	}
	if err = os.Rename(tmp, path); err != nil {
		return nil, fmt.Errorf("publish self-hosted keyring: %w", err)
	}
	return ParseKEKFromEnv(encoded)
}
