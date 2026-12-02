// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package edgeclient

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"syscall"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/platform/edgerelay"
)

type Wire struct {
	http           *http.Client
	origin, device string
}
type APIError struct {
	Status int
	Code   string
}

type relayTransportError struct {
	message string
	cause   error
}

func (e *relayTransportError) Error() string { return e.message }
func (e *relayTransportError) Unwrap() error { return e.cause }

func retryableRelayStartup(err error) bool {
	var api *APIError
	if errors.As(err, &api) {
		switch api.Status {
		case http.StatusRequestTimeout, http.StatusTooManyRequests, http.StatusInternalServerError,
			http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
			return true
		}
		return false
	}
	var transport *relayTransportError
	if !errors.As(err, &transport) {
		return false
	}
	cause := transport.cause
	if errors.Is(cause, io.EOF) || errors.Is(cause, io.ErrUnexpectedEOF) || errors.Is(cause, net.ErrClosed) {
		return true
	}
	var dns *net.DNSError
	if errors.As(cause, &dns) {
		return !dns.IsNotFound && (dns.Timeout() || dns.Temporary())
	}
	var network net.Error
	if errors.As(cause, &network) && network.Timeout() {
		return true
	}
	// Winsock and Unix use different errno values for broken connections.
	var op *net.OpError
	var errno syscall.Errno
	if !errors.As(cause, &op) || !errors.As(op.Err, &errno) {
		return false
	}
	switch errno {
	case syscall.ECONNABORTED, syscall.ECONNREFUSED, syscall.ECONNRESET, syscall.ENETDOWN, syscall.ENETRESET,
		syscall.ENETUNREACH, syscall.EHOSTUNREACH, syscall.EPIPE:
		return true
	case 10050, 10051, 10052, 10053, 10054, 10060, 10061, 10065: // Winsock network and connection failures.
		return true
	}
	return false
}

func (e *APIError) Error() string {
	if e.Status == 401 {
		return "Edge authentication failed: check pairing, device expiration and the device clock"
	}
	return fmt.Sprintf("Edge endpoint returned HTTP %d", e.Status)
}
func Origin(raw string) (string, error) {
	u, e := url.Parse(strings.TrimSpace(raw))
	if e != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.EscapedPath() != "" && u.EscapedPath() != "/") {
		return "", errors.New("enter an HTTPS origin without a path, query or credentials")
	}
	return "https://" + u.Host, nil
}
func NewWire(origin, device string, client *http.Client) (*Wire, error) {
	u, e := Origin(origin)
	if e != nil {
		return nil, e
	}
	if !edgerelay.ID.MatchString(device) {
		return nil, errors.New("invalid device ID")
	}
	if client == nil {
		client = &http.Client{}
	}
	copy := *client
	copy.Timeout = 30 * time.Second
	copy.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &Wire{&copy, u, device}, nil
}
func (w *Wire) call(ctx context.Context, op string, input, out any, key ed25519.PrivateKey, gen int64) error {
	switch op {
	case "claim", "hello", "rotate", "poll", "guard", "page", "fail", "unlink", "forward-poll", "forward-guard", "forward-page", "forward-watch", "forward-wake":
	default:
		return errors.New("unsupported Edge operation")
	}
	b, e := json.Marshal(input)
	if e != nil {
		return e
	}
	limit := edgerelay.MaxBody
	if op == "forward-page" {
		limit = edgerelay.MaxForwardPage
	}
	if len(b) > limit {
		return errors.New("Edge page exceeds size limit")
	}
	return w.request(ctx, op, "application/json", bytes.NewReader(b), int64(len(b)), edgerelay.Hash(b), out, key, gen, w.http)
}

