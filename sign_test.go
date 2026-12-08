package alipay_test

import (
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"regexp"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/solarhell/alipay-go"
)

// uuidV4 是 nonce 必须满足的形状：支付宝要求 nonce 一次性，SDK 用随机 UUID v4。
const uuidV4 = `[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}`

// synctestEpochMillis 是 synctest 气泡里的起始时刻（2000-01-01 00:00:00 UTC）的毫秒时间戳，
// 气泡内发出的第一个请求的 timestamp 就是它。
const synctestEpochMillis = "946684800000"

// TestRequestSignatureVerifiable 站在支付宝的位置验证我们发出的请求签名。
//
// verifyRequest 按 v3 规则独立拼出待签串再用应用公钥验证，因此这里同时钉住了
// 待签串的确切字节：POST 带报文体、GET 无报文体时留下的空行，以及服务商模式下
// 多出的 app_auth_token 一段。
func TestRequestSignatureVerifiable(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		opts  []alipay.Option
		call  func(t *testing.T, c *alipay.Client) error
		token string
	}{
		{
			name: "POST 带报文体",
			opts: nil,
			call: func(t *testing.T, c *alipay.Client) error {
				t.Helper()
				_, err := c.Query(t.Context(), queryRequest())
				return err
			},
			token: "",
		},
		{
			name: "GET 无报文体",
			opts: nil,
			call: func(t *testing.T, c *alipay.Client) error {
				t.Helper()
				_, err := c.BillDownloadURL(t.Context(), billRequest())
				return err
			},
			token: "",
		},
		{
			name: "服务商模式多一段 app_auth_token",
			opts: []alipay.Option{alipay.WithAppAuthToken("202108BB")},
			call: func(t *testing.T, c *alipay.Client) error {
				t.Helper()
				_, err := c.Refund(t.Context(), refundRequest())
				return err
			},
			token: "202108BB",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			tokens := make(chan string, 1)
			c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				tokens <- r.Header.Get("Alipay-App-Auth-Token")
				verifyRequest(t, r)
				writeSigned(t, w, `{}`)
			}, tt.opts...)

			if err := tt.call(t, c); err != nil {
				t.Fatalf("调用失败: %v", err)
			}
			if got := <-tokens; got != tt.token {
				t.Errorf("Alipay-App-Auth-Token 头 = %q, 期望 %q", got, tt.token)
			}
		})
	}
}

// TestAuthString 钉住 Authorization 头里认证串的格式。
//
// 服务端靠这段认证串重建待签内容，字段顺序和写法都不能变。在 synctest 气泡里
// 跑，时间是确定的，timestamp 可以精确断言。
func TestAuthString(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		opts []alipay.Option
		want *regexp.Regexp
	}{
		{
			name: "公钥模式不带 app_cert_sn",
			opts: nil,
			want: regexp.MustCompile(`^app_id=` + testAppID + `,nonce=` + uuidV4 + `,timestamp=` + synctestEpochMillis + `$`),
		},
		{
			name: "证书模式带 app_cert_sn",
			opts: []alipay.Option{alipay.WithAppCertSN("d0d0f2e7d0")},
			want: regexp.MustCompile(`^app_id=` + testAppID + `,app_cert_sn=d0d0f2e7d0,nonce=` + uuidV4 +
				`,timestamp=` + synctestEpochMillis + `$`),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				auths := make(chan string, 1)
				c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
					got, ok := verifyRequest(t, r)
					if !ok {
						// 验签失败回 401，让调用方当场报错，而不是拿到成功响应后再去等一个不会来的结果。
						w.WriteHeader(http.StatusUnauthorized)
						return
					}
					auths <- got.authString
					writeSigned(t, w, `{}`)
				}, tt.opts...)

				if _, err := c.Query(t.Context(), queryRequest()); err != nil {
					t.Fatalf("Query: %v", err)
				}
				if got := <-auths; !tt.want.MatchString(got) {
					t.Errorf("认证串 = %q，不符合 %s", got, tt.want)
				}
			})
		})
	}
}

// TestNonceUniquePerRequest 每个请求的 nonce 都是新的 UUID v4，复用即重放。
func TestNonceUniquePerRequest(t *testing.T) {
	t.Parallel()

	nonceRe := regexp.MustCompile(`,nonce=(` + uuidV4 + `),`)
	var (
		mu   sync.Mutex
		seen = map[string]bool{}
	)
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		got, ok := verifyRequest(t, r)
		if !ok {
			// 验签失败回 401，让调用方当场报错，而不是拿到成功响应后再去等一个不会来的结果。
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		m := nonceRe.FindStringSubmatch(got.authString)
		mu.Lock()
		switch {
		case m == nil:
			t.Errorf("nonce 不是合法的 UUID v4: %q", got.authString)
		case seen[m[1]]:
			t.Errorf("nonce 重复: %q", m[1])
		default:
			seen[m[1]] = true
		}
		mu.Unlock()
		writeSigned(t, w, `{}`)
	})

	const n = 64
	for range n {
		if _, err := c.Query(t.Context(), queryRequest()); err != nil {
			t.Fatalf("Query: %v", err)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seen) != n {
		t.Errorf("收到 %d 个不同的 nonce，期望 %d", len(seen), n)
	}
}

