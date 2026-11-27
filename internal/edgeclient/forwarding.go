// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package edgeclient

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/mtproto"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/distribution"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/edgerelay"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/userbotpool"
)

type edgeForwardReader interface {
	ReadEdgeSource(context.Context, userbotpool.Access, distribution.ReconciliationWork, userbotpool.Peer, []int64) (userbotpool.EdgeSourcePage, error)
	ReadEdgeMedia(context.Context, userbotpool.Access, distribution.ExternalMediaWork, userbotpool.Peer) (userbotpool.EdgeMediaPage, error)
}

func (a Agent) stepForward(ctx context.Context, instance string) (bool, error) {
	reader, supports := a.Telegram.(edgeForwardReader)
	if !supports {
		return false, nil
	}
	profile := &a.Vault.Profile
	var reply struct {
		Work *edgerelay.ForwardWork `json:"work"`
	}
	err := a.Wire.call(ctx, "forward-poll", struct {
		Instance string `json:"instance"`
	}{instance}, &reply, profile.Key, profile.Generation)
	if err != nil {
		var response *APIError
		if errors.As(err, &response) && response.Status == http.StatusNotFound {
			return false, nil
		}
		return false, err
	}
	if reply.Work == nil {
		return false, nil
	}
	w := *reply.Work
	if !edgerelay.ID.MatchString(w.Job) || !edgerelay.ID.MatchString(w.Fence) || !edgerelay.ID.MatchString(w.Rule) || w.Instance != instance ||
		w.Since <= 0 || w.PTS < 0 || len(w.IDs) > mtproto.ChannelSnapshotLimit ||
		w.Username == "" || distribution.PublicChannelUsername(w.Username) != w.Username {
		return true, edgerelay.ErrInput
	}
	switch w.Kind {
	case "source":
	case "media":
		if w.Message <= 0 || w.MediaID == "" || distribution.ExternalMediaLimit(w.MediaKind) == 0 {
			return true, edgerelay.ErrInput
		}
	default:
		return true, edgerelay.ErrInput
	}
	report := func(b edgerelay.ForwardReport) error {
		b.Lease = w.Lease
		return a.Wire.call(ctx, "forward-page", b, nil, profile.Key, profile.Generation)
	}
	allowed, ok := profile.Allowed[w.Chat]
	kind, rawID := mtproto.ParseMarkedPeerID(w.Chat)
	if !ok || kind != mtproto.PeerKindChannel || allowed.MaxDays < 1 {
		return true, report(edgerelay.ForwardReport{Fault: "local_not_allowed"})
	}
	floor := time.Now().Add(-time.Duration(allowed.MaxDays)*24*time.Hour - edgerelay.ClockSkew).Unix()
	if w.Kind == "source" && w.PTS == 0 && w.Backfill.PTS == 0 && w.Since < floor {
		return true, report(edgerelay.ForwardReport{Fault: "local_not_allowed"})
	}
	guard := func(c context.Context) error {
		return a.Wire.call(c, "forward-guard", w.Lease, nil, profile.Key, profile.Generation)
	}
	fail := func(problem error) error {
		reason, wait := userbotpool.EdgeForwardFault(problem)
		if reason == "session_expired" {
			clear(profile.Session)
			profile.Session = nil
			if err := a.Vault.Save(); err != nil {
				return err
			}
		}
		if err := report(edgerelay.ForwardReport{Fault: reason, Wait: wait}); err != nil {
			return err
		}
		if reason == "session_expired" {
			return problem
		}
		return nil
	}
	save := func(next []byte, peer userbotpool.Peer) error {
		if len(next) == 0 || peer.ID != rawID || peer.Hash == 0 {
			return edgerelay.ErrInput
		}
		allowed.Peer = peer
		profile.Allowed[w.Chat] = allowed
		profile.Session = next
		return a.Vault.Save()
	}
	if err := guard(ctx); err != nil {
		return true, err
	}
	source := distribution.ExternalSource{ChatID: w.Chat, Username: w.Username, Edge: profile.Device}
	rule := distribution.Rule{ID: w.Rule, SourceChat: w.Chat, Since: w.Since, External: &source, Mode: "copy"}
	access := userbotpool.Access{Session: profile.Session, Expected: profile.TelegramID, Guard: guard}
	if w.Kind == "media" {
		work := distribution.ExternalMediaWork{Rule: rule, Mapping: distribution.Mapping{SourceID: w.Message,
			Desired: distribution.Content{Kind: w.MediaKind, Media: distribution.Media{Unique: w.MediaID}}}}
		page, err := reader.ReadEdgeMedia(ctx, access, work, allowed.Peer)
		if err != nil {
			return true, fail(err)
		}
		if err := save(page.Session, page.Peer); err != nil {
			return true, err
		}
		return true, a.Wire.uploadForward(ctx, w, page.Name, page.Data, profile.Key, profile.Generation)
	}
	work := distribution.ReconciliationWork{Rule: rule, PTS: w.PTS, Backfill: w.Backfill, Side: distribution.ReconcileSource}
	page, err := reader.ReadEdgeSource(ctx, access, work, allowed.Peer, w.IDs)
	if err != nil {
		return true, fail(err)
	}
	if err := save(page.Session, page.Peer); err != nil {
		return true, err
	}
	// The local allowance bounds the historical contents that may leave the
	// relay. A tombstone carries only an ID and can remove a prior delivery.
	positions := make([]int64, 0, len(page.Result.Changes))
	changes := page.Result.Changes[:0]
	for _, change := range page.Result.Changes {
		if !change.Deleted && !change.Unreadable && change.Content.Changed < floor {
			continue
		}
		positions = append(positions, change.Content.SourcePTS)
		changes = append(changes, change)
	}
	page.Result.Changes = changes
	return true, report(edgerelay.ForwardReport{Result: &page.Result, SourcePTS: positions})
}

func (w *Wire) uploadForward(ctx context.Context, work edgerelay.ForwardWork, name string, data []byte, key ed25519.PrivateKey, generation int64) error {
	if !edgerelay.ID.MatchString(work.Job) || len(data) == 0 || int64(len(data)) > distribution.ExternalMediaLimit(work.MediaKind) {
		return edgerelay.ErrInput
	}
	if name == "" || strings.ContainsRune(name, 0) || len(name) > edgerelay.ForwardFileNameLimit {
		name = "attachment.bin"
	}
	prefix := []byte(name + "\x00")
	sum := sha256.New()
	_, _ = sum.Write(prefix)
	_, _ = sum.Write(data)
	digest := hex.EncodeToString(sum.Sum(nil))
	client := *w.http
	client.Timeout = 90 * time.Second
	return w.request(ctx, "forward-file/"+work.Job, "application/octet-stream",
		io.MultiReader(bytes.NewReader(prefix), bytes.NewReader(data)), int64(len(prefix)+len(data)), digest, nil, key, generation, &client)
}
