// Copyright 2026 Sakura-Bot
//
// 本项目采用 GNU Affero General Public License Version 3.0 (AGPL-3.0) 许可
//
// - 署名：必须提供本项目的原始来源链接
// - 相同方式共享：衍生作品必须采用相同的许可证
//
// 本项目源代码：https://github.com/CherrySakura0321/Sakura-Bot
// 许可证全文：参见 LICENSE 文件

// Package crypto 实现 Sakura-Bot 3.0 的凭据与 Session 信封加密（RFC §5.2.1）：
// 每条凭据使用随机 256-bit DEK 进行 AES-256-GCM 加密，并将 tenant_id + resource_type + resource_id
// 绑定为 AAD（附加认证数据），从密码学层面杜绝密文跨租户复制重放；支持按 key_version 无停机轮换 KEK。
package crypto

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

var (
	// ErrInvalidKEK 表示 KEK 缺失或格式非法。
	ErrInvalidKEK = errors.New("无效的主加密密钥 (KEK)")
	// ErrUnknownKeyVersion 表示密文引用的 key_version 未在 KeyRing 中注册。
	ErrUnknownKeyVersion = errors.New("未知的主密钥版本 (key_version)")
	// ErrDecryptFailed 表示密文损坏、密钥错误或 AAD（租户/资源归属）不匹配。
	ErrDecryptFailed = errors.New("信封解密失败（密文被篡改或跨租户 AAD 不匹配）")
)

// AADScope 绑定加密密文的租户与资源归属身份（RFC §5.2.1）。
type AADScope struct {
	TenantID     string
	ResourceType string
	ResourceID   string
}

func (a AADScope) bytes() ([]byte, error) {
	t := strings.TrimSpace(a.TenantID)
	rt := strings.TrimSpace(a.ResourceType)
	rid := strings.TrimSpace(a.ResourceID)
	if t == "" || rt == "" || rid == "" {
		return nil, errors.New("AADScope 的 tenant_id、resource_type 与 resource_id 均不能为空")
	}
	return []byte("sakura-v3:" + t + ":" + rt + ":" + rid), nil
}

// Envelope 表示一条可安全持久化至 MySQL 的信封加密载荷。
type Envelope struct {
	KeyVersion string `json:"kv"`
	WrappedDEK string `json:"wdek"`
	WrapNonce  string `json:"wn"`
	DataNonce  string `json:"dn"`
	Ciphertext string `json:"ct"`
}

// KeyRing 管理当前活跃 KEK 以及历史版本的 KEK，支持无停机主密钥轮换。
type KeyRing struct {
	activeVersion string
	keys          map[string][32]byte
}

// NewKeyRing 构造 KEK 密钥环；activeVersion 必须存在于 keys 中。
func NewKeyRing(activeVersion string, keys map[string][32]byte) (*KeyRing, error) {
	v := strings.TrimSpace(activeVersion)
	if v == "" || len(keys) == 0 {
		return nil, ErrInvalidKEK
	}
	if _, ok := keys[v]; !ok {
		return nil, fmt.Errorf("%w: 活跃版本 %q 不在密钥环中", ErrInvalidKEK, v)
	}
	copied := make(map[string][32]byte, len(keys))
	for k, val := range keys {
		copied[k] = val
	}
	return &KeyRing{activeVersion: v, keys: copied}, nil
}

// ParseKEKFromEnv 解析环境变量 SAKURA_MASTER_KEK（支持 64 位十六进制、Base64 32 字节，
// 或带版本前缀如 "v1:<secret>"，以及用逗号分隔的多版本列表 "v2:<new>,v1:<old>"，首项为活跃版本）。
func ParseKEKFromEnv(raw string) (*KeyRing, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, ErrInvalidKEK
	}
	keys := make(map[string][32]byte)
	active := ""
	for idx, entry := range strings.Split(trimmed, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		ver := fmt.Sprintf("v%d", idx+1)
		secret := entry
		if colon := strings.IndexByte(entry, ':'); colon > 0 {
			ver = strings.TrimSpace(entry[:colon])
			secret = strings.TrimSpace(entry[colon+1:])
		}
		key, err := decode32ByteKey(secret)
		if err != nil {
			return nil, fmt.Errorf("%w (%s): %v", ErrInvalidKEK, ver, err)
		}
		if active == "" {
			active = ver
		}
		keys[ver] = key
	}
	return NewKeyRing(active, keys)
}

func decode32ByteKey(secret string) ([32]byte, error) {
	var out [32]byte
	if secret == "" {
		return out, errors.New("空密钥")
	}
	if len(secret) == 64 {
		if b, err := hex.DecodeString(secret); err == nil && len(b) == 32 {
			copy(out[:], b)
			return out, nil
		}
	}
	for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
		if b, err := enc.DecodeString(secret); err == nil && len(b) == 32 {
			copy(out[:], b)
			return out, nil
		}
	}
	if len(secret) < 16 {
		return out, errors.New("明文口令 KEK 长度不得少于 16 字节")
	}
	return sha256.Sum256([]byte("sakura-kek-v1:" + secret)), nil
}

