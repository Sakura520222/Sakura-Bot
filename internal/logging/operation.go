// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package logging

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

type operationKey struct{}

type operation struct {
	traceID     string
	accountID   string
	tenantID    string
	communityID string
	actorID     string
}

// WithOperation attaches the server-issued trace and the authenticated account.
// Empty fields inherit the value from the parent operation.
func WithOperation(ctx context.Context, traceID, accountID string) context.Context {
	scope := operationFrom(ctx)
	if traceID != "" {
		scope.traceID = traceID
	}
	if accountID != "" {
		scope.accountID = accountID
	}
	return context.WithValue(ctx, operationKey{}, scope)
}

func operationFrom(ctx context.Context) operation {
	if ctx == nil {
		return operation{}
	}
	scope, _ := ctx.Value(operationKey{}).(operation)
	return scope
}

func TraceID(ctx context.Context) string { return operationFrom(ctx).traceID }

func AccountID(ctx context.Context) string { return operationFrom(ctx).accountID }

// WithSubject records the verified subject of an operation before dispatch.
// It does not grant permission to access a tenant.
func WithSubject(ctx context.Context, tenantID, communityID, actorID string) context.Context {
	scope := operationFrom(ctx)
	scope.tenantID, scope.communityID, scope.actorID = tenantID, communityID, actorID
	return context.WithValue(ctx, operationKey{}, scope)
}

// NewTraceID generates a request identifier without accepting a value from the caller.
func NewTraceID() string {
	var id [16]byte
	_, _ = rand.Read(id[:])
	return hex.EncodeToString(id[:])
}

// QueueTraceID gives a durable item the same trace on each consumer and retry.
func QueueTraceID(domain string, parts ...string) string {
	hash := sha256.Sum256([]byte(domain + "\x00" + strings.Join(parts, "\x00")))
	return hex.EncodeToString(hash[:16])
}
