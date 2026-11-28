// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"os"

	"github.com/Sakura520222/Sakura-Bot/internal/logging"
	"github.com/Sakura520222/Sakura-Bot/internal/qaruntime"
)

func main() {
	logging.InstallProcessLogger("qa")
	os.Exit(qaruntime.RunProcess())
}
