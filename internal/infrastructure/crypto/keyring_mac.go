// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package crypto

import (
	"crypto/hmac"
	"crypto/sha256"
	"sort"
)

// DomainMACs returns the active digest first, followed by digests using the
// remaining installed keys. The domain derives a key distinct from envelope encryption.
func (kr *KeyRing) DomainMACs(domain string, message []byte) [][sha256.Size]byte {
	if kr == nil || len(kr.keys) == 0 || domain == "" {
		return nil
	}
	versions := make([]string, 0, len(kr.keys)-1)
	for version := range kr.keys {
		if version != kr.activeVersion {
			versions = append(versions, version)
		}
	}
	sort.Strings(versions)
	versions = append([]string{kr.activeVersion}, versions...)
	digests := make([][sha256.Size]byte, 0, len(versions))
	for _, version := range versions {
		key := kr.keys[version]
		derive := hmac.New(sha256.New, key[:])
		derive.Write([]byte("sakura.keyring.hmac.v1\x00" + domain))
		mac := hmac.New(sha256.New, derive.Sum(nil))
		mac.Write(message)
		var digest [sha256.Size]byte
		copy(digest[:], mac.Sum(nil))
		digests = append(digests, digest)
	}
	return digests
}