// TestResponseSignatureAccepted 签名正确的响应通过验签。
func TestResponseSignatureAccepted(t *testing.T) {
	t.Parallel()

	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		verifyRequest(t, r)
		writeSigned(t, w, `{"trade_status":"TRADE_SUCCESS","total_amount":"0.01"}`)
	})
	if _, err := c.Query(t.Context(), queryRequest()); err != nil {
		t.Fatalf("合法签名被拒: %v", err)
	}
}

// TestResponseSignatureRejected 列出响应验签必须拒绝的每一种情形。
//
// 每一项都必须被拒，且都归为 ErrSignature——放行任何一项，就等于采信了一份
// 来历不明的报文，金额和交易状态都可能是伪造的。
func TestResponseSignatureRejected(t *testing.T) {
	t.Parallel()

	const (
		signedBody = `{"trade_status":"TRADE_SUCCESS","total_amount":"0.01"}`
		// 按小额签名，却发出大额报文——中间人改金额正是这个形状。
		tamperedBody = `{"trade_status":"TRADE_SUCCESS","total_amount":"9999.00"}`
	)

	tests := []struct {
		name string
		// respond 写出一个 200 响应；默认头已按 signedBody 用支付宝私钥签好。
		respond func(t *testing.T, w http.ResponseWriter)
	}{
		{"报文体被篡改", func(t *testing.T, w http.ResponseWriter) {
			t.Helper()
			signResponse(t, w, alipayKey(t), signedBody)
			_, _ = io.WriteString(w, tamperedBody)
		}},
		{"时间戳被篡改", func(t *testing.T, w http.ResponseWriter) {
			t.Helper()
			signResponse(t, w, alipayKey(t), signedBody)
			w.Header().Set("Alipay-Timestamp", "1735660800001")
			_, _ = io.WriteString(w, signedBody)
		}},
		{"nonce 被篡改", func(t *testing.T, w http.ResponseWriter) {
			t.Helper()
			signResponse(t, w, alipayKey(t), signedBody)
			w.Header().Set("Alipay-Nonce", "00000000-0000-4000-8000-000000000000")
			_, _ = io.WriteString(w, signedBody)
		}},
		{"签名被篡改", func(t *testing.T, w http.ResponseWriter) {
			t.Helper()
			signResponse(t, w, alipayKey(t), signedBody)
			raw, _ := base64.StdEncoding.DecodeString(w.Header().Get("Alipay-Signature"))
			raw[0] ^= 0xff
			w.Header().Set("Alipay-Signature", base64.StdEncoding.EncodeToString(raw))
			_, _ = io.WriteString(w, signedBody)
		}},
		{"缺时间戳头", func(t *testing.T, w http.ResponseWriter) {
			t.Helper()
			signResponse(t, w, alipayKey(t), signedBody)
			w.Header().Del("Alipay-Timestamp")
			_, _ = io.WriteString(w, signedBody)
		}},
		{"缺 nonce 头", func(t *testing.T, w http.ResponseWriter) {
			t.Helper()
			signResponse(t, w, alipayKey(t), signedBody)
			w.Header().Del("Alipay-Nonce")
			_, _ = io.WriteString(w, signedBody)
		}},
		{"成功响应缺签名头", func(t *testing.T, w http.ResponseWriter) {
			t.Helper()
			signResponse(t, w, alipayKey(t), signedBody)
			w.Header().Del("Alipay-Signature")
			_, _ = io.WriteString(w, signedBody)
		}},
		{"签名不是 base64", func(t *testing.T, w http.ResponseWriter) {
			t.Helper()
			signResponse(t, w, alipayKey(t), signedBody)
			w.Header().Set("Alipay-Signature", "!!!not-base64!!!")
			_, _ = io.WriteString(w, signedBody)
		}},
		{"用错支付宝公钥", func(t *testing.T, w http.ResponseWriter) {
			// 服务端用另一把密钥签名，等价于把「应用公钥」误填成「支付宝公钥」。
			t.Helper()
			signResponse(t, w, otherKey(t), signedBody)
			_, _ = io.WriteString(w, signedBody)
		}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				verifyRequest(t, r)
				tt.respond(t, w)
			})
			resp, err := c.Query(t.Context(), queryRequest())
			if !errors.Is(err, alipay.ErrSignature) {
				t.Fatalf("期望 ErrSignature，得到 %v", err)
			}
			if resp != nil {
				t.Errorf("验签失败仍返回了响应: %+v", resp)
			}
		})
	}
}
