// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package wiki

import (
	"context"
	"database/sql"
	"errors"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/mediaassets"
	"time"
)

func (r *Runtime) OriginalAvatar(ctx context.Context, cid string) ([]byte, string, int64, bool) {
	if !r.IsHostedHTTP() {
		return r.Avatar.Get(ctx, cid)
	}
	type cached struct {
		data         []byte
		mime, object string
		photo, at    int64
	}
	read := func() (cached, error) {
		var v cached
		e := r.Store.DB.QueryRowContext(ctx, `SELECT av.photo_id,av.mime,av.object_id,av.compat_image,av.checked_at FROM original_wiki_channel_avatars av
			JOIN wiki_channels c ON c.id=av.channel_id AND c.tenant_id=av.tenant_id
			WHERE av.tenant_id=? AND av.channel_id=? AND `+ChannelVisibleSQL("c")+r.Store.originalScope("c"), originalTenant, cid).Scan(&v.photo, &v.mime, &v.object, &v.data, &v.at)
		return v, e
	}
	v, e := read()
	if e != nil && !errors.Is(e, sql.ErrNoRows) {
		return nil, "", 0, false
	}
	missing := errors.Is(e, sql.ErrNoRows)
	ttl := AvatarStaleAfter
	if v.photo == 0 {
		ttl = AvatarNegativeTTL
	}
	if missing || time.Since(time.Unix(v.at, 0)) >= ttl {
		if !r.originalChannel(ctx, cid) {
			return nil, "", 0, false
		}
		if e := r.Store.WithTx(ctx, func(tx *sql.Tx) error { _, e := enqueueOriginal(ctx, tx, "avatar", cid, "", "", 0); return e }); e != nil {
			return nil, "", 0, false
		}
	}
	if missing {
		wait, cancel := context.WithTimeout(ctx, AvatarFetchTimeout)
		defer cancel()
		tick := time.NewTicker(400 * time.Millisecond)
		defer tick.Stop()
	await:
		for {
			select {
			case <-wait.Done():
				return nil, "", 0, false
			case <-tick.C:
				v, e = read()
				if e == nil {
					break await
				}
				if !errors.Is(e, sql.ErrNoRows) {
					return nil, "", 0, false
				}
			}
		}
	}
	if v.photo <= 0 {
		return nil, "", 0, false
	}
	if v.object != "" {
		if r.Store.objects == nil {
			return nil, "", 0, false
		}
		v.data, e = r.Store.objects.ReadWiki(ctx, mediaassets.WikiAvatar, v.object)
		if e != nil {
			return nil, "", 0, false
		}
	}
	return v.data, v.mime, v.photo, len(v.data) > 0
}
func (r *Runtime) refreshOriginalAvatar(ctx context.Context, cid string) (string, error) {
	if (r.bot() == nil || !r.bot().IsConnected()) && (r.userBot() == nil || !r.userBot().IsConnected()) {
		return "queued", nil
	}
	if !r.Reader.isChannelVisible(ctx, cid) {
		return "ineligible", nil
	}
	data, mime, pid, e := r.Avatar.Refresh(ctx, cid)
	if e != nil {
		return "queued", e
	}
	if !r.originalChannel(ctx, cid) || !r.Reader.isChannelVisible(ctx, cid) {
		return "ineligible", nil
	}
	var prior string
	var oldID int64
	e = r.Store.DB.QueryRowContext(ctx, `SELECT object_id,photo_id FROM original_wiki_channel_avatars WHERE tenant_id=? AND channel_id=?`, originalTenant, cid).Scan(&prior, &oldID)
	if e != nil && !errors.Is(e, sql.ErrNoRows) {
		return "queued", e
	}
	if e == nil && pid == oldID && len(data) > 0 {
		_, e = r.Store.DB.ExecContext(ctx, `UPDATE original_wiki_channel_avatars SET checked_at=UNIX_TIMESTAMP() WHERE tenant_id=? AND channel_id=?`, originalTenant, cid)
		return "done", e
	}
	var obj mediaassets.Asset
	if len(data) > 0 && r.Store.objects != nil {
		obj, e = r.Store.objects.StageWiki(ctx, mediaassets.WikiAvatar, mime, data)
		if e != nil {
			return "queued", e
		}
		data = nil
	}
	e = r.Store.WithTx(ctx, func(tx *sql.Tx) error {
		if obj.ID != "" {
			if e := r.Store.objects.PublishWiki(ctx, tx, obj); e != nil {
				return e
			}
		}
		if _, e := tx.ExecContext(ctx, `INSERT INTO original_wiki_channel_avatars(tenant_id,channel_id,photo_id,mime,object_id,compat_image,checked_at) VALUES(?,?,?,?,?,?,UNIX_TIMESTAMP())
   ON DUPLICATE KEY UPDATE photo_id=VALUES(photo_id),mime=VALUES(mime),object_id=VALUES(object_id),compat_image=VALUES(compat_image),checked_at=VALUES(checked_at)`, originalTenant, cid, pid, mime, obj.ID, data); e != nil {
			return e
		}
		if prior != "" && r.Store.objects != nil {
			return r.Store.objects.RetireWiki(ctx, tx, mediaassets.WikiAvatar, prior)
		}
		return nil
	})
	if e != nil {
		return "queued", e
	}
	return "done", nil
}
