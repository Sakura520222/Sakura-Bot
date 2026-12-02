// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package wiki

import (
	"database/sql"
	"testing"
)

func TestWikiManualPagePublicationKeepsValidSiblingsAndRollsBackOnAuditFailure(t *testing.T) {
	f := newEvidenceGateFixture(t)
	ctx := t.Context()
	db := f.store.DB
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	exec := func(query string, args ...any) {
		t.Helper()
		_, err := db.ExecContext(ctx, query, args...)
		check(err)
	}
	count := func(query string, args ...any) int {
		t.Helper()
		var n int
		check(db.QueryRowContext(ctx, query, args...).Scan(&n))
		return n
	}
	addPage := func(title string) string {
		t.Helper()
		id := NewID()
		exec(`INSERT INTO wiki_pages (id,channel_id,entity_key,title,slug,kind,topic,locked,updated_at)
			VALUES (?,?,?,?,?,'Topic','活动',TRUE,UTC_TIMESTAMP(6))`, id, f.channel, id, title, id)
		return id
	}
	addRevision := func(page, title, source, hash, chunk string, approved bool) string {
		t.Helper()
		id := NewID()
		doc := EncodeJSON(map[string]any{"title": title, "standalone_edit": true})
		exec(`INSERT INTO wiki_page_revisions (id,channel_id,page_id,document,content_hash,search_text,approved,created_at)
			VALUES (?,?,?,?,?,?,?,UTC_TIMESTAMP(6))`, id, f.channel, page, doc, Digest(doc), title, approved)
		exec(`INSERT INTO wiki_evidence (revision_id,source_id,source_hash,chunk_id,start_offset,end_offset) VALUES (?,?,?,?,0,4)`,
			id, source, hash, chunk)
		return id
	}

	base := addRevision(f.page, "卡住的词条", f.caption, f.captionHash, f.captionChunk, true)
	edit := addRevision(f.page, "人工修订的标题", f.caption, f.captionHash, f.captionChunk, false)
	keep, stale := addPage("仍有来源的人工词条"), addPage("来源失效的人工词条")
	keepRevision := addRevision(keep, "仍有来源的人工词条", f.caption, f.captionHash, f.captionChunk, true)
	staleRevision := addRevision(stale, "来源失效的人工词条", f.image, f.imageHash, f.imageChunk, true)
	oldPublication := NewID()
	exec(`INSERT INTO wiki_publications (id,channel_id,profile,coverage,created_at) VALUES (?,?,'{}','{}',UTC_TIMESTAMP(6))`,
		oldPublication, f.channel)
	exec(`INSERT INTO wiki_publication_pages (publication_id,page_id,revision_id) VALUES (?,?,?),(?,?,?),(?,?,?)`,
		oldPublication, f.page, base, oldPublication, keep, keepRevision, oldPublication, stale, staleRevision)
	for _, target := range []string{keep, stale} {
		edge := Digest(f.page, target)
		exec(`INSERT INTO wiki_edges (id,channel_id,chunk_id,source_hash,source_page,target_page,kind,relation_json)
			VALUES (?,?,?,?,?,?,'related','{}')`, edge, f.channel, f.captionChunk, f.captionHash, f.page, target)
		exec("INSERT INTO wiki_publication_edges (publication_id,edge_id) VALUES (?,?)", oldPublication, edge)
	}
	cfg := DefaultWikiConfig()
	cfg.Enabled = true
	cfg.PublicationMode = "auto"
	exec(`UPDATE wiki_channels SET config=?, published_revision=?, access_verified=TRUE,
		verified_until=DATE_ADD(UTC_TIMESTAMP(6),INTERVAL 1 HOUR) WHERE id=?`, EncodeJSON(cfg), oldPublication, f.channel)
	jobID, err := f.store.EnqueuePageEdit(ctx, nil, f.channel, f.page, edit, base, "integration")
	check(err)
	exec(`UPDATE wiki_jobs SET status='completed', phase='ready', progress=JSON_SET(progress,'$.review_complete',CAST('true' AS JSON))
		WHERE id=?`, jobID)
	check(f.store.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := excludeUnavailableSourceTx(ctx, tx, f.channel, f.image)
		return err
	}))
	exec(`CREATE TRIGGER fail_page_publish_audit BEFORE INSERT ON wiki_review_actions FOR EACH ROW
		BEGIN IF NEW.action='publish' THEN SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT='synthetic publication failure'; END IF; END`)

	failed, err := f.knowledge.ReviewRevision(ctx, f.channel, edit, true, "integration")
	check(err)
	if failed["success"] != true || failed["publication_id"] != nil || mapString(failed, "publication_error") == "" {
		t.Fatalf("review should be accepted and publication failure reported: %+v", failed)
	}
	if count(`SELECT COUNT(*) FROM wiki_revision_reviews WHERE revision_id=? AND policy_key=? AND approved=TRUE`, edit, ManualReviewPolicy) != 1 ||
		count("SELECT COUNT(*) FROM wiki_publications WHERE id=? OR job_id=?", oldPublication, jobID) != 1 ||
		count("SELECT COUNT(*) FROM wiki_channels WHERE id=? AND published_revision=?", f.channel, oldPublication) != 1 ||
		count("SELECT COUNT(*) FROM wiki_page_revisions WHERE id=? AND approved=FALSE", edit) != 1 ||
		count("SELECT COUNT(*) FROM wiki_pages WHERE id=? AND locked=FALSE AND title='卡住的词条'", f.page) != 1 ||
		count("SELECT COUNT(*) FROM wiki_jobs WHERE id=? AND status='completed'", jobID) != 1 ||
		count("SELECT COUNT(*) FROM wiki_dirty_pages WHERE channel_id=?", f.channel) != 0 {
		t.Fatal("failed automatic publication did not roll back all of its writes")
	}
	exec("DROP TRIGGER fail_page_publish_audit")

	result, err := f.knowledge.ReviewRevision(ctx, f.channel, edit, true, "integration")
	check(err)
	publication := mapString(result, "publication_id")
	if publication == "" || publication == oldPublication {
		t.Fatalf("retry should publish the manual edit: %+v", result)
	}
	if count("SELECT COUNT(*) FROM wiki_publication_pages WHERE publication_id=?", publication) != 2 ||
		count("SELECT COUNT(*) FROM wiki_publication_pages WHERE publication_id=? AND page_id=? AND revision_id=?", publication, keep, keepRevision) != 1 ||
		count("SELECT COUNT(*) FROM wiki_publication_pages WHERE publication_id=? AND page_id=? AND revision_id=?", publication, f.page, edit) != 1 ||
		count("SELECT COUNT(*) FROM wiki_publication_edges WHERE publication_id=?", publication) != 1 ||
		count("SELECT COUNT(*) FROM wiki_publication_edges WHERE publication_id=? AND edge_id=?", publication, Digest(f.page, keep)) != 1 ||
		count("SELECT COUNT(*) FROM wiki_dirty_pages WHERE channel_id=? AND page_id=?", f.channel, stale) != 1 ||
		count("SELECT COUNT(*) FROM wiki_publication_pages WHERE publication_id=? AND page_id=? AND revision_id=?", oldPublication, stale, staleRevision) != 1 {
		t.Fatal("single-page publication did not preserve valid siblings and queue the stale page")
	}
}
