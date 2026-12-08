package alipay_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/solarhell/alipay-go"
)

// 重试相关的用例都在 synctest 气泡里跑：退避用的是假时钟，几秒的等待瞬间走完，
// 而每次请求到达的时刻又是确定的，可以精确断言退避区间。

// retryServer 前 failTimes 次按 failStatus/failBody 回错误，之后回签名成功。
// 记录每次收到的 Authorization 头与到达时刻，供断言"每次都重签"和退避间隔。
type retryServer struct {
	failTimes  int
	failStatus int
	failBody   string

	mu    sync.Mutex
	auths []string
	times []time.Time
}

func newRetryServer(failTimes, failStatus int, failBody string) *retryServer {
	return &retryServer{
		failTimes:  failTimes,
		failStatus: failStatus,
		failBody:   failBody,
		mu:         sync.Mutex{},
		auths:      nil,
		times:      nil,
	}
}

func (rs *retryServer) handler(t *testing.T) http.HandlerFunc {
	t.Helper()
	return func(w http.ResponseWriter, r *http.Request) {
		verifyRequest(t, r)
		rs.mu.Lock()
		rs.auths = append(rs.auths, r.Header.Get("Authorization"))
		rs.times = append(rs.times, time.Now())
		n := len(rs.auths)
		rs.mu.Unlock()
		if n <= rs.failTimes {
			w.WriteHeader(rs.failStatus)
			_, _ = io.WriteString(w, rs.failBody)
			return
		}
		writeSigned(t, w, `{}`)
	}
}

func (rs *retryServer) count() int {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	return len(rs.auths)
}

func (rs *retryServer) authorizations() []string {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	return append([]string(nil), rs.auths...)
}

func (rs *retryServer) arrivals() []time.Time {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	return append([]time.Time(nil), rs.times...)
}

const (
	appCallLimitedBody = `{"code":"app-call-limited","message":"调用次数超限"}`
	systemErrorBody    = `{"code":"ACQ.SYSTEM_ERROR","message":"系统异常"}`
)

// TestRetryOnRateLimitThenSucceed 限流两次后成功：共 3 次请求，且每次 Authorization 不同。
//
// 每次重签是这里最容易踩的坑：nonce 一次性，复用等于重放。
func TestRetryOnRateLimitThenSucceed(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		rs := newRetryServer(2, http.StatusBadRequest, appCallLimitedBody)
		c := newTestClient(t, rs.handler(t))

		if _, err := c.Query(t.Context(), queryRequest()); err != nil {
			t.Fatalf("两次限流后应成功，得到 %v", err)
		}
		if got := rs.count(); got != 3 {
			t.Fatalf("请求次数 = %d，期望 3（1 次 + 2 次重试）", got)
		}
		seen := map[string]bool{}
		for _, a := range rs.authorizations() {
			if seen[a] {
				t.Fatal("有两次请求复用了同一个 Authorization 头——nonce 被重放")
			}
			seen[a] = true
		}
	})
}

// TestRetryGivesUpAfterDefaultMax 一直限流：默认重试 2 次，共 3 次请求后把限流错误原样交回。
func TestRetryGivesUpAfterDefaultMax(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		rs := newRetryServer(100, http.StatusTooManyRequests, `{"code":"method-call-limited","message":"x"}`)
		c := newTestClient(t, rs.handler(t))

		_, err := c.Query(t.Context(), queryRequest())
		if !alipay.IsCode(err, alipay.CodeMethodCallLimited) {
			t.Fatalf("期望 method-call-limited，得到 %v", err)
		}
		if got := rs.count(); got != 3 {
			t.Fatalf("请求次数 = %d，期望 3", got)
		}
	})
}

// TestNoRetryOnIndeterminate 结果未知绝不重试：系统异常可能已经执行了。
func TestNoRetryOnIndeterminate(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		rs := newRetryServer(100, http.StatusInternalServerError, systemErrorBody)
		c := newTestClient(t, rs.handler(t))

		_, err := c.Precreate(t.Context(), precreateRequest())
		if !alipay.Indeterminate(err) {
			t.Fatalf("期望结果未知，得到 %v", err)
		}
		if got := rs.count(); got != 1 {
			t.Fatalf("结果未知却重试了：请求次数 = %d", got)
		}
	})
}

