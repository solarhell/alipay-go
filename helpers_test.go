package alipay_test

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/solarhell/alipay-go"
)

const (
	testAppID = "2021000000000000"

	// 假网关回响应时用的签名头取值。
	respTimestamp = "1735660800000"
	respNonce     = "6ba7b810-9dad-11d1-80b4-00c04fd430c8"
	respTraceID   = "0b8f1234"

	// signatureAlgorithm 是 v3 Authorization 头的固定前缀，按支付宝文档写死在测试里，
	// 而不是引用 SDK 的常量——测试要独立于实现去核对线上格式。
	signatureAlgorithm = "ALIPAY-SHA256withRSA"
)

// loadKey 读取 testdata 下的测试专用 RSA 私钥。
//
// 测试用三把互不相干的密钥：应用私钥、支付宝私钥，以及一把"别人的"密钥。
// 混用应用公钥与支付宝公钥是真实存在的配置错误，测试里就该分开，才能把它测出来。
// 密钥预先生成放在 testdata，省得每个用例现场生成 2048 位密钥。
func loadKey(t *testing.T, name string) *rsa.PrivateKey {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", name+"_private_key.pem"))
	if err != nil {
		t.Fatalf("读取测试密钥 %s: %v", name, err)
	}
	block, _ := pem.Decode(raw)
	if block == nil {
		t.Fatalf("测试密钥 %s 不是 PEM", name)
	}
	k, err := x509.ParsePKCS1PrivateKey(block.Bytes)
	if err != nil {
		t.Fatalf("解析测试密钥 %s: %v", name, err)
	}
	return k
}

// appKey 是应用私钥，SDK 用它给请求签名。
func appKey(t *testing.T) *rsa.PrivateKey {
	t.Helper()
	return loadKey(t, "app")
}

// alipayKey 是支付宝一侧的私钥，假网关用它给响应和异步通知签名。
func alipayKey(t *testing.T) *rsa.PrivateKey {
	t.Helper()
	return loadKey(t, "alipay")
}

// otherKey 是一把与本应用无关的密钥，用来模拟填错公钥或伪造签名。
func otherKey(t *testing.T) *rsa.PrivateKey {
	t.Helper()
	return loadKey(t, "other")
}

func pemEncode(t *testing.T, typ string, der []byte) string {
	t.Helper()
	return string(pem.EncodeToMemory(&pem.Block{Type: typ, Headers: nil, Bytes: der}))
}

func privPEM(t *testing.T, k *rsa.PrivateKey) string {
	t.Helper()
	return pemEncode(t, "RSA PRIVATE KEY", x509.MarshalPKCS1PrivateKey(k))
}

func pubPEM(t *testing.T, k *rsa.PublicKey) string {
	t.Helper()
	der, err := x509.MarshalPKIXPublicKey(k)
	if err != nil {
		t.Fatalf("编码公钥: %v", err)
	}
	return pemEncode(t, "PUBLIC KEY", der)
}

// signRSA 用 SHA256withRSA 给 content 签名并返回 base64。
func signRSA(t *testing.T, k *rsa.PrivateKey, content string) string {
	t.Helper()
	digest := sha256.Sum256([]byte(content))
	sig, err := rsa.SignPKCS1v15(rand.Reader, k, crypto.SHA256, digest[:])
	if err != nil {
		t.Fatalf("签名: %v", err)
	}
	return base64.StdEncoding.EncodeToString(sig)
}

// signResponse 按响应验签规则给报文体签名并写好签名头，模拟支付宝网关的行为。
func signResponse(t *testing.T, w http.ResponseWriter, k *rsa.PrivateKey, body string) {
	t.Helper()
	w.Header().Set("Alipay-Timestamp", respTimestamp)
	w.Header().Set("Alipay-Nonce", respNonce)
	w.Header().Set("Alipay-Signature", signRSA(t, k, respTimestamp+"\n"+respNonce+"\n"+body+"\n"))
	w.Header().Set("Alipay-Trace-Id", respTraceID)
}

// writeSigned 用支付宝私钥签名后回一个 200 响应。
func writeSigned(t *testing.T, w http.ResponseWriter, body string) {
	t.Helper()
	signResponse(t, w, alipayKey(t), body)
	_, _ = io.WriteString(w, body)
}

// signedRequest 是假网关验签通过后看到的请求。
type signedRequest struct {
	method     string
	target     string // path + 原样的 query
	body       []byte
	authString string
}

// verifyRequest 站在支付宝的位置验证请求签名：拿 Authorization 头里的认证串
// 按 v3 规则重建待签串，用应用公钥验证。
//
// 待签串在这里独立拼出来，而不是调用 SDK 的实现——多一个换行、少一个换行，
// 或者字段顺序变了，支付宝都会返回验签失败，这里要能当场发现。
//
// 它运行在服务端 goroutine 里，只能用 t.Errorf；验签失败时 ok 为 false。
func verifyRequest(t *testing.T, r *http.Request) (signedRequest, bool) {
	t.Helper()
	body, err := io.ReadAll(r.Body)
	if err != nil {
		t.Errorf("读取请求体: %v", err)
		return signedRequest{}, false
	}

	auth := r.Header.Get("Authorization")
	rest, ok := strings.CutPrefix(auth, signatureAlgorithm+" ")
	if !ok {
		t.Errorf("Authorization 前缀不对: %q", auth)
		return signedRequest{}, false
	}
	authString, sign, ok := strings.Cut(rest, ",sign=")
	if !ok {
		t.Errorf("Authorization 缺 sign 段: %q", auth)
		return signedRequest{}, false
	}

	// 服务端看到的 path+query 必须与签名时用的 target 一致。
	target := r.URL.Path
	if r.URL.RawQuery != "" {
		target += "?" + r.URL.RawQuery
	}

	// 每一段后面都跟一个换行，包括最后一段：报文体为空时留下的正是一个空行。
	content := authString + "\n" + r.Method + "\n" + target + "\n" + string(body) + "\n"
	if token := r.Header.Get("Alipay-App-Auth-Token"); token != "" {
		content += token + "\n"
	}

	raw, err := base64.StdEncoding.DecodeString(sign)
	if err != nil {
		t.Errorf("sign 不是 base64: %v", err)
		return signedRequest{}, false
	}
	digest := sha256.Sum256([]byte(content))
	if verifyErr := rsa.VerifyPKCS1v15(&appKey(t).PublicKey, crypto.SHA256, digest[:], raw); verifyErr != nil {
		t.Errorf("请求验签失败: %v\n待签串 %q", verifyErr, content)
		return signedRequest{}, false
	}
	return signedRequest{method: r.Method, target: target, body: body, authString: authString}, true
}

// newTestClient 起一个内存网络上的假网关，返回指向它的 Client。
func newTestClient(t *testing.T, h http.HandlerFunc, opts ...alipay.Option) *alipay.Client {
	t.Helper()
	srv := httptest.NewTestServer(t, h)
	hc := srv.Client() // URL 要在第一次调用 Client 之后才填上

	all := append([]alipay.Option{alipay.WithBaseURL(srv.URL), alipay.WithHTTPClient(hc)}, opts...)
	c, err := alipay.New(testAppID, privPEM(t, appKey(t)), pubPEM(t, &alipayKey(t).PublicKey), all...)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return c
}

// queryRequest 返回字段写全的交易查询请求，调用方按需改字段。
func queryRequest() *alipay.QueryRequest {
	return &alipay.QueryRequest{
		OrgPid:       nil,
		OutTradeNo:   new("T1"),
		QueryOptions: nil,
		TradeNo:      nil,
	}
}
