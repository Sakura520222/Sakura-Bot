// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package vectorstore

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/opmetrics"
)

// Qdrant uses one cosine collection per trusted model ID and dimension.
// Private point IDs and payload filters both include the full asset scope.
type Qdrant struct {
	base   string
	apiKey string
	client *http.Client
}

func NewQdrant(endpoint, apiKey string) (*Qdrant, error) {
	u, err := url.Parse(strings.TrimSpace(endpoint))
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" ||
		u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return nil, errors.New("invalid Qdrant endpoint URL")
	}
	return &Qdrant{
		base: strings.TrimRight(u.String(), "/"), apiKey: strings.TrimSpace(apiKey),
		client: &http.Client{
			Timeout: 15 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}, nil
}

// CheckReady verifies the configured credentials against the collection API.
// The service may be ready before the first collection has been created.
func (q *Qdrant) CheckReady(ctx context.Context) error {
	var result struct {
		Collections []json.RawMessage `json:"collections"`
	}
	if err := q.call(ctx, http.MethodGet, "/collections", nil, &result); err != nil {
		return err
	}
	if result.Collections == nil {
		return errors.New("invalid Qdrant collection inventory")
	}
	return nil
}

type qdrantStatus int

func (e qdrantStatus) Error() string { return fmt.Sprintf("Qdrant HTTP status %d", e) }

func statusIs(err error, options ...int) bool {
	var status qdrantStatus
	if !errors.As(err, &status) {
		return false
	}
	for _, code := range options {
		if int(status) == code {
			return true
		}
	}
	return false
}

func (q *Qdrant) call(ctx context.Context, method, path string, body, result any) error {
	var requestBody io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return err
		}
		requestBody = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, q.base+path, requestBody)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if q.apiKey != "" {
		req.Header.Set("api-key", q.apiKey)
	}
	resp, err := q.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("Qdrant %s %s: %w", method, path, qdrantStatus(resp.StatusCode))
	}

	const responseLimit = 8 << 20
	data, err := io.ReadAll(io.LimitReader(resp.Body, responseLimit+1))
	if err != nil {
		return err
	}
	if len(data) > responseLimit {
		return errors.New("Qdrant response exceeds size limit")
	}
	var reply struct {
		Status string          `json:"status"`
		Result json.RawMessage `json:"result"`
	}
	if err = json.Unmarshal(data, &reply); err != nil || reply.Status != "ok" || len(reply.Result) == 0 {
		return errors.New("invalid Qdrant response")
	}
	if result != nil {
		return json.Unmarshal(reply.Result, result)
	}
	return nil
}

func (q *Qdrant) mutate(ctx context.Context, method, path string, body any) error {
	var result struct {
		Status string `json:"status"`
	}
	if err := q.call(ctx, method, path, body, &result); err != nil {
		return err
	}
	if result.Status != "completed" {
		return errors.New("Qdrant mutation did not complete")
	}
	return nil
}

func collectionPath(model Model) string {
	return "/collections/sakura_private_" + hashKey(model.ID)[:32] + "_" + strconv.Itoa(model.Dimension)
}

type qdrantVectorSpec struct {
	Size     int    `json:"size"`
	Distance string `json:"distance"`
}

type qdrantCollection struct {
	Config struct {
		Params struct {
			Vectors qdrantVectorSpec `json:"vectors"`
		} `json:"params"`
	} `json:"config"`
	PayloadSchema map[string]struct {
		DataType string `json:"data_type"`
	} `json:"payload_schema"`
}

var scopeFields = [...]string{"tenant_id", "community_id", "managed_chat_id", "visibility"}