func (w *Wire) request(ctx context.Context, op, contentType string, body io.Reader, size int64, digest string, out any, key ed25519.PrivateKey, gen int64, client *http.Client) error {
	path := edgerelay.Prefix + w.device + "/" + op
	req, e := http.NewRequestWithContext(ctx, http.MethodPost, w.origin+path, body)
	if e != nil {
		return e
	}
	req.ContentLength = size
	req.Header.Set("Content-Type", contentType)
	if op == "poll" {
		req.Header.Set(edgerelay.HistoryCreatedHeader, "1")
	}
	if op != "claim" {
		if len(key) != ed25519.PrivateKeySize {
			return errState
		}
		if e := edgerelay.SignBodyDigest(req.Header, path, gen, digest, key, time.Now()); e != nil {
			return e
		}
	}
	resp, e := client.Do(req)
	if e != nil {
		return &relayTransportError{message: "cannot reach the configured HTTPS relay origin", cause: e}
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		var failure struct {
			Code string `json:"code"`
		}
		_ = json.NewDecoder(io.LimitReader(resp.Body, 2048)).Decode(&failure)
		switch failure.Code {
		case "EDGE_DENIED", "EDGE_AUTH", "EDGE_PLAN", "EDGE_STALE", "EDGE_INVALID", "EDGE_UNAVAILABLE":
		default:
			failure.Code = ""
		}
		return &APIError{Status: resp.StatusCode, Code: failure.Code}
	}
	raw, e := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if e != nil {
		return &relayTransportError{message: "invalid relay response", cause: e}
	}
	if len(raw) >= 64<<10 {
		return errors.New("invalid relay response")
	}
	var env struct {
		Code string          `json:"code"`
		Data json.RawMessage `json:"data"`
	}
	if json.Unmarshal(raw, &env) != nil || env.Code != "OK" {
		return errors.New("invalid relay response envelope")
	}
	if out != nil {
		dec := json.NewDecoder(bytes.NewReader(env.Data))
		dec.DisallowUnknownFields()
		if e := dec.Decode(out); e != nil {
			return errors.New("invalid relay response payload")
		}
	}
	return nil
}
func (w *Wire) hello(ctx context.Context, key ed25519.PrivateKey, gen int64) (edgerelay.Info, error) {
	var info edgerelay.Info
	e := w.call(ctx, "hello", struct{}{}, &info, key, gen)
	if e == nil && (info.Device != w.device || info.Generation != gen || info.TelegramID <= 0) {
		e = errState
	}
	return info, e
}
func (w *Wire) Pair(ctx context.Context, v *Vault, code string) (edgerelay.Info, error) {
	p := &v.Profile
	if len(p.Key) == 0 {
		_, key, e := ed25519.GenerateKey(rand.Reader)
		if e != nil {
			return edgerelay.Info{}, e
		}
		p.Origin, p.Device, p.Key, p.Generation = w.origin, w.device, key, 1
		if e := v.Save(); e != nil {
			return edgerelay.Info{}, e
		}
	} else if p.Origin != w.origin || p.Device != w.device {
		return edgerelay.Info{}, errors.New("this file belongs to another paired device")
	}
	// A previous claim may have committed before the device received the reply.
	if i, e := w.hello(ctx, p.Key, p.Generation); e == nil {
		p.TelegramID = i.TelegramID
		return i, v.Save()
	}
	pk := p.Key.Public().(ed25519.PublicKey)
	claim := edgerelay.Claim{Code: code, Public: pk, Proof: ed25519.Sign(p.Key, edgerelay.PairProof(w.device, code, pk))}
	var info edgerelay.Info
	e := w.call(ctx, "claim", claim, &info, nil, 0)
	if e != nil {
		return info, e
	}
	if info.Device != w.device || info.TelegramID <= 0 || info.Generation != 1 {
		return info, errState
	}
	p.TelegramID = info.TelegramID
	return info, v.Save()
}
func (w *Wire) recoverKey(ctx context.Context, v *Vault) error {
	p := &v.Profile
	if len(p.Pending) == 0 {
		return nil
	}
	if len(p.Pending) != ed25519.PrivateKeySize {
		return errState
	}
	if _, e := w.hello(ctx, p.Pending, p.Generation+1); e != nil {
		var api *APIError
		if !errors.As(e, &api) || api.Status != 401 {
			return e
		}
		pk := p.Pending.Public().(ed25519.PublicKey)
		claim := edgerelay.Rotation{Public: pk, Proof: ed25519.Sign(p.Pending, edgerelay.RotateProof(p.Device, p.Generation, p.Key.Public().(ed25519.PublicKey), pk))}
		if e = w.call(ctx, "rotate", claim, nil, p.Key, p.Generation); e != nil {
			return e
		}
	}
	clear(p.Key)
	p.Key, p.Pending, p.Generation = p.Pending, nil, p.Generation+1
	return v.Save()
}
func (w *Wire) Rotate(ctx context.Context, v *Vault) error {
	if len(v.Profile.Pending) == 0 {
		_, key, e := ed25519.GenerateKey(rand.Reader)
		if e != nil {
			return e
		}
		v.Profile.Pending = key
		if e = v.Save(); e != nil {
			return e
		}
	}
	return w.recoverKey(ctx, v)
}
