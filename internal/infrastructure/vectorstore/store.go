// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package vectorstore stores private embeddings under a managed chat and
// embedding model. It is independent of the legacy global retrieval index.
package vectorstore

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

const (
	MaxBatch          = 32
	MaxDimension      = 4096
	MaxTextBytes      = 16 << 10
	DefaultSearchSize = 20
	MaxSearchSize     = 50
	maxIDBytes        = 128
)

var ErrInvalidInput = errors.New("invalid private vector input")

// Model identifies an embedding space. Dimensions alone cannot identify
// compatible vectors, so operators must change the ID when rotating models.
type Model struct {
	ID        string `json:"model"`
	Dimension int    `json:"dimension"`
}

func (m Model) Validate() error {
	if !validKey(m.ID) || m.Dimension < 1 || m.Dimension > MaxDimension {
		return fmt.Errorf("%w: invalid embedding model or dimension", ErrInvalidInput)
	}
	return nil
}

// Scope is constructed after the caller has authorized a managed chat.
type Scope struct {
	tenantID, communityID, managedChatID string
	model                                Model
	archiveIndex                         string
	shared                               bool
}

// NewArchiveScope isolates generated vectors from client-written documents and
// from earlier indexing configurations for this chat.
func NewArchiveScope(ctx context.Context, chat *tenant.ManagedChat, model Model, indexID string) (Scope, error) {
	if !validKey(indexID) {
		return Scope{}, ErrInvalidInput
	}
	scope, err := NewScope(ctx, chat, model)
	scope.archiveIndex = indexID
	return scope, err
}

// NewSharedScope is used only for a server-authorized, approved sharing generation.
// A revoked and later reapproved channel always gets a different generation.
func NewSharedScope(ctx context.Context, chat *tenant.ManagedChat, model Model, grantID string) (Scope, error) {
	s, err := NewArchiveScope(ctx, chat, model, grantID)
	s.shared = true
	return s, err
}

func NewScope(ctx context.Context, chat *tenant.ManagedChat, model Model) (Scope, error) {
	tenantID, err := tenant.RequireTenantID(ctx)
	if err != nil {
		return Scope{}, err
	}
	if chat == nil || chat.TenantID != tenantID {
		return Scope{}, tenant.ErrCrossTenantAccess
	}
	scope := Scope{
		tenantID: tenantID, communityID: chat.CommunityID,
		managedChatID: chat.ID, model: model,
	}
	return scope, scope.validate(ctx)
}

func (s Scope) validate(ctx context.Context) error {
	tenantID, err := tenant.RequireTenantID(ctx)
	if err != nil {
		return err
	}
	if s.tenantID != tenantID {
		return tenant.ErrCrossTenantAccess
	}
	if !validKey(s.tenantID) || !validKey(s.communityID) || !validKey(s.managedChatID) {
		return fmt.Errorf("%w: invalid chat scope", ErrInvalidInput)
	}
	return s.model.Validate()
}

func (s Scope) partitionKey() string {
	if s.shared {
		return hashKey(s.tenantID, s.communityID, s.managedChatID, s.model.ID, strconv.Itoa(s.model.Dimension), "platform-shared", s.archiveIndex)
	}
	if s.archiveIndex != "" {
		return hashKey(s.tenantID, s.communityID, s.managedChatID, s.model.ID, strconv.Itoa(s.model.Dimension), "archive", s.archiveIndex)
	}
	return hashKey(s.tenantID, s.communityID, s.managedChatID, s.model.ID, strconv.Itoa(s.model.Dimension))
}

func (s Scope) pointID(id string) string {
	key := hashKey(s.partitionKey(), id)
	// Qdrant uses UUIDs or unsigned integers for point IDs.
	return key[:8] + "-" + key[8:12] + "-8" + key[13:16] + "-a" + key[17:20] + "-" + key[20:32]
}

func hashKey(fields ...string) string {
	hash := sha256.Sum256([]byte(strings.Join(fields, "\x00")))
	return hex.EncodeToString(hash[:])
}

type Point struct {
	ID     string    `json:"id"`
	Text   string    `json:"text"`
	Vector []float32 `json:"vector"`
}

type Result struct {
	ID    string  `json:"id"`
	Text  string  `json:"text"`
	Score float64 `json:"score"`
}

type Store interface {
	Upsert(context.Context, Scope, []Point) error
	Search(context.Context, Scope, []float32, int) ([]Result, error)
	Delete(context.Context, Scope, []string) error
	ClearArchive(context.Context, Scope) error
}

func validKey(value string) bool {
	return value != "" && len(value) <= maxIDBytes && value == strings.TrimSpace(value) &&
		utf8.ValidString(value) && !strings.ContainsRune(value, '\x00')
}

func validVector(vec []float32, dim int) bool {
	if len(vec) != dim {
		return false
	}
	nonzero := false
	for _, value := range vec {
		if math.IsInf(float64(value), 0) || math.IsNaN(float64(value)) {
			return false
		}
		nonzero = nonzero || value != 0
	}
	return nonzero
}

func normalizedVector(vec []float32) []float32 {
	var squares float64
	for _, value := range vec {
		x := float64(value)
		squares += x * x
	}
	norm := math.Sqrt(squares)
	normalized := make([]float32, len(vec))
	for i, value := range vec {
		normalized[i] = float32(float64(value) / norm)
	}
	return normalized
}

func validateUpsert(ctx context.Context, scope Scope, points []Point) error {
	if err := scope.validate(ctx); err != nil {
		return err
	}
	if len(points) == 0 || len(points) > MaxBatch {
		return fmt.Errorf("%w: invalid batch size", ErrInvalidInput)
	}
	seen := make(map[string]struct{}, len(points))
	for i, point := range points {
		if !validKey(point.ID) || len(point.Text) > MaxTextBytes || strings.TrimSpace(point.Text) == "" ||
			!utf8.ValidString(point.Text) || !validVector(point.Vector, scope.model.Dimension) {
			return fmt.Errorf("%w: invalid point at position %d", ErrInvalidInput, i)
		}
		if _, ok := seen[point.ID]; ok {
			return fmt.Errorf("%w: duplicate point ID in batch", ErrInvalidInput)
		}
		seen[point.ID] = struct{}{}
	}
	return nil
}

func validateSearch(ctx context.Context, scope Scope, vector []float32, size int) error {
	if err := scope.validate(ctx); err != nil {
		return err
	}
	if size < 1 || size > MaxSearchSize || !validVector(vector, scope.model.Dimension) {
		return fmt.Errorf("%w: invalid search limit or vector", ErrInvalidInput)
	}
	return nil
}

func validateDelete(ctx context.Context, scope Scope, ids []string) error {
	if err := scope.validate(ctx); err != nil {
		return err
	}
	if len(ids) == 0 || len(ids) > MaxBatch {
		return fmt.Errorf("%w: invalid batch size", ErrInvalidInput)
	}
	for _, id := range ids {
		if !validKey(id) {
			return fmt.Errorf("%w: invalid point ID", ErrInvalidInput)
		}
	}
	return nil
}
