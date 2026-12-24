// Copyright 2026 Sakura-Bot
//
// 本项目采用 GNU Affero General Public License Version 3.0 (AGPL-3.0) 许可
//
// - 署名：必须提供本项目的原始来源链接
// - 相同方式共享：衍生作品必须采用相同的许可证
//
// 本项目源代码：https://github.com/CherrySakura0321/Sakura-Bot
// 许可证全文：参见 LICENSE 文件

// Package database 提供 Sakura-Bot 3.0 基础设施层的数据库连接治理、
// 时间有序 UUIDv7、版本化 Schema Migration 与强约束 ScopedDB/TenantTx。
package database

import (
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"strings"
	"sync"
	"time"
)

var (
	uuidv7Mu     sync.Mutex
	uuidv7LastMS int64
	uuidv7Seq    uint16
)

// NewUUIDv7Bytes 生成符合 RFC 9562 的时间有序 UUIDv7（16 字节）。
// 同一毫秒内通过单调递增 12-bit 序列号避免并发乱序，减少 InnoDB B+ 树页分裂。
func NewUUIDv7Bytes() [16]byte {
	var b [16]byte
	if _, err := rand.Read(b[6:]); err != nil {
		panic(fmt.Sprintf("crypto/rand 读取失败: %v", err))
	}

	uuidv7Mu.Lock()
	nowMS := time.Now().UTC().UnixMilli()
	if nowMS <= uuidv7LastMS {
		// 时钟回拨或同毫秒高频调用：递增 12-bit 序号；溢出时向后顺延 1ms。
		uuidv7Seq++
		if uuidv7Seq >= 0x1000 {
			uuidv7LastMS++
			uuidv7Seq = 0
		}
		nowMS = uuidv7LastMS
	} else {
		uuidv7LastMS = nowMS
		// 新毫秒取随机 12-bit 起始值中的低 10 位，预留高 2 位给同毫秒递增。
		uuidv7Seq = binary.BigEndian.Uint16(b[6:8]) & 0x03ff
	}
	seq := uuidv7Seq
	uuidv7Mu.Unlock()

	// 48-bit Unix epoch milliseconds（big-endian）。
	b[0] = byte(nowMS >> 40)
	b[1] = byte(nowMS >> 32)
	b[2] = byte(nowMS >> 24)
	b[3] = byte(nowMS >> 16)
	b[4] = byte(nowMS >> 8)
	b[5] = byte(nowMS)

	// version = 7 (0111) + 12-bit monotonic rand_a。
	b[6] = 0x70 | byte((seq>>8)&0x0f)
	b[7] = byte(seq & 0xff)

	// RFC 9562 variant = 10xx。
	b[8] = (b[8] & 0x3f) | 0x80
	return b
}

// NewUUIDv7Hex 返回 32 位小写十六进制 UUIDv7，适配 CHAR(32) ascii_bin 列。
func NewUUIDv7Hex() string {
	b := NewUUIDv7Bytes()
	return hex.EncodeToString(b[:])
}

// NewUUIDv7 返回标准 36 位带连字符的 UUIDv7 字符串（8-4-4-4-12）。
func NewUUIDv7() string {
	b := NewUUIDv7Bytes()
	return FormatUUID(b)
}

// FormatUUID 将 16 字节 UUID 格式化为标准 8-4-4-4-12 小写字符串。
func FormatUUID(b [16]byte) string {
	var dst [36]byte
	hex.Encode(dst[0:8], b[0:4])
	dst[8] = '-'
	hex.Encode(dst[9:13], b[4:6])
	dst[13] = '-'
	hex.Encode(dst[14:18], b[6:8])
	dst[18] = '-'
	hex.Encode(dst[19:23], b[8:10])
	dst[23] = '-'
	hex.Encode(dst[24:36], b[10:16])
	return string(dst[:])
}

// NormalizeUUIDHex 将 32 位十六进制或 36 位标准 UUID 规范化为 32 位小写十六进制。
func NormalizeUUIDHex(raw string) (string, error) {
	cleaned := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(raw), "-", ""))
	if len(cleaned) != 32 {
		return "", fmt.Errorf("无效 UUID 长度: %q", raw)
	}
	if _, err := hex.DecodeString(cleaned); err != nil {
		return "", fmt.Errorf("无效 UUID 十六进制编码: %q", raw)
	}
	return cleaned, nil
}

// IsValidUUIDHex 判断字符串是否为合法 32 位小写十六进制 UUID。
func IsValidUUIDHex(s string) bool {
	if len(s) != 32 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}
