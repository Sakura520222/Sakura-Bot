// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package automation

import (
	"errors"
	"strings"
	"unicode/utf8"

	"github.com/Sakura520222/Sakura-Bot/internal/scheduler"
)

var (
	ErrInvalid  = errors.New("工作流定义无效")
	ErrConflict = errors.New("工作流版本或运行状态已改变")
	ErrMissing  = errors.New("指定社区内没有此工作流或运行")
	ErrDenied   = errors.New("当前成员没有执行此工作流所需的权限")
)

const (
	Manual       = "manual"
	External     = "external"
	Bound        = "chat.bound"
	Archived     = "archive.message"
	Removed      = "archive.removed"
	MemberJoined = "member.joined"
	GuardReport  = "guard.report"
	AIClassified = "ai.classified"
)

type Step struct {
	Kind    string `json:"kind"`
	Text    string `json:"text,omitempty"`
	Seconds int    `json:"seconds,omitempty"`
}

type Definition struct {
	Cron      string `json:"cron,omitempty"`
	Asset     string `json:"managed_chat_id,omitempty"`
	Name      string `json:"name"`
	Trigger   string `json:"trigger"`
	Contains  string `json:"contains"`
	Then      []Step `json:"then"`
	Otherwise []Step `json:"otherwise"`
	AllowTags bool   `json:"allow_tags"`
}

func (d Definition) Validate() error {
	switch d.Trigger {
	case Manual, External, Bound, Archived, Removed:
	case MemberJoined, GuardReport, AIClassified:
		if len(d.Asset) != 32 {
			return ErrInvalid
		}
	case "schedule":
		if len(d.Cron) > 128 || len(d.Asset) != 32 {
			return ErrInvalid
		}
		if _, err := scheduler.ParseCron(d.Cron); err != nil {
			return ErrInvalid
		}
	default:
		return ErrInvalid
	}
	if strings.TrimSpace(d.Name) == "" || utf8.RuneCountInString(d.Name) > 120 || utf8.RuneCountInString(d.Contains) > 128 || len(d.Then) == 0 || len(d.Then)+len(d.Otherwise) > 16 {
		return ErrInvalid
	}
	for _, actions := range [][]Step{d.Then, d.Otherwise} {
		for _, a := range actions {
			switch a.Kind {
			case "notice":
				if strings.TrimSpace(a.Text) == "" || utf8.RuneCountInString(a.Text) > 500 || a.Seconds != 0 {
					return ErrInvalid
				}
			case "tag":
				if !d.AllowTags || strings.TrimSpace(a.Text) == "" || utf8.RuneCountInString(a.Text) > 64 || a.Seconds != 0 {
					return ErrInvalid
				}
			case "wait":
				if a.Seconds < 1 || a.Seconds > 30*86400 || a.Text != "" {
					return ErrInvalid
				}
			case "approval":
				if a.Seconds != 0 || utf8.RuneCountInString(a.Text) > 500 {
					return ErrInvalid
				}
			default:
				return ErrInvalid
			}
		}
	}
	return nil
}

func (d Definition) DryRun(sample string) (string, []Step) {
	if d.Contains == "" || strings.Contains(strings.ToLower(sample), strings.ToLower(d.Contains)) {
		return "then", d.Then
	}
	return "otherwise", d.Otherwise
}
