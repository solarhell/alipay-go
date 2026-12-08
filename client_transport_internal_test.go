package alipay

import (
	"net/http"
	"testing"
)

// 本文件是白盒测试，留在 alipay 包内：默认 http.Client 的连接池参数（每主机空闲
// 连接数、HTTP/2、各项超时）没有任何公开入口可以观察，经假网关发请求也看不出
// 连接池大小，只能直接检查 defaultHTTPClient 的产物。

// TestDefaultHTTPClientTunedForSingleHost 钉住默认连接池不是 Go 的默认值。
//
// Go 默认 MaxIdleConnsPerHost=2 对"只跟一台网关说话"的支付 SDK 是个坑：并发超过 2
// 就在重建 TLS 连接。这里防止有人把默认 client 改回 &http.Client{Timeout: ...}。
func TestDefaultHTTPClientTunedForSingleHost(t *testing.T) {
	t.Parallel()

	c := defaultHTTPClient()
	tr, ok := c.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("默认 Transport 类型 = %T，期望 *http.Transport", c.Transport)
	}
	if tr.MaxIdleConnsPerHost < 50 {
		t.Errorf("MaxIdleConnsPerHost = %d，仍是接近 Go 默认值 2 的水平", tr.MaxIdleConnsPerHost)
	}
	if tr.MaxIdleConns < tr.MaxIdleConnsPerHost {
		t.Errorf("MaxIdleConns(%d) < MaxIdleConnsPerHost(%d)，后者会被前者截断", tr.MaxIdleConns, tr.MaxIdleConnsPerHost)
	}
	if !tr.ForceAttemptHTTP2 {
		t.Error("自定义 Transport 未显式开启 HTTP/2，会静默降级到 HTTP/1.1")
	}
	if tr.TLSHandshakeTimeout == 0 || tr.IdleConnTimeout == 0 {
		t.Error("TLS 握手超时或空闲连接超时未设置")
	}
	if tr.DialContext == nil {
		t.Error("未设置拨号超时")
	}
	if tr.Proxy == nil {
		t.Error("默认 Transport 不再读取代理环境变量")
	}
	if c.Timeout != defaultTimeout {
		t.Errorf("Client.Timeout = %v，期望 %v", c.Timeout, defaultTimeout)
	}
}
