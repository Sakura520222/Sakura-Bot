// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package process

import "errors"

const ServiceGroupChildEnv = "SAKURA_SERVICE_GROUP_CHILD"
const ServiceGroupReloadExitCode = 75

var ErrServiceGroupReload = errors.New("original service group reload requested")
