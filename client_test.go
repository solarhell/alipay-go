package alipay_test

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/solarhell/alipay-go"
)

// TestBusinessErrorParsed 标准业务错误被解析成字段齐全的 *Error。
func TestBusinessErrorParsed(t *testing.T) {
	t.Parallel()

	const body = `{"code":"ACQ.TRADE_NOT_EXIST","message":"交易不存在","links":"https://opendocs.alipay.com/x"}`
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		verifyRequest(t, r)
		signResponse(t, w, alipayKey(t), body)
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, body)
	})

	_, err := c.Query(t.Context(), queryRequest())
	e, ok := errors.AsType[*alipay.Error](err)
	if !ok {
		t.Fatalf("期望 *Error，得到 %T: %v", err, err)
	}
	want := alipay.Error{
		Code:       alipay.CodeACQTradeNotExist,
		Message:    "交易不存在",
		Links:      "https://opendocs.alipay.com/x",
		StatusCode: http.StatusNotFound,
		RequestID:  respTraceID,
	}
	if *e != want {
		t.Errorf("Error = %+v, 期望 %+v", *e, want)
	}
	if e.Indeterminate() || e.Retryable() {
		t.Error("交易不存在被误判为结果未知或可重试")
	}
}

// TestSystemErrorIsIndeterminate ACQ.SYSTEM_ERROR 是结果未知，且不能原样重试。
func TestSystemErrorIsIndeterminate(t *testing.T) {
	t.Parallel()

	const body = `{"code":"ACQ.SYSTEM_ERROR","message":"系统异常"}`
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		verifyRequest(t, r)
		signResponse(t, w, alipayKey(t), body)
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, body)
	})

	_, err := c.Precreate(t.Context(), precreateRequest())
	if !alipay.Indeterminate(err) {
		t.Errorf("ACQ.SYSTEM_ERROR 未被判为结果未知: %v", err)
	}
	if alipay.Retryable(err) {
		t.Error("结果未知的请求被判为可原样重试")
	}
}

// TestGatewayErrorKeepsRawBody 网关层的 4xx/5xx 本来就没有签名，也不是业务错误格式。
// 这类响应不该被报成"验签失败"，那会掩盖真正的原因。
func TestGatewayErrorKeepsRawBody(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		body        string
		wantMessage string
	}{
		{"保留原文", "<html>502 Bad Gateway</html>", "<html>502 Bad Gateway</html>"},
		{"空响应体", "", "HTTP 502，响应体为空"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				verifyRequest(t, r)
				w.WriteHeader(http.StatusBadGateway)
				_, _ = io.WriteString(w, tt.body)
			})

			_, err := c.Query(t.Context(), queryRequest())
			if errors.Is(err, alipay.ErrSignature) {
				t.Fatalf("网关错误被误报成验签失败: %v", err)
			}
			e, ok := errors.AsType[*alipay.Error](err)
			if !ok {
				t.Fatalf("期望 *Error，得到 %T: %v", err, err)
			}
			want := alipay.Error{
				Code:       alipay.Code(http.StatusText(http.StatusBadGateway)),
				Message:    tt.wantMessage,
				Links:      "",
				StatusCode: http.StatusBadGateway,
				RequestID:  "",
			}
			if *e != want {
				t.Errorf("Error = %+v, 期望 %+v", *e, want)
			}
			if !e.Indeterminate() {
				t.Error("5xx 未被判为结果未知")
			}
		})
	}
}

// TestTransportFailureIsIndeterminate 连接直接断掉，等价于请求发出后杳无音信——
// 不知道支付宝执行了没有。
func TestTransportFailureIsIndeterminate(t *testing.T) {
	t.Parallel()

	c := newTestClient(t, func(_ http.ResponseWriter, r *http.Request) {
		verifyRequest(t, r)
		panic(http.ErrAbortHandler)
	})

	_, err := c.Precreate(t.Context(), precreateRequest())
	if _, ok := errors.AsType[*alipay.TransportError](err); !ok {
		t.Fatalf("期望 *TransportError，得到 %T: %v", err, err)
	}
	if !alipay.Indeterminate(err) {
		t.Error("传输失败未被判为结果未知——下单超时当失败重发就是重复扣款")
	}
	if alipay.Retryable(err) {
		t.Error("传输失败被判为可原样重试")
	}
}

func TestNewRejectsBadConfig(t *testing.T) {
	t.Parallel()

	good := privPEM(t, appKey(t))
	goodPub := pubPEM(t, &alipayKey(t).PublicKey)

	tests := []struct {
		name              string
		appID, priv, pubK string
	}{
		{"appID 为空", "", good, goodPub},
		{"私钥无法解析", testAppID, "garbage", goodPub},
		{"公钥无法解析", testAppID, good, "garbage"},
		{"把私钥填进公钥字段", testAppID, good, good},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c, err := alipay.New(tt.appID, tt.priv, tt.pubK)
			if err == nil {
				t.Fatal("应当被拒绝，却创建成功了")
			}
			if c != nil {
				t.Error("出错时仍返回了 Client")
			}
		})
	}
}

// TestWithHTTPClientOverridesDefault 确认调用方能完全替换 [http.Client]。
//
// 网关地址指向一个解析不了的域名：只有请求真的走了传入的 client（它把所有请求
// 都送到内存里的假网关），调用才可能成功。
func TestWithHTTPClientOverridesDefault(t *testing.T) {
	t.Parallel()

	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		verifyRequest(t, r)
		writeSigned(t, w, `{}`)
	}))
	c, err := alipay.New(testAppID, privPEM(t, appKey(t)), pubPEM(t, &alipayKey(t).PublicKey),
		alipay.WithBaseURL("http://gateway.invalid/"), alipay.WithHTTPClient(srv.Client()))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, queryErr := c.Query(t.Context(), queryRequest()); queryErr != nil {
		t.Fatalf("WithHTTPClient 没有替换掉默认 client: %v", queryErr)
	}
}

// TestWithBaseURLTrimsTrailingSlash 网关地址末尾的斜杠不会让路径变成 //v3/...，
// 否则服务端看到的 target 与签名时用的不一致，必然验签失败。
func TestWithBaseURLTrimsTrailingSlash(t *testing.T) {
	t.Parallel()

	targets := make(chan string, 1)
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, ok := verifyRequest(t, r)
		if !ok {
			// 验签失败回 401，让调用方当场报错，而不是拿到成功响应后再去等一个不会来的结果。
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		targets <- got.target
		writeSigned(t, w, `{}`)
	}))
	hc := srv.Client()
	c, err := alipay.New(testAppID, privPEM(t, appKey(t)), pubPEM(t, &alipayKey(t).PublicKey),
		alipay.WithBaseURL(srv.URL+"/"), alipay.WithHTTPClient(hc))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, queryErr := c.Query(t.Context(), queryRequest()); queryErr != nil {
		t.Fatalf("Query: %v", queryErr)
	}
	if got := <-targets; !strings.HasPrefix(got, "/v3/") {
		t.Errorf("target = %q，期望以 /v3/ 开头", got)
	}
}
