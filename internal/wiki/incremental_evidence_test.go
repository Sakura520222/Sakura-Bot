// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package wiki

import (
	"database/sql"
	"errors"
	"testing"
)

func TestIncrementalRebuildKeepsValidPublishedPages(t *testing.T) {
	f := newEvidenceGateFixture(t)
	ctx := t.Context()
	engine := &Engine{Store: f.store, Knowledge: f.knowledge}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	exec := func(query string, args ...any) {
		t.Helper()
		_, err := f.store.DB.ExecContext(ctx, query, args...)
		must(err)
	}
	page, err := engine.getPageByID(ctx, f.channel, f.page)
	must(err)
	oldRevision, err := f.knowledge.BuildPage(ctx, f.job, *page, 1)
	must(err)
	if oldRevision == "" || f.evidence(t, oldRevision) != "1:0,2:0,2:0" {
		t.Fatal("fixture did not create the original revision with mixed evidence")
	}
	exec("UPDATE wiki_page_revisions SET approved=TRUE WHERE id=?", oldRevision)
	untouchedPage, untouchedRevision, publication := NewID(), NewID(), NewID()
	exec(`INSERT INTO wiki_pages(id,channel_id,entity_key,title,slug,kind,topic,updated_at)
		VALUES(?,?,?,'Unaffected page',?,'Topic','活动',UTC_TIMESTAMP(6))`, untouchedPage, f.channel, untouchedPage, untouchedPage)
	exec(`INSERT INTO wiki_page_revisions(id,channel_id,page_id,document,content_hash,search_text,approved,created_at)
		VALUES(?,?,?,'{}',?,'Unaffected page',TRUE,UTC_TIMESTAMP(6))`, untouchedRevision, f.channel, untouchedPage, Digest(untouchedRevision))
	exec(`INSERT INTO wiki_evidence(revision_id,source_id,source_hash,chunk_id,start_offset,end_offset)
		VALUES(?,?,?,?,0,4)`, untouchedRevision, f.caption, f.captionHash, f.captionChunk)
	exec(`INSERT INTO wiki_publications(id,channel_id,profile,coverage,created_at,content_hash)
		VALUES(?,?,'{}','{}',UTC_TIMESTAMP(6),?)`, publication, f.channel, Digest(publication))
	exec(`INSERT INTO wiki_publication_pages(publication_id,page_id,revision_id) VALUES(?,?,?),(?,?,?)`,
		publication, f.page, oldRevision, publication, untouchedPage, untouchedRevision)
	exec("UPDATE wiki_channels SET published_revision=? WHERE id=?", publication, f.channel)
	must(f.store.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := excludeUnavailableSourceTx(ctx, tx, f.channel, f.image)
		return err
	}))
	var dirty int
	must(f.store.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM wiki_dirty_pages WHERE channel_id=?", f.channel).Scan(&dirty))
	if dirty != 0 || f.publishable(t, oldRevision) {
		t.Fatal("fixture needs an invalid published revision without a dirty marker")
	}
	channel, err := f.store.GetChannel(ctx, f.channel)
	must(err)
	channel.Config.MinEntitySources = 1
	must(engine.AssembleIncremental(ctx, f.job, channel))
	staged := extractRevisionMap(f.job.Cursor)
	newRevision := staged[f.page]
	if len(staged) != 1 || newRevision == "" || newRevision == oldRevision || f.evidence(t, newRevision) != "1:0" || !f.publishable(t, newRevision) {
		t.Fatalf("only the invalid page should be reconstructed from its surviving evidence: %+v", staged)
	}
	manifest, err := f.knowledge.ExpandRevisions(ctx, nil, channel, f.job.Cursor)
	must(err)
	if len(manifest) != 2 || manifest[f.page] != newRevision || manifest[untouchedPage] != untouchedRevision {
		t.Fatalf("unchanged valid pages must remain in the publication manifest: %+v", manifest)
	}
}

