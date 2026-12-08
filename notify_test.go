package alipay_test

import (
	"crypto/rsa"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strings"
	"testing"

	"github.com/solarhell/alipay-go"
)

// signNotify 按 v1 规则给通知参数签名，模拟支付宝发出的异步通知。
func signNotify(t *testing.T, k *rsa.PrivateKey, values url.Values) url.Values {
	t.Helper()
	keys := make([]string, 0, len(values))
	for key, v := range values {
		if key == "sign" || key == "sign_type" || len(v) == 0 || v[0] == "" {
			continue
		}
		keys = append(keys, key)
	}
	sort.Strings(keys)

	var parts []string
	for _, key := range keys {
		parts = append(parts, key+"="+values.Get(key))
	}
	out := url.Values{}
	maps.Copy(out, values)
	out.Set("sign", signRSA(t, k, strings.Join(parts, "&")))
	out.Set("sign_type", "RSA2")
	return out
}

func notifyClient(t *testing.T) *alipay.Client {
	t.Helper()
	c, err := alipay.New(testAppID, privPEM(t, appKey(t)), pubPEM(t, &alipayKey(t).PublicKey))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return c
}

func validNotify(t *testing.T) url.Values {
	t.Helper()
	return signNotify(t, alipayKey(t), url.Values{
		"app_id":       {testAppID},
		"out_trade_no": {"T20260828001"},
		"trade_no":     {"2026082822001400000000000001"},
		"trade_status": {"TRADE_SUCCESS"},
		"total_amount": {"0.01"},
		// 中文和特殊字符要能原样参与验签——subject 里出现中文是常态。
		"subject":     {"测试商品 & 附加信息=1"},
		"gmt_payment": {"2026-08-28 10:00:00"},
		"empty_field": {""},
	})
}

func TestVerifyNotificationAccepted(t *testing.T) {
	t.Parallel()

	n, err := notifyClient(t).VerifyNotification(validNotify(t))
	if err != nil {
		t.Fatalf("合法通知被拒: %v", err)
	}
	if got := n.OutTradeNo(); got != "T20260828001" {
		t.Errorf("OutTradeNo = %q", got)
	}
	if got := n.TradeNo(); got != "2026082822001400000000000001" {
		t.Errorf("TradeNo = %q", got)
	}
	if got := n.TotalAmount(); got != "0.01" {
		t.Errorf("TotalAmount = %q", got)
	}
	if n.TradeStatus() != alipay.TradeStatusSuccess {
		t.Errorf("TradeStatus = %q", n.TradeStatus())
	}
	if !n.Paid() {
		t.Error("TRADE_SUCCESS 未被判为已支付")
	}
	if got := n.Get("subject"); got != "测试商品 & 附加信息=1" {
		t.Errorf("含中文与特殊字符的字段读取有误: %q", got)
	}
	if got := n.Values().Get("gmt_payment"); got != "2026-08-28 10:00:00" {
		t.Errorf("Values() 未带出全部参数: gmt_payment = %q", got)
	}
}