// TestNoRetryOnTransportError 传输错误绝不重试：连接断开那一刻请求可能已到达。
func TestNoRetryOnTransportError(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var (
			mu   sync.Mutex
			hits int
		)
		c := newTestClient(t, func(_ http.ResponseWriter, r *http.Request) {
			verifyRequest(t, r)
			mu.Lock()
			hits++
			mu.Unlock()
			panic(http.ErrAbortHandler)
		})

		_, err := c.Precreate(t.Context(), precreateRequest())
		if _, ok := errors.AsType[*alipay.TransportError](err); !ok {
			t.Fatalf("期望 TransportError，得到 %T: %v", err, err)
		}
		mu.Lock()
		defer mu.Unlock()
		if hits != 1 {
			t.Fatalf("传输错误却重试了：请求次数 = %d", hits)
		}
	})
}

// TestRetryRespectsContext 退避期间 ctx 取消要立刻返回，不再发下一次。
func TestRetryRespectsContext(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		rs := newRetryServer(100, http.StatusBadRequest, appCallLimitedBody)
		c := newTestClient(t, rs.handler(t))

		// 首次退避至少 200ms，50ms 的超时一定落在退避期间。
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()
		start := time.Now()
		_, err := c.Query(ctx, queryRequest())
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("期望 ctx 超时错误，得到 %v", err)
		}
		if elapsed := time.Since(start); elapsed != 50*time.Millisecond {
			t.Errorf("ctx 超时后 %v 才返回，期望恰好 50ms", elapsed)
		}
		if got := rs.count(); got != 1 {
			t.Fatalf("ctx 取消后仍发出了请求：%d 次", got)
		}
	})
}

// TestWithMaxRetries 重试次数可配置并有上限：0 关闭，传 100 按 10 计，传负数按 0。
//
// 没人会故意配几十次重试，正因如此 SDK 不该允许——限流下每次退避封顶 2s，
// 几十次就是把一次明确的拒绝硬拖成一分钟的挂起。
func TestWithMaxRetries(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		n        int
		wantHits int
	}{
		{"0 关闭重试", 0, 1},
		{"负数按 0", -5, 1},
		{"正常值", 3, 4},
		{"超过上限按 10", 100, 11},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				rs := newRetryServer(1000, http.StatusBadRequest, appCallLimitedBody)
				c := newTestClient(t, rs.handler(t), alipay.WithMaxRetries(tt.n))

				if _, err := c.Query(t.Context(), queryRequest()); !alipay.IsCode(err, alipay.CodeAppCallLimited) {
					t.Fatalf("期望 app-call-limited，得到 %v", err)
				}
				if got := rs.count(); got != tt.wantHits {
					t.Fatalf("WithMaxRetries(%d) 请求次数 = %d，期望 %d", tt.n, got, tt.wantHits)
				}
			})
		})
	}
}

// TestRetryBackoffBounds 退避从 200ms 起逐次翻倍、加至多 50% 抖动、封顶 2s。
//
// 用最大重试次数把封顶段也走到：第 5 次起退避不再增长，也不会因移位溢出而 panic。
func TestRetryBackoffBounds(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		rs := newRetryServer(1000, http.StatusBadRequest, appCallLimitedBody)
		c := newTestClient(t, rs.handler(t), alipay.WithMaxRetries(10))

		if _, err := c.Query(t.Context(), queryRequest()); !alipay.IsCode(err, alipay.CodeAppCallLimited) {
			t.Fatalf("期望 app-call-limited，得到 %v", err)
		}
		times := rs.arrivals()
		if len(times) != 11 {
			t.Fatalf("请求次数 = %d，期望 11", len(times))
		}
		for i := 1; i < len(times); i++ {
			base := min(200*time.Millisecond<<min(i-1, 4), 2*time.Second)
			if gap := times[i].Sub(times[i-1]); gap < base || gap > base+base/2 {
				t.Errorf("第 %d 次重试前等待 %v，期望在 [%v, %v]", i, gap, base, base+base/2)
			}
		}
	})
}
