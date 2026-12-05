// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package edgerelay

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var (
	ErrAuth     = errors.New("device authentication failed")
	ErrDenied   = errors.New("relay or channel authorization unavailable")
	ErrInput    = errors.New("invalid relay request")
	ErrConflict = errors.New("relay state changed")
	ErrUpstream = errors.New("Telegram verification unavailable")
	ID          = regexp.MustCompile(`^[a-f0-9]{32}$`)
)

const (
	PairTTL       = 5 * time.Minute
	LeaseTTL      = 60 * time.Second
	ClockSkew     = 90 * time.Second
	HistoryJobTTL = 7 * 24 * time.Hour
	MaxBody       = 1 << 20
	PageSize      = 40
	Prefix        = "/edge/v1/devices/"
)

// HistoryCreatedHeader negotiates whether poll replies may include the history
// job's creation timestamp. It does not participate in authentication.
const HistoryCreatedHeader = "X-Sakura-Edge-History-Created"

type Claim struct {
	Code   string `json:"code"`
	Public []byte `json:"public_key"`
	Proof  []byte `json:"proof"`
}
type Rotation struct {
	Public []byte `json:"public_key"`
	Proof  []byte `json:"proof"`
}
type Device struct {
	Fingerprint string `json:"fingerprint,omitempty"`
	ID          string `json:"id"`
	Name        string `json:"name"`
	State       string `json:"state"`
	Owned       bool   `json:"owned"`
	Generation  int64  `json:"generation"`
	Expires     int64  `json:"expires_ms"`
	LastSeen    int64  `json:"last_seen_ms"`
}
type Pairing struct {
	Device Device `json:"device"`
	Code   string `json:"claim_code"`
	Until  int64  `json:"claim_until"`
}
type Principal struct {
	ID, Tenant, Owner      string
	TelegramID, Generation int64
	Public                 []byte
}
type Info struct {
	State      string `json:"state"`
	Device     string `json:"device_id"`
	Generation int64  `json:"generation"`
	TelegramID int64  `json:"telegram_id,string"`
	Expires    int64  `json:"expires_ms"`
}
type Work struct {
	index     IndexHistoryPin
	ID        string `json:"id"`
	Community string `json:"community_id"`
	Asset     string `json:"managed_chat_id"`
	Chat      int64  `json:"telegram_chat_id,string"`
	Username  string `json:"username,omitempty"`
	Since     int64  `json:"since"`
	CreatedMS int64  `json:"created_ms,omitempty"`
	Offset    int    `json:"offset"`
	Limit     int    `json:"limit"`
	Fence     string `json:"fence"`
	Until     int64  `json:"lease_until"`
}
type Lease struct {
	Job      string `json:"job"`
	Instance string `json:"instance"`
	Fence    string `json:"fence"`
}
type Message struct {
	ID     int64  `json:"id"`
	Date   int64  `json:"date"`
	Edited int64  `json:"edited"`
	Text   string `json:"text"`
}
type Report struct {
	Lease
	Previous int       `json:"previous"`
	Offset   int       `json:"offset"`
	Seen     int       `json:"seen"`
	Done     bool      `json:"done"`
	Messages []Message `json:"messages"`
}
type JobState struct {
	ID        string `json:"id"`
	Community string `json:"community_id"`
	Asset     string `json:"managed_chat_id"`
	State     string `json:"state"`
	Seen      int    `json:"seen_count"`
	Saved     int    `json:"saved_count"`
	Max       int    `json:"max_messages"`
	Error     string `json:"last_error,omitempty"`
}

func randomHex() (string, error) {
	b := make([]byte, 16)
	if _, e := rand.Read(b); e != nil {
		return "", e
	}
	return hex.EncodeToString(b), nil
}
func Hash(data []byte) string { h := sha256.Sum256(data); return hex.EncodeToString(h[:]) }
func PairProof(id, code string, pub []byte) []byte {
	return []byte("sakura-edge-pair-v1\n" + id + "\n" + Hash([]byte(code)) + "\n" + hex.EncodeToString(pub))
}
func RotateProof(id string, generation int64, old, next []byte) []byte {
	return []byte("sakura-edge-rotate-v1\n" + id + "\n" + strconv.FormatInt(generation, 10) + "\n" + hex.EncodeToString(old) + "\n" + hex.EncodeToString(next))
}
func canonical(path, gen, ts, nonce string, body []byte) []byte {
	return canonicalDigest(path, gen, ts, nonce, Hash(body))
}

func canonicalDigest(path, gen, ts, nonce, digest string) []byte {
	return []byte(strings.Join([]string{"sakura-edge-request-v1", "POST", path, gen, ts, nonce, digest}, "\n"))
}

const BodyDigestHeader = "X-Sakura-Edge-Body-SHA256"

var bodyDigestPattern = regexp.MustCompile(`^[a-f0-9]{64}$`)

func Sign(headers http.Header, path string, generation int64, body []byte, key ed25519.PrivateKey, now time.Time) error {
	return signDigest(headers, path, generation, Hash(body), key, now)
}

func SignBodyDigest(headers http.Header, path string, generation int64, digest string, key ed25519.PrivateKey, now time.Time) error {
	if !bodyDigestPattern.MatchString(digest) {
		return ErrInput
	}
	headers.Set(BodyDigestHeader, digest)
	return signDigest(headers, path, generation, digest, key, now)
}

func signDigest(headers http.Header, path string, generation int64, digest string, key ed25519.PrivateKey, now time.Time) error {
	nonce, e := randomHex()
	if e != nil {
		return e
	}
	gen := strconv.FormatInt(generation, 10)
	ts := strconv.FormatInt(now.UTC().Unix(), 10)
	headers.Set("X-Sakura-Edge-Generation", gen)
	headers.Set("X-Sakura-Edge-Time", ts)
	headers.Set("X-Sakura-Edge-Nonce", nonce)
	headers.Set("X-Sakura-Edge-Signature", base64.RawURLEncoding.EncodeToString(ed25519.Sign(key, canonicalDigest(path, gen, ts, nonce, digest))))
	return nil
}
func verify(headers http.Header, path string, generation int64, body, pub []byte, now time.Time) (string, error) {
	return verifyDigest(headers, path, generation, Hash(body), pub, now)
}

func verifyDigest(headers http.Header, path string, generation int64, digest string, pub []byte, now time.Time) (string, error) {
	for _, name := range []string{"X-Sakura-Edge-Generation", "X-Sakura-Edge-Time", "X-Sakura-Edge-Nonce", "X-Sakura-Edge-Signature"} {
		if len(headers.Values(name)) != 1 {
			return "", ErrAuth
		}
	}
	gen, ts, nonce := headers.Get("X-Sakura-Edge-Generation"), headers.Get("X-Sakura-Edge-Time"), headers.Get("X-Sakura-Edge-Nonce")
	stamp, e := strconv.ParseInt(ts, 10, 64)
	if e != nil || ts != strconv.FormatInt(stamp, 10) || stamp < now.Add(-ClockSkew).Unix() || stamp > now.Add(ClockSkew).Unix() || gen != strconv.FormatInt(generation, 10) || !ID.MatchString(nonce) || len(pub) != ed25519.PublicKeySize {
		return "", ErrAuth
	}
	sig, e := base64.RawURLEncoding.DecodeString(headers.Get("X-Sakura-Edge-Signature"))
	if e != nil || !ed25519.Verify(pub, canonicalDigest(path, gen, ts, nonce, digest), sig) {
		return "", ErrAuth
	}
	return nonce, nil
}
