// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package botapi

import "context"

// DeliveryIssue contains operator metadata only, never Telegram message contents.
type DeliveryIssue struct {
	UpdateID  int64  `json:"update_id"`
	Status    string `json:"status"`
	Kind      string `json:"kind"`
	Attempts  int    `json:"attempts"`
	Retryable bool   `json:"retryable"`
	TraceID   string `json:"trace_id,omitempty"`
}

type QueueOperations interface {
	AccountID() string
	Counts(context.Context) (map[string]int64, error)
	RecentIssues(context.Context) ([]DeliveryIssue, error)
	RetryFailed(context.Context, int64) (bool, error)
	RetryFailedAudited(context.Context, int64, string) (bool, error)
}