func TestVerifyNotificationRejected(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		values func(t *testing.T) url.Values
		// wantSignature 为真时错误必须归为 ErrSignature，否则错误信息须包含 wantMsg。
		wantSignature bool
		wantMsg       string
	}{
		{
			// 篡改金额是这条链路上最直接的攻击：把 0.01 改成 9999 骗发货。
			name: "篡改金额",
			values: func(t *testing.T) url.Values {
				t.Helper()
				v := validNotify(t)
				v.Set("total_amount", "9999.00")
				return v
			},
			wantSignature: true,
			wantMsg:       "",
		},
		{
			name: "篡改交易状态",
			values: func(t *testing.T) url.Values {
				t.Helper()
				v := signNotify(t, alipayKey(t), url.Values{
					"app_id":       {testAppID},
					"out_trade_no": {"T1"},
					"trade_status": {"WAIT_BUYER_PAY"},
				})
				v.Set("trade_status", "TRADE_SUCCESS")
				return v
			},
			wantSignature: true,
			wantMsg:       "",
		},
		{
			name: "追加参数",
			values: func(t *testing.T) url.Values {
				t.Helper()
				v := validNotify(t)
				v.Set("extra_field", "injected")
				return v
			},
			wantSignature: true,
			wantMsg:       "",
		},
		{
			name: "缺 sign",
			values: func(t *testing.T) url.Values {
				t.Helper()
				v := validNotify(t)
				v.Del("sign")
				return v
			},
			wantSignature: true,
			wantMsg:       "",
		},
		{
			name: "sign 不是 base64",
			values: func(t *testing.T) url.Values {
				t.Helper()
				v := validNotify(t)
				v.Set("sign", "!!!not-base64!!!")
				return v
			},
			wantSignature: true,
			wantMsg:       "",
		},
		{
			name: "换一把公钥",
			values: func(t *testing.T) url.Values {
				t.Helper()
				return signNotify(t, otherKey(t), url.Values{
					"app_id":       {testAppID},
					"trade_status": {"TRADE_SUCCESS"},
				})
			},
			wantSignature: true,
			wantMsg:       "",
		},
		{
			// 攻击者用自己的沙箱应用给你的 notify_url 发通知——签名是真的，
			// 但这笔交易与你无关。
			name: "别人的应用发来的通知",
			values: func(t *testing.T) url.Values {
				t.Helper()
				return signNotify(t, alipayKey(t), url.Values{
					"app_id":       {"2099999999999999"},
					"out_trade_no": {"T1"},
					"trade_status": {"TRADE_SUCCESS"},
					"total_amount": {"0.01"},
				})
			},
			wantSignature: false,
			wantMsg:       "app_id",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			n, err := notifyClient(t).VerifyNotification(tt.values(t))
			if err == nil {
				t.Fatalf("应当被拒，却放行了: %v", n.Values())
			}
			if tt.wantSignature && !errors.Is(err, alipay.ErrSignature) {
				t.Errorf("期望 ErrSignature，得到 %v", err)
			}
			if !strings.Contains(err.Error(), tt.wantMsg) {
				t.Errorf("错误信息未包含 %q: %v", tt.wantMsg, err)
			}
		})
	}
}

func TestParseNotificationFromRequest(t *testing.T) {
	t.Parallel()

	c := notifyClient(t)
	body := validNotify(t).Encode()

	req := httptest.NewRequest(http.MethodPost, "/notify", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	n, err := c.ParseNotification(req)
	if err != nil {
		t.Fatalf("ParseNotification: %v", err)
	}
	// 表单里的值经过 URL 编码传输，解码后必须与签名时一致。
	if got := n.Get("subject"); got != "测试商品 & 附加信息=1" {
		t.Errorf("表单往返后字段有变: %q", got)
	}
	if !n.Paid() {
		t.Error("Paid() = false")
	}
}

func TestTradeStatusPaid(t *testing.T) {
	t.Parallel()

	// 只有这两个状态算收到钱，其余一律不算——TRADE_CLOSED 尤其危险，它可能是
	// 付完又全额退了。
	for status, want := range map[alipay.TradeStatus]bool{
		alipay.TradeStatusSuccess:      true,
		alipay.TradeStatusFinished:     true,
		alipay.TradeStatusWaitBuyerPay: false,
		alipay.TradeStatusClosed:       false,
		"":                             false,
		"UNKNOWN_STATUS":               false,
	} {
		if got := status.Paid(); got != want {
			t.Errorf("TradeStatus(%q).Paid() = %v, 期望 %v", status, got, want)
		}
	}

	t.Run("状态缺失时不算已支付", func(t *testing.T) {
		t.Parallel()

		if alipay.Paid(nil) {
			t.Error("Paid(nil) = true，查不到状态却当成已支付")
		}
		s := "TRADE_SUCCESS"
		if !alipay.Paid(&s) {
			t.Error("Paid(TRADE_SUCCESS) = false")
		}
	})
}