func TestIncrementalRecoveryRepairsAllStaleCheckpointRevisions(t *testing.T) {
	f := newEvidenceGateFixture(t)
	ctx := t.Context()
	runtime := NewRuntime(f.store, nil, nil)
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	exec := func(query string, args ...any) {
		t.Helper()
		_, err := f.store.DB.ExecContext(ctx, query, args...)
		check(err)
	}
	cfg := DefaultWikiConfig()
	cfg.Enabled = true
	cfg.MinEntitySources = 1
	cfg.AIReviewEnabled = false
	exec(`UPDATE wiki_channels SET config=?, access_verified=TRUE,
		verified_until=DATE_ADD(UTC_TIMESTAMP(6),INTERVAL 1 HOUR) WHERE id=?`, EncodeJSON(cfg), f.channel)

	revisions := map[string]any{}
	var stalePages []string
	for range 3 {
		pageID, revisionID := NewID(), NewID()
		exec(`INSERT INTO wiki_pages(id,channel_id,entity_key,title,slug,kind,topic,updated_at)
			VALUES(?,?,?,'Mixed evidence',?,'Topic','活动',UTC_TIMESTAMP(6))`, pageID, f.channel, pageID, pageID)
		exec(`INSERT INTO wiki_page_revisions(id,channel_id,page_id,job_id,document,content_hash,search_text,created_at)
			VALUES(?,?,?,?,'{}',?,'Mixed evidence',UTC_TIMESTAMP(6))`, revisionID, f.channel, pageID, f.job.ID, Digest(revisionID))
		exec(`INSERT INTO wiki_evidence(revision_id,source_id,source_hash,chunk_id,start_offset,end_offset)
			VALUES(?,?,?,?,0,4),(?,?,?,?,0,4)`, revisionID, f.image, f.imageHash, f.imageChunk,
			revisionID, f.caption, f.captionHash, f.captionChunk)
		exec(`INSERT INTO wiki_facts(id,channel_id,page_id,chunk_id,source_hash,fact)
			SELECT ?,channel_id,?,chunk_id,source_hash,fact FROM wiki_facts WHERE page_id=? AND chunk_id=?`,
			Digest(pageID), pageID, f.page, f.captionChunk)
		revisions[pageID] = revisionID
		stalePages = append(stalePages, pageID)
	}
	keepPage, keepRevision := NewID(), NewID()
	exec(`INSERT INTO wiki_pages(id,channel_id,entity_key,title,slug,kind,topic,updated_at)
		VALUES(?,?,?,'Keep',?,'Topic','活动',UTC_TIMESTAMP(6))`, keepPage, f.channel, keepPage, keepPage)
	exec(`INSERT INTO wiki_page_revisions(id,channel_id,page_id,job_id,document,content_hash,search_text,created_at)
		VALUES(?,?,?,?,'{}',?,'Keep',UTC_TIMESTAMP(6))`, keepRevision, f.channel, keepPage, f.job.ID, Digest(keepRevision))
	exec(`INSERT INTO wiki_evidence(revision_id,source_id,source_hash,chunk_id,start_offset,end_offset)
		VALUES(?,?,?,?,0,4)`, keepRevision, f.caption, f.captionHash, f.captionChunk)
	revisions[keepPage] = keepRevision
	check(f.store.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := excludeUnavailableSourceTx(ctx, tx, f.channel, f.image)
		return err
	}))
	f.job.Cursor["revisions"] = revisions
	f.job.Cursor["review_policy"] = SkippedAIReview
	f.job.Progress["generation_complete"] = true
	f.job.Progress["review_complete"] = true
	// The saved checkpoint was already stale when this generation was recorded.
	f.job.Progress["assembled_generation"] = f.generation(t)
	f.job.Progress["source_generation"] = f.generation(t)
	check(f.store.CheckpointJob(ctx, f.job, "ready", false))
	_, err := f.knowledge.Publish(ctx, f.channel, f.job.ID, "integration", WithRunningJob(f.job))
	if !errors.Is(err, errPublicationEvidence) {
		t.Fatalf("stale publish should return an evidence error: %v", err)
	}
	check(runtime.handleJobError(ctx, f.job, err))
	exec("UPDATE wiki_jobs SET next_attempt=UTC_TIMESTAMP(6) WHERE id=?", f.job.ID)
	job, err := f.store.ClaimJob(ctx)
	check(err)
	if job == nil || job.ID != f.job.ID || job.Phase != "assemble" || job.Attempts != 0 {
		t.Fatalf("repair should resume the same job without spending retries: %+v", job)
	}
	channel, err := f.store.GetChannel(ctx, f.channel)
	check(err)
	check(runtime.Engine.AssembleIncremental(ctx, job, channel))
	staged := extractRevisionMap(job.Cursor)
	if len(staged) != 4 || staged[keepPage] != keepRevision {
		t.Fatalf("repair should preserve valid staged work: %v", staged)
	}
	for _, pageID := range stalePages {
		revisionID := staged[pageID]
		if revisionID == "" || revisionID == revisions[pageID] || f.evidence(t, revisionID) != "1:0" {
			t.Fatalf("page %s did not rebuild from the surviving citation: %s", pageID, revisionID)
		}
	}
	check(runtime.Engine.Review(ctx, job, channel))
	publication, err := f.knowledge.Publish(ctx, f.channel, job.ID, "integration", WithRunningJob(job))
	check(err)
	var count int
	check(f.store.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM wiki_publication_pages WHERE publication_id=?", publication).Scan(&count))
	if count != 4 {
		t.Fatalf("publication should include all four valid pages, got %d", count)
	}
}