// ActiveVersion 返回当前加密使用的主密钥版本。
func (kr *KeyRing) ActiveVersion() string { return kr.activeVersion }

// Encrypt 使用随机 256-bit DEK 与 AES-256-GCM 加密明文，并将 AADScope 绑定至 DEK 包装与密文两层。
func (kr *KeyRing) Encrypt(plaintext []byte, scope AADScope) (*Envelope, error) {
	aad, err := scope.bytes()
	if err != nil {
		return nil, err
	}
	kek, ok := kr.keys[kr.activeVersion]
	if !ok {
		return nil, ErrUnknownKeyVersion
	}

	// 1. 生成每条记录独立的随机 256-bit DEK。
	var dek [32]byte
	if _, err := rand.Read(dek[:]); err != nil {
		return nil, fmt.Errorf("生成随机 DEK 失败: %w", err)
	}

	// 2. 用 DEK 加密明文（绑定 AAD）。
	dataNonce, dataCT, err := sealAESGCM(dek[:], plaintext, aad)
	if err != nil {
		return nil, err
	}

	// 3. 用 KEK 包装 DEK（同样绑定 AAD + key_version）。
	wrapAAD := append(append([]byte(nil), aad...), []byte(":"+kr.activeVersion)...)
	wrapNonce, wrappedDEK, err := sealAESGCM(kek[:], dek[:], wrapAAD)
	if err != nil {
		return nil, err
	}

	return &Envelope{
		KeyVersion: kr.activeVersion,
		WrappedDEK: base64.RawStdEncoding.EncodeToString(wrappedDEK),
		WrapNonce:  base64.RawStdEncoding.EncodeToString(wrapNonce),
		DataNonce:  base64.RawStdEncoding.EncodeToString(dataNonce),
		Ciphertext: base64.RawStdEncoding.EncodeToString(dataCT),
	}, nil
}

// Decrypt 使用 Envelope 中记录的 key_version 解包 DEK 并校验 AADScope 后解密。
func (kr *KeyRing) Decrypt(env *Envelope, scope AADScope) ([]byte, error) {
	if env == nil {
		return nil, ErrDecryptFailed
	}
	aad, err := scope.bytes()
	if err != nil {
		return nil, err
	}
	kek, ok := kr.keys[env.KeyVersion]
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrUnknownKeyVersion, env.KeyVersion)
	}

	wrappedDEK, err := base64.RawStdEncoding.DecodeString(env.WrappedDEK)
	if err != nil {
		return nil, ErrDecryptFailed
	}
	wrapNonce, err := base64.RawStdEncoding.DecodeString(env.WrapNonce)
	if err != nil {
		return nil, ErrDecryptFailed
	}
	dataNonce, err := base64.RawStdEncoding.DecodeString(env.DataNonce)
	if err != nil {
		return nil, ErrDecryptFailed
	}
	dataCT, err := base64.RawStdEncoding.DecodeString(env.Ciphertext)
	if err != nil {
		return nil, ErrDecryptFailed
	}

	wrapAAD := append(append([]byte(nil), aad...), []byte(":"+env.KeyVersion)...)
	dek, err := openAESGCM(kek[:], wrapNonce, wrappedDEK, wrapAAD)
	if err != nil {
		return nil, ErrDecryptFailed
	}

	plaintext, err := openAESGCM(dek, dataNonce, dataCT, aad)
	if err != nil {
		return nil, ErrDecryptFailed
	}
	return plaintext, nil
}

// EncryptString 加密字符串并序列化为 JSON 文本，便于直接入库。
func (kr *KeyRing) EncryptString(plaintext string, scope AADScope) (string, error) {
	env, err := kr.Encrypt([]byte(plaintext), scope)
	if err != nil {
		return "", err
	}
	b, err := json.Marshal(env)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// DecryptString 反序列化并解密信封 JSON 文本。
func (kr *KeyRing) DecryptString(encoded string, scope AADScope) (string, error) {
	var env Envelope
	if err := json.Unmarshal([]byte(encoded), &env); err != nil {
		return "", ErrDecryptFailed
	}
	plain, err := kr.Decrypt(&env, scope)
	if err != nil {
		return "", err
	}
	return string(plain), nil
}

// Rewrap 用当前活跃 KEK 重新包装已有密文（不解密重加密数据主体即可完成无停机轮换）。
func (kr *KeyRing) Rewrap(env *Envelope, scope AADScope) (*Envelope, error) {
	plain, err := kr.Decrypt(env, scope)
	if err != nil {
		return nil, err
	}
	return kr.Encrypt(plain, scope)
}

func sealAESGCM(key, plaintext, aad []byte) (nonce, ciphertext []byte, err error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, nil, err
	}
	nonce = make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, nil, err
	}
	return nonce, gcm.Seal(nil, nonce, plaintext, aad), nil
}

func openAESGCM(key, nonce, ciphertext, aad []byte) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	if len(nonce) != gcm.NonceSize() {
		return nil, ErrDecryptFailed
	}
	return gcm.Open(nil, nonce, ciphertext, aad)
}
