// Copyright 2026 Sakura-Bot
//
// 本项目采用 GNU Affero General Public License Version 3.0 (AGPL-3.0) 许可
//
// - 署名：必须提供本项目的原始来源链接
// - 相同方式共享：衍生作品必须采用相同的许可证
//
// 本项目源代码：https://github.com/CherrySakura0321/Sakura-Bot
// 许可证全文：参见 LICENSE 文件

package netpolicy

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"time"
)

// DeployMode 标识运行模式（与 config.DeployMode 一致）。
type DeployMode string

const (
	DeployModeSelfHosted DeployMode = "self_hosted"
	DeployModeSaaS       DeployMode = "saas"
)

var (
	// ErrSSRFBlocked 表示目标端点命中 SSRF 防护规则（内网/回环/云元数据地址被拒绝）。
	ErrSSRFBlocked = errors.New("目标地址被 SSRF 安全策略拦截")

	// cloudMetadataPrefixes 即使在 self_hosted 模式下也必须始终阻断的云元数据与链路本地地址段。
	cloudMetadataPrefixes = []netip.Prefix{
		netip.MustParsePrefix("169.254.0.0/16"), // AWS / GCP / Azure / 阿里云元数据段
		netip.MustParsePrefix("fe80::/10"),      // IPv6 Link-Local
		netip.MustParsePrefix("fd00:ec2::/32"),  // AWS IMDSv2 IPv6
	}
)

// IsCloudMetadataIP 判断地址是否属于云厂商元数据 / Link-Local 高危段。
func IsCloudMetadataIP(addr netip.Addr) bool {
	if !addr.IsValid() {
		return true
	}
	addr = addr.Unmap()
	for _, pfx := range cloudMetadataPrefixes {
		if pfx.Contains(addr) {
			return true
		}
	}
	return false
}

// ValidateBYOKEndpoint 按部署模式校验 BYOK 模型端点 BaseURL（RFC §8.2 / §15.1）：
//   - saas 模式：严禁回环、RFC1918 私网、CGNAT、云元数据、.local/.internal 主机名，
//     仅允许 HTTPS（或显式 80/443/标准非特权公网端口的 HTTP/HTTPS），彻底防 SSRF。
//   - self_hosted 模式：允许显式连接本机或局域网内自建推理服务（如 Ollama 127.0.0.1:11434、vLLM、内网 New-API），
//     但仍强制拦截云元数据（169.254.169.254 / metadata.google.internal）与非 HTTP(S) 协议。
func ValidateBYOKEndpoint(rawURL string, mode DeployMode) (string, error) {
	trimmed := strings.TrimRight(strings.TrimSpace(rawURL), "/")
	parsed, err := ParseHTTPURL(trimmed)
	if err != nil {
		return "", err
	}
	host := strings.TrimRight(strings.ToLower(parsed.Hostname()), ".")
	if host == "" {
		return "", errors.New("BYOK 端点缺少主机名")
	}
	if host == "metadata.google.internal" || host == "metadata.goog" || host == "169.254.169.254" {
		return "", ErrSSRFBlocked
	}
	if portStr := parsed.Port(); portStr != "" {
		p, err := strconv.Atoi(portStr)
		if err != nil || p < 1 || p > 65535 {
			return "", errors.New("BYOK 端点端口无效")
		}
	}

	if mode == DeployModeSaaS {
		if parsed.Scheme != "https" {
			return "", errors.New("SaaS 模式 BYOK 端点仅允许使用 HTTPS 协议")
		}
		if host == "localhost" || host == "localhost.localdomain" ||
			strings.HasSuffix(host, ".local") ||
			strings.HasSuffix(host, ".internal") ||
			strings.HasSuffix(host, ".localhost") {
			return "", ErrSSRFBlocked
		}
		if ip, ipErr := netip.ParseAddr(host); ipErr == nil {
			if !IsPublicIP(ip) {
				return "", ErrSSRFBlocked
			}
		} else {
			if !strings.Contains(host, ".") || reNumericHost.MatchString(host) {
				return "", ErrSSRFBlocked
			}
			lastDot := strings.LastIndexByte(host, '.')
			if !reASCIIAlpha.MatchString(host[lastDot+1:]) {
				return "", ErrSSRFBlocked
			}
		}
	} else {
		// self_hosted 模式：放行本机与内网推理端点，仅阻断云元数据段。
		if ip, ipErr := netip.ParseAddr(host); ipErr == nil {
			if IsCloudMetadataIP(ip) {
				return "", ErrSSRFBlocked
			}
		}
	}

	parsed.Fragment = ""
	return strings.TrimRight(parsed.String(), "/"), nil
}

// NewBYOKHTTPClient 构造分部署模式的 BYOK 安全出站 HTTP Client（防 DNS Rebinding TOCTOU）。
func NewBYOKHTTPClient(mode DeployMode, timeout time.Duration, resolver IPResolver) *http.Client {
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	if resolver == nil {
		resolver = net.DefaultResolver
	}
	dialer := &net.Dialer{Timeout: min(timeout, 10*time.Second)}
	transport := &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(address)
			if err != nil {
				return nil, err
			}
			var addrs []netip.Addr
			if ip, ipErr := netip.ParseAddr(host); ipErr == nil {
				addrs = []netip.Addr{ip}
			} else {
				addrs, err = resolver.LookupNetIP(ctx, "ip", host)
				if err != nil || len(addrs) == 0 {
					return nil, errors.New("DNS resolution failed")
				}
			}
			for _, addr := range addrs {
				if mode == DeployModeSaaS {
					if !IsPublicIP(addr) {
						return nil, ErrSSRFBlocked
					}
				} else if IsCloudMetadataIP(addr) {
					return nil, ErrSSRFBlocked
				}
			}
			var lastErr error
			for _, addr := range addrs {
				conn, dialErr := dialer.DialContext(ctx, network, net.JoinHostPort(addr.Unmap().String(), port))
				if dialErr == nil {
					return conn, nil
				}
				lastErr = dialErr
			}
			return nil, lastErr
		},
		TLSHandshakeTimeout:   min(timeout, 10*time.Second),
		ResponseHeaderTimeout: timeout,
		IdleConnTimeout:       60 * time.Second,
	}
	return &http.Client{
		Timeout:   timeout,
		Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}
