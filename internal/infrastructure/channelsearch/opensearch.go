// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package channelsearch

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

const MaxBatchSize = 128

// Each terms clause stays below OpenSearch's default limit. The combined
// request remains bounded even for a platform-wide public search.
const (
	openSearchTermsLimit = 65536
	MaxPublishedScopes   = 4 * openSearchTermsLimit
)

var (
	ErrInvalid  = errors.New("invalid channel search input")
	indexPrefix = regexp.MustCompile(`^[a-z][a-z0-9-]{0,47}$`)
	scopeKey    = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,96}$`)
)

// Scope refers to an already authorized managed-channel asset. The asset ID
// also distinguishes a new binding from a previous owner of the same channel.
type Scope struct {
	TenantID    string `json:"tenant_id"`
	CommunityID string `json:"community_id"`
	AssetID     string `json:"asset_id"`
	Generation  int64  `json:"generation"`
}

// Reference is rehydrated against the authoritative archive and its current
// access policy by the caller before showing a title, excerpt or link.
type Reference struct {
	Scope
	MessageID int64 `json:"message_id"`
	Revision  int64 `json:"revision"`
}

type Document struct {
	Reference
	PublishedAt int64    `json:"published_at"`
	Text        string   `json:"text"`
	Handles     []string `json:"handles,omitempty"`
	URLs        []string `json:"urls,omitempty"`
	Deleted     bool     `json:"deleted"`
}

type OpenSearch struct {
	endpoint, prefix, username, password string
	client                               *http.Client
	partitionsMu                         sync.Mutex
	partitions                           map[string]time.Time
}

func NewOpenSearch(endpoint, prefix, username, password string) (*OpenSearch, error) {
	u, err := url.Parse(strings.TrimSpace(endpoint))
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" || u.User != nil ||
		u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || !indexPrefix.MatchString(prefix) {
		return nil, ErrInvalid
	}
	return &OpenSearch{
		endpoint: strings.TrimRight(u.String(), "/"), prefix: prefix, username: username, password: password,
		partitions: make(map[string]time.Time),
		client: &http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}},
	}, nil
}

func (s Scope) validate(ctx context.Context) error {
	tid, err := tenant.RequireTenantID(ctx)
	if err != nil {
		return err
	}
	if tid != s.TenantID {
		return tenant.ErrCrossTenantAccess
	}
	if !s.valid() {
		return ErrInvalid
	}
	return nil
}

func (s Scope) valid() bool {
	return scopeKey.MatchString(s.TenantID) && scopeKey.MatchString(s.CommunityID) && scopeKey.MatchString(s.AssetID) && s.Generation > 0
}

func (s Scope) key() string {
	hash := sha256.Sum256([]byte(s.TenantID + "/" + s.CommunityID + "/" + s.AssetID + "/" + strconv.FormatInt(s.Generation, 10)))
	return hex.EncodeToString(hash[:])
}

func (r Reference) documentID() string {
	key := r.TenantID + "/" + r.CommunityID + "/" + r.AssetID + "/" + strconv.FormatInt(r.Generation, 10) + "/" + strconv.FormatInt(r.MessageID, 10)
	hash := sha256.Sum256([]byte(key))
	return hex.EncodeToString(hash[:])
}

func (s *OpenSearch) names(publishedAt int64) (index, writer string) {
	month := time.Unix(publishedAt, 0).UTC().Format("2006-01")
	return s.prefix + "-" + month, s.prefix + "-write-" + month
}

// EnsurePartition provisions the immutable original publication month. The
// write alias is specific to that month, including for edits and tombstones.
func (s *OpenSearch) EnsurePartition(ctx context.Context, publishedAt int64) error {
	if !validPublishedAt(publishedAt) {
		return ErrInvalid
	}
	index, writer := s.names(publishedAt)
	if s.partitionReady(index) {
		return nil
	}
	properties := map[string]any{}
	for _, field := range []string{"tenant_id", "community_id", "asset_id", "scope_key", "handles", "urls"} {
		properties[field] = map[string]any{"type": "keyword"}
	}
	properties["text"] = map[string]any{"type": "text", "analyzer": "cjk"}
	properties["published_at"] = map[string]any{"type": "date", "format": "epoch_second"}
	properties["deleted"] = map[string]any{"type": "boolean"}
	properties["message_id"] = map[string]any{"type": "long"}
	properties["revision"] = map[string]any{"type": "long"}
	properties["generation"] = map[string]any{"type": "long"}
	payload, err := json.Marshal(map[string]any{
		"mappings": map[string]any{"dynamic": "strict", "properties": properties},
		"aliases":  map[string]any{s.prefix + "-read": struct{}{}, writer: map[string]bool{"is_write_index": true}},
	})
	if err != nil {
		return err
	}
	var ack struct{ Acknowledged bool }
	err = s.request(ctx, http.MethodPut, "/"+index, "application/json", payload, &ack)
	var rejected *requestError
	if errors.As(err, &rejected) && rejected.kind == "resource_already_exists_exception" {
		if err = s.verifyPartitionAliases(ctx, index, writer); err != nil {
			return err
		}
		s.rememberPartition(index)
		return nil
	}
	if err == nil && !ack.Acknowledged {
		return errors.New("channel search partition was not acknowledged")
	}
	if err != nil {
		return err
	}
	s.rememberPartition(index)
	return nil
}

func (s *OpenSearch) verifyPartitionAliases(ctx context.Context, index, writer string) error {
	var response map[string]struct {
		Aliases map[string]struct {
			Write bool `json:"is_write_index"`
		}
	}
	if err := s.request(ctx, http.MethodGet, "/"+index+"/_alias", "application/json", nil, &response); err != nil {
		return err
	}
	aliases := response[index].Aliases
	if _, read := aliases[s.prefix+"-read"]; !read || !aliases[writer].Write {
		return errors.New("channel search partition aliases do not match the configured index")
	}
	return nil
}

func (s *OpenSearch) partitionReady(index string) bool {
	s.partitionsMu.Lock()
	defer s.partitionsMu.Unlock()
	return time.Now().Before(s.partitions[index])
}

func (s *OpenSearch) rememberPartition(index string) {
	s.partitionsMu.Lock()
	defer s.partitionsMu.Unlock()
	if len(s.partitions) >= 128 {
		clear(s.partitions)
	}
	s.partitions[index] = time.Now().Add(5 * time.Minute)
}

func (s *OpenSearch) forgetFailedPartitions(documents []Document) {
	s.partitionsMu.Lock()
	defer s.partitionsMu.Unlock()
	for _, doc := range documents {
		index, _ := s.names(doc.PublishedAt)
		delete(s.partitions, index)
	}
}

// Write applies absolute source revisions. A delete is indexed as a tombstone
// so an arbitrarily late history job cannot revive an earlier revision.
func (s *OpenSearch) Write(ctx context.Context, scope Scope, documents []Document) error {
	if err := scope.validate(ctx); err != nil {
		return err
	}
	if len(documents) == 0 || len(documents) > MaxBatchSize {
		return ErrInvalid
	}
	var body bytes.Buffer
	enc := json.NewEncoder(&body)
	for _, doc := range documents {
		if doc.Scope != scope || doc.MessageID <= 0 || doc.Revision <= 0 || !validPublishedAt(doc.PublishedAt) ||
			len(doc.Text) > 16<<10 || !utf8.ValidString(doc.Text) || !validIdentifiers(doc.Handles) || !validIdentifiers(doc.URLs) {
			return ErrInvalid
		}
		if doc.Deleted {
			doc.Text, doc.Handles, doc.URLs = "", nil, nil
		} else if len(doc.Handles) != 0 {
			handles := make([]string, len(doc.Handles))
			for i, handle := range doc.Handles {
				handles[i] = strings.ToLower(handle)
			}
			doc.Handles = handles
		}
		_, writer := s.names(doc.PublishedAt)
		if err := enc.Encode(map[string]any{"index": map[string]any{
			"_index": writer, "_id": doc.Reference.documentID(), "version_type": "external", "version": doc.Revision,
		}}); err != nil {
			return err
		}
		if err := enc.Encode(struct {
			Document
			ScopeKey string `json:"scope_key"`
		}{Document: doc, ScopeKey: scope.key()}); err != nil {
			return err
		}
	}
	var reply struct {
		Items []map[string]struct {
			Status int
			Error  struct{ Type string }
		}
	}
	if err := s.request(ctx, http.MethodPost, "/_bulk?require_alias=true", "application/x-ndjson", body.Bytes(), &reply); err != nil {
		s.forgetFailedPartitions(documents)
		return err
	}
	if len(reply.Items) != len(documents) {
		s.forgetFailedPartitions(documents)
		return errors.New("invalid channel search bulk response")
	}
	for _, result := range reply.Items {
		item, ok := result["index"]
		if !ok || (item.Status != 200 && item.Status != 201 && (item.Status != 409 || item.Error.Type != "version_conflict_engine_exception")) {
			s.forgetFailedPartitions(documents)
			return fmt.Errorf("channel search document write failed with status %d", item.Status)
		}
	}
	return nil
}

func (s *OpenSearch) Search(ctx context.Context, scope Scope, query string, limit int) ([]Reference, error) {
	if err := scope.validate(ctx); err != nil {
		return nil, err
	}
	return s.search(ctx, query, limit, []any{
		searchTerm("tenant_id", scope.TenantID), searchTerm("community_id", scope.CommunityID),
		searchTerm("asset_id", scope.AssetID), searchTerm("generation", scope.Generation),
	}, func(actual Scope) bool { return actual == scope })
}

// SearchPublished searches a server-resolved allowlist. These are candidates
// only. A public reader must recheck publication consent and the current
// source revision before returning anything to a visitor.
func (s *OpenSearch) SearchPublished(ctx context.Context, scopes []Scope, query string, limit int) ([]Reference, error) {
	if len(scopes) > MaxPublishedScopes {
		return nil, ErrInvalid
	}
	accepted := make(map[Scope]bool, len(scopes))
	keys := make([]string, 0, len(scopes))
	for _, scope := range scopes {
		if !scope.valid() {
			return nil, ErrInvalid
		}
		if !accepted[scope] {
			accepted[scope] = true
			keys = append(keys, scope.key())
		}
	}
	if len(keys) == 0 {
		return []Reference{}, nil
	}
	clauses := make([]any, 0, (len(keys)+openSearchTermsLimit-1)/openSearchTermsLimit)
	for start := 0; start < len(keys); start += openSearchTermsLimit {
		end := min(start+openSearchTermsLimit, len(keys))
		clauses = append(clauses, map[string]any{"terms": map[string]any{"scope_key": keys[start:end]}})
	}
	filter := clauses[0]
	if len(clauses) > 1 {
		filter = map[string]any{"bool": map[string]any{"should": clauses, "minimum_should_match": 1}}
	}
	return s.search(ctx, query, limit, []any{filter}, func(actual Scope) bool { return accepted[actual] })
}

func searchTerm(field string, value any) map[string]any {
	return map[string]any{"term": map[string]any{field: value}}
}

func (s *OpenSearch) search(ctx context.Context, query string, limit int, filters []any, accepts func(Scope) bool) ([]Reference, error) {
	query = strings.TrimSpace(query)
	if query == "" || len(query) > 1024 || !utf8.ValidString(query) || limit < 1 || limit > 50 {
		return nil, ErrInvalid
	}
	match := map[string]any{"match": map[string]any{"text": map[string]string{"query": query, "operator": "and"}}}
	identifier := !strings.ContainsAny(query, " \t\r\n")
	switch {
	case identifier && (strings.HasPrefix(query, "@") || strings.HasPrefix(query, "#")):
		match = searchTerm("handles", strings.ToLower(query))
	case identifier && (strings.HasPrefix(query, "https://") || strings.HasPrefix(query, "http://")):
		match = searchTerm("urls", query)
	case len(query) > 2 && query[0] == '"' && query[len(query)-1] == '"':
		match = map[string]any{"match_phrase": map[string]string{"text": query[1 : len(query)-1]}}
	}
	payload, err := json.Marshal(map[string]any{
		"size": limit, "track_total_hits": false, "timeout": "5s",
		"_source": []string{"tenant_id", "community_id", "asset_id", "generation", "message_id", "revision"},
		"query": map[string]any{"bool": map[string]any{
			"must": []any{match}, "filter": append(filters, searchTerm("deleted", false)),
		}},
	})
	if err != nil {
		return nil, err
	}
	var reply struct {
		TimedOut bool                 `json:"timed_out"`
		Shards   struct{ Failed int } `json:"_shards"`
		Hits     struct {
			Hits []struct {
				ID     string    `json:"_id"`
				Source Reference `json:"_source"`
			}
		}
	}
	err = s.request(ctx, http.MethodPost, "/"+s.prefix+"-read/_search?allow_partial_search_results=false", "application/json", payload, &reply)
	var rejected *requestError
	if errors.As(err, &rejected) && rejected.status == http.StatusNotFound && rejected.kind == "index_not_found_exception" {
		return []Reference{}, nil
	}
	if err != nil {
		return nil, err
	}
	if reply.TimedOut || reply.Shards.Failed != 0 || reply.Hits.Hits == nil || len(reply.Hits.Hits) > limit {
		return nil, errors.New("incomplete channel search response")
	}
	refs := make([]Reference, 0, len(reply.Hits.Hits))
	seen := make(map[string]bool, len(reply.Hits.Hits))
	for _, hit := range reply.Hits.Hits {
		r := hit.Source
		if !accepts(r.Scope) || r.MessageID <= 0 || r.Revision <= 0 || hit.ID != r.documentID() || seen[hit.ID] {
			return nil, errors.New("invalid channel search reference")
		}
		seen[hit.ID] = true
		refs = append(refs, r)
	}
	return refs, nil
}

type requestError struct {
	status int
	kind   string
}

func (e *requestError) Error() string { return fmt.Sprintf("channel search HTTP status %d", e.status) }

func (s *OpenSearch) request(ctx context.Context, method, path, contentType string, payload []byte, out any) error {
	r, err := http.NewRequestWithContext(ctx, method, s.endpoint+path, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	r.Header.Set("Content-Type", contentType)
	if s.username != "" {
		r.SetBasicAuth(s.username, s.password)
	}
	res, err := s.client.Do(r)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		var envelope struct{ Error struct{ Type string } }
		_ = json.NewDecoder(io.LimitReader(res.Body, 16<<10)).Decode(&envelope)
		return &requestError{status: res.StatusCode, kind: envelope.Error.Type}
	}
	return json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(out)
}

func validPublishedAt(value int64) bool {
	return value > 0 && value < 253402300800 // The first second of year 10000.
}

func validIdentifiers(values []string) bool {
	if len(values) > 64 {
		return false
	}
	for _, value := range values {
		if value == "" || len(value) > 2048 || !utf8.ValidString(value) {
			return false
		}
	}
	return true
}
