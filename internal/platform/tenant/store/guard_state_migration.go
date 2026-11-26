// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package store

import (
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/guardstate"
)

func guardStateMigration() database.Migration {
	return database.Migration{Version: 40, Name: "guard_tenant_subject_state", Description: "按租户区分 Guard 名单、申诉草稿与验证助手", UpStatements: guardstate.Tables()}
}