// In a cluster, collection metadata can become visible before a shard can
// serve its details. Retry only the metadata read while the shards settle.
func (q *Qdrant) readCollectionInfo(ctx context.Context, path string, info *qdrantCollection, afterCreate bool) error {
	delays := [...]time.Duration{100 * time.Millisecond, 250 * time.Millisecond, 500 * time.Millisecond, time.Second}
	for attempt := 0; ; attempt++ {
		err := q.call(ctx, http.MethodGet, path, nil, info)
		unavailable := statusIs(err, http.StatusInternalServerError, http.StatusServiceUnavailable)
		creating := afterCreate && statusIs(err, http.StatusNotFound)
		if attempt == len(delays) || !(unavailable || creating) {
			return err
		}
		timer := time.NewTimer(delays[attempt])
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

func (q *Qdrant) ensureCollection(ctx context.Context, path string, model Model) error {
	var info qdrantCollection
	err := q.readCollectionInfo(ctx, path, &info, false)
	want := qdrantVectorSpec{Size: model.Dimension, Distance: "Cosine"}
	if statusIs(err, http.StatusNotFound) {
		createErr := q.call(ctx, http.MethodPut, path, map[string]any{"vectors": want}, nil)
		if createErr != nil && !statusIs(createErr, http.StatusConflict, http.StatusBadRequest) {
			return createErr
		}
		// Concurrent app replicas may race to create the same
		// collection. Always read the actual schema after creation.
		err = q.readCollectionInfo(ctx, path, &info, true)
	}
	if err != nil {
		return err
	}
	if info.Config.Params.Vectors != want {
		return errors.New("incompatible Qdrant collection schema")
	}
	for _, key := range scopeFields {
		field, ok := info.PayloadSchema[key]
		if ok && field.DataType != "keyword" {
			return errors.New("incompatible Qdrant payload index")
		}
		if ok {
			continue
		}
		schema := map[string]any{"type": "keyword"}
		if key == "tenant_id" {
			schema["is_tenant"] = true
		}
		err := q.mutate(ctx, http.MethodPut, path+"/index?wait=true", map[string]any{
			"field_name": key, "field_schema": schema,
		})
		if statusIs(err, http.StatusConflict, http.StatusBadRequest) {
			// Treat a duplicate index creation as success only after
			// checking that the expected index really exists.
			if err := q.readCollectionInfo(ctx, path, &info, false); err != nil {
				return err
			}
			if info.PayloadSchema[key].DataType == "keyword" {
				continue
			}
		}
		if err != nil {
			return err
		}
	}
	return nil
}

type qdrantPayload struct {
	TenantID      string `json:"tenant_id"`
	CommunityID   string `json:"community_id"`
	ManagedChatID string `json:"managed_chat_id"`
	Visibility    string `json:"visibility"`
	ID            string `json:"document_id"`
	Text          string `json:"text"`
}

func scopePayload(scope Scope) qdrantPayload {
	visibility := "private"
	if scope.archiveIndex != "" {
		visibility = "private.archive." + scope.archiveIndex
	}
	if scope.shared {
		visibility = "platform.shared." + scope.archiveIndex
	}
	return qdrantPayload{
		TenantID: scope.tenantID, CommunityID: scope.communityID,
		ManagedChatID: scope.managedChatID, Visibility: visibility,
	}
}

type qdrantCondition struct {
	Key   string            `json:"key,omitempty"`
	Match map[string]string `json:"match,omitempty"`
	HasID []string          `json:"has_id,omitempty"`
}

type qdrantFilter struct {
	Must []qdrantCondition `json:"must"`
}

func scopeFilter(scope Scope) qdrantFilter {
	payload := scopePayload(scope)
	values := [...]string{payload.TenantID, payload.CommunityID, payload.ManagedChatID, payload.Visibility}
	filter := qdrantFilter{Must: make([]qdrantCondition, 0, len(scopeFields)+1)}
	for i, key := range scopeFields {
		filter.Must = append(filter.Must, qdrantCondition{Key: key, Match: map[string]string{"value": values[i]}})
	}
	return filter
}

func (q *Qdrant) Upsert(ctx context.Context, scope Scope, points []Point) error {
	if err := validateUpsert(ctx, scope, points); err != nil {
		return err
	}
	path := collectionPath(scope.model)
	if err := q.ensureCollection(ctx, path, scope.model); err != nil {
		return err
	}
	type record struct {
		ID      string        `json:"id"`
		Vector  []float32     `json:"vector"`
		Payload qdrantPayload `json:"payload"`
	}
	records := make([]record, len(points))
	for i, point := range points {
		payload := scopePayload(scope)
		payload.ID, payload.Text = point.ID, point.Text
		records[i] = record{ID: scope.pointID(point.ID), Vector: normalizedVector(point.Vector), Payload: payload}
	}
	return q.mutate(ctx, http.MethodPut, path+"/points?wait=true&ordering=strong", map[string]any{"points": records})
}

func (q *Qdrant) Search(ctx context.Context, scope Scope, vector []float32, size int) ([]Result, error) {
	if err := validateSearch(ctx, scope, vector, size); err != nil {
		return nil, err
	}
	started := time.Now()
	defer func() { opmetrics.ObserveVectorSearch(opmetrics.Qdrant, time.Since(started)) }()
	var response struct {
		Points []struct {
			ID      string        `json:"id"`
			Score   float64       `json:"score"`
			Payload qdrantPayload `json:"payload"`
		} `json:"points"`
	}
	// Quorum intersects results from a majority of replicas. Qdrant's
	// majority mode requires a response from every replica.
	err := q.call(ctx, http.MethodPost, collectionPath(scope.model)+"/points/query?consistency=quorum", map[string]any{
		"query": normalizedVector(vector), "limit": size, "filter": scopeFilter(scope),
		"with_payload": true, "params": map[string]bool{"exact": true},
	}, &response)
	if statusIs(err, http.StatusNotFound) {
		return []Result{}, nil
	}
	if err != nil {
		return nil, err
	}
	if response.Points == nil || len(response.Points) > size {
		return nil, errors.New("invalid Qdrant search results")
	}

	result := make([]Result, len(response.Points))
	for i, point := range response.Points {
		payload := point.Payload
		expected := scopePayload(scope)
		expected.ID, expected.Text = payload.ID, payload.Text
		if payload != expected || !validKey(payload.ID) || scope.pointID(payload.ID) != point.ID {
			return nil, errors.New("Qdrant returned a point outside the requested scope")
		}
		result[i] = Result{ID: payload.ID, Text: payload.Text, Score: point.Score}
	}
	return result, nil
}

func (q *Qdrant) Delete(ctx context.Context, scope Scope, ids []string) error {
	if err := validateDelete(ctx, scope, ids); err != nil {
		return err
	}
	matchingIDs := make([]string, len(ids))
	for i, id := range ids {
		matchingIDs[i] = scope.pointID(id)
	}
	filter := scopeFilter(scope)
	filter.Must = append(filter.Must, qdrantCondition{HasID: matchingIDs})
	return q.deleteFiltered(ctx, scope, filter)
}

func (q *Qdrant) ClearArchive(ctx context.Context, scope Scope) error {
	if err := scope.validate(ctx); err != nil {
		return err
	}
	if scope.archiveIndex == "" {
		return ErrInvalidInput
	}
	return q.deleteFiltered(ctx, scope, scopeFilter(scope))
}

func (q *Qdrant) deleteFiltered(ctx context.Context, scope Scope, filter qdrantFilter) error {
	err := q.mutate(ctx, http.MethodPost, collectionPath(scope.model)+"/points/delete?wait=true&ordering=strong", map[string]any{"filter": filter})
	if statusIs(err, http.StatusNotFound) {
		return nil
	}
	return err
}
