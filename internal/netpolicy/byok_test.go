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
	"net/http"
	"net/netip"
	"testing"
	"time"
)

type stubResolver struct {
	addrs []netip.Addr
}

func (s stubResolver) LookupNetIP(_ context.Context, _, _ string) ([]netip.Addr, error) {
	return s.addrs, nil
}

func TestValidateBYOKEndpointModes(t *testing.T) {
	// 1. SaaS 模式严格阻断内网/本地/元数据/明文 HTTP。
	saasBlocked := []string{
		"http://api.openai.com/v1",
		"https://127.0.0.1:11434/v1",
		"https://localhost:8000/v1",
		"https://169.254.169.254/latest/meta-data",
		"https://10.0.0.5:8080/v1",
		"https://192.168.1.10/v1",
		"https://ollama.internal/v1",
		"https://metadata.google.internal/computeMetadata/v1",
	}
	for _, u := range saasBlocked {
		if _, err := ValidateBYOKEndpoint(u, DeployModeSaaS); err == nil {
			t.Fatalf("SaaS 模式必须拦截不安全 BYOK 端点 %q", u)
		}
	}

	// SaaS 模式放行合法公网 HTTPS 端点（含自定义非特权端口）。
	for _, u := range []string{
		"https://api.openai.com/v1/",
		"https://openrouter.ai/api/v1",
		"https://llm.example.com:8443/v1",
	} {
		got, err := ValidateBYOKEndpoint(u, DeployModeSaaS)
		if err != nil || got == "" {
			t.Fatalf("SaaS 模式应放行公网 HTTPS 端点 %q: %v", u, err)
		}
	}

	// 2. 自部署模式允许本地 Ollama / 内网 vLLM，但仍阻断云元数据地址。
	for _, u := range []string{
		"http://127.0.0.1:11434/v1",
		"http://host.docker.internal:8000/v1",
		"http://192.168.1.50:3000/v1",
	} {
		if _, err := ValidateBYOKEndpoint(u, DeployModeSelfHosted); err != nil {
			t.Fatalf("自部署模式应放行内网推理端点 %q: %v", u, err)
		}
	}
	if _, err := ValidateBYOKEndpoint("http://169.254.169.254/latest/meta-data", DeployModeSelfHosted); !errors.Is(err, ErrSSRFBlocked) {
		t.Fatalf("自部署模式也应阻断云元数据地址，got=%v", err)
	}
}

func TestNewBYOKHTTPClientBlocksDNSRebindingInSaaS(t *testing.T) {
	// 域名看似公网，但 DNS 解析到内网 10.0.0.1 -> SaaS 客户端拨号前必须拦截！
	cli := NewBYOKHTTPClient(DeployModeSaaS, 3*time.Second, stubResolver{
		addrs: []netip.Addr{netip.MustParseAddr("10.0.0.1")},
	})
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, "https://evil-rebind.example.com/v1/models", nil)
	_, err := cli.Do(req)
	if !errors.Is(err, ErrSSRFBlocked) {
		t.Fatalf("SaaS DNS Rebinding 到内网 IP 必须触发 ErrSSRFBlocked，got=%v", err)
	}
}
