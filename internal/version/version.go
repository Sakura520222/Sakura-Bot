// Copyright 2026 Sakura-Bot
//
// 本项目采用 GNU Affero General Public License Version 3.0 (AGPL-3.0) 许可
//
// - 署名：必须提供本项目的原始来源链接
// - 相同方式共享：衍生作品必须采用相同的许可证
//
// 本项目源代码：https://github.com/CherrySakura0321/Sakura-Bot
// 许可证全文：参见 LICENSE 文件

// Package version 提供全仓库唯一的权威版本号常量。
package version

import (
	"encoding/hex"
	"os"
	"runtime/debug"
)

// Version 是 Sakura-Bot 的权威版本号。
var Version = "2.6.4"

// Revision may be injected by an image builder that compiles from a Git archive.
var Revision string

func BuildRevision() string {
	v := Revision
	if v == "" {
		v = os.Getenv("SAKURA_BUILD_REVISION")
	}
	if v == "" {
		if info, ok := debug.ReadBuildInfo(); ok {
			for _, item := range info.Settings {
				if item.Key == "vcs.revision" {
					v = item.Value
					break
				}
			}
		}
	}
	if len(v) != 40 && len(v) != 64 {
		return ""
	}
	if _, err := hex.DecodeString(v); err != nil {
		return ""
	}
	return v
}
