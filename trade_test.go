package alipay_test

import (
	"context"
	json "encoding/json/v2"
	"maps"
	"net/http"
	"testing"

	"github.com/solarhell/alipay-go"
)

// 下面几个辅助函数返回字段写全的请求，用例只改自己关心的字段。

func precreateRequest() *alipay.PrecreateRequest {
	return &alipay.PrecreateRequest{
		AlipayStoreId:        nil,
		BkagentReqInfo:       nil,
		Body:                 nil,
		BusinessParams:       nil,
		BuyerLogonId:         nil,
		CodeType:             nil,
		DisablePayChannels:   nil,
		DiscountableAmount:   nil,
		EnablePayChannels:    nil,
		ExtUserInfo:          nil,
		ExtendParams:         nil,
		GoodsDetail:          nil,
		MerchantOrderNo:      nil,
		NotifyUrl:            nil,
		OperatorId:           nil,
		OutTradeNo:           new("T1"),
		PassbackParams:       nil,
		PaymentType:          nil,
		ProductCode:          nil,
		QrCodeTimeoutExpress: nil,
		QueryOptions:         nil,
		RoyaltyInfo:          nil,
		SellerId:             nil,
		SettleInfo:           nil,
		StoreId:              nil,
		SubMerchant:          nil,
		Subject:              new("测试"),
		TerminalId:           nil,
		TimeExpire:           nil,
		TimeoutExpress:       nil,
		TotalAmount:          new("0.01"),
		UndiscountableAmount: nil,
	}
}

func refundRequest() *alipay.RefundRequest {
	return &alipay.RefundRequest{
		GoodsDetail:              nil,
		OperatorId:               nil,
		OrgPid:                   nil,
		OutRequestNo:             new("R1"),
		OutTradeNo:               new("T1"),
		QueryOptions:             nil,
		RefundAdvanceAccount:     nil,
		RefundAdvanceAccountType: nil,
		RefundAmount:             new("0.01"),
		RefundCurrency:           nil,
		RefundGoodsDetail:        nil,
		RefundReason:             nil,
		RefundRoyaltyParameters:  nil,
		RefundTransOut:           nil,
		RefundTransOutType:       nil,
		RelatedSettleConfirmNo:   nil,
		StoreId:                  nil,
		TerminalId:               nil,
		TradeNo:                  nil,
	}
}

func refundQueryRequest() *alipay.RefundQueryRequest {
	return &alipay.RefundQueryRequest{
		OrgPid:       nil,
		OutRequestNo: new("R1"),
		OutTradeNo:   new("T1"),
		QueryOptions: nil,
		TradeNo:      nil,
	}
}

func closeRequest() *alipay.CloseRequest {
	return &alipay.CloseRequest{
		ExtendParams: nil,
		NotifyUrl:    nil,
		OperatorId:   nil,
		OutTradeNo:   new("T1"),
		TradeNo:      nil,
	}
}

func billRequest() *alipay.BillDownloadURLRequest {
	return &alipay.BillDownloadURLRequest{
		BillType: new("trade"),
		BillDate: new("2026-08-01"),
		Smid:     nil,
	}
}

// TestEndpoints 钉住每个方法实际打到的 HTTP 方法、路径与请求参数。
//
// 路径或方法写错，编译器不会有任何意见，支付宝只会回一个 404 或验签失败，
// 而这些都要等到联调时才暴露。
func TestEndpoints(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		call       func(context.Context, *alipay.Client) error
		wantMethod string
		wantTarget string
		wantBody   map[string]string // nil 表示请求不带报文体
	}{
		{
			name: "Precreate",
			call: func(ctx context.Context, c *alipay.Client) error {
				_, err := c.Precreate(ctx, precreateRequest())
				return err
			},
			wantMethod: http.MethodPost,
			wantTarget: "/v3/alipay/trade/precreate",
			wantBody:   map[string]string{"out_trade_no": "T1", "total_amount": "0.01", "subject": "测试"},
		},
		{
			name: "Query",
			call: func(ctx context.Context, c *alipay.Client) error {
				_, err := c.Query(ctx, queryRequest())
				return err
			},
			wantMethod: http.MethodPost,
			wantTarget: "/v3/alipay/trade/query",
			wantBody:   map[string]string{"out_trade_no": "T1"},
		},
		{
			name: "Refund",
			call: func(ctx context.Context, c *alipay.Client) error {
				_, err := c.Refund(ctx, refundRequest())
				return err
			},
			wantMethod: http.MethodPost,
			wantTarget: "/v3/alipay/trade/refund",
			wantBody:   map[string]string{"out_trade_no": "T1", "refund_amount": "0.01", "out_request_no": "R1"},
		},
		{
			name: "RefundQuery",
			call: func(ctx context.Context, c *alipay.Client) error {
				_, err := c.RefundQuery(ctx, refundQueryRequest())
				return err
			},
			wantMethod: http.MethodPost,
			wantTarget: "/v3/alipay/trade/fastpay/refund/query",
			wantBody:   map[string]string{"out_trade_no": "T1", "out_request_no": "R1"},
		},
		{
			name: "Close",
			call: func(ctx context.Context, c *alipay.Client) error {
				_, err := c.Close(ctx, closeRequest())
				return err
			},
			wantMethod: http.MethodPost,
			wantTarget: "/v3/alipay/trade/close",
			wantBody:   map[string]string{"out_trade_no": "T1"},
		},
		{
			// 账单接口是唯一走 GET 的，参数在 query 上，签名内容也因此不同。
			name: "BillDownloadURL",
			call: func(ctx context.Context, c *alipay.Client) error {
				_, err := c.BillDownloadURL(ctx, billRequest())
				return err
			},
			wantMethod: http.MethodGet,
			wantTarget: "/v3/alipay/data/dataservice/bill/downloadurl/query?bill_date=2026-08-01&bill_type=trade",
			wantBody:   nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			reqs := make(chan signedRequest, 1)
			c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				got, ok := verifyRequest(t, r)
				if !ok {
					// 验签失败回 401，让调用方当场报错，而不是拿到成功响应后再去等一个不会来的结果。
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				reqs <- got
				writeSigned(t, w, `{}`)
			})

			if err := tt.call(t.Context(), c); err != nil {
				t.Fatalf("调用失败: %v", err)
			}
			got := <-reqs
			if got.method != tt.wantMethod {
				t.Errorf("HTTP 方法 = %s, 期望 %s", got.method, tt.wantMethod)
			}
			if got.target != tt.wantTarget {
				t.Errorf("路径 = %s, 期望 %s", got.target, tt.wantTarget)
			}
			assertJSONBody(t, got.body, tt.wantBody)
		})
	}
}

// assertJSONBody 断言请求体是只含 want 这些字段的 JSON 对象；want 为 nil 时断言没有报文体。
func assertJSONBody(t *testing.T, body []byte, want map[string]string) {
	t.Helper()
	if want == nil {
		if len(body) != 0 {
			t.Errorf("不该带报文体，得到 %s", body)
		}
		return
	}
	var got map[string]string
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatalf("请求体不是预期的 JSON 对象: %v (%s)", err, body)
	}
	if !maps.Equal(got, want) {
		t.Errorf("请求体 = %v, 期望 %v", got, want)
	}
}

// TestBillDownloadURLOmitsEmptyParams 确认可选参数缺失时不会拼出空的 query 项，
// 因为 query 会逐字节进入签名内容，多一个 smid= 就会验签失败。
func TestBillDownloadURLOmitsEmptyParams(t *testing.T) {
	t.Parallel()

	targets := make(chan string, 1)
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		got, ok := verifyRequest(t, r)
		if !ok {
			// 验签失败回 401，让调用方当场报错，而不是拿到成功响应后再去等一个不会来的结果。
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		targets <- got.target
		writeSigned(t, w, `{}`)
	})

	req := billRequest()
	req.BillDate = nil
	if _, err := c.BillDownloadURL(t.Context(), req); err != nil {
		t.Fatalf("调用失败: %v", err)
	}
	if got, want := <-targets, "/v3/alipay/data/dataservice/bill/downloadurl/query?bill_type=trade"; got != want {
		t.Errorf("target = %q, 期望 %q", got, want)
	}
}

// TestResponseDecoded 确认验签通过的响应被解到返回值里。
func TestResponseDecoded(t *testing.T) {
	t.Parallel()

	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		verifyRequest(t, r)
		writeSigned(t, w, `{"trade_no":"2026","trade_status":"TRADE_SUCCESS","total_amount":"0.01"}`)
	})

	resp, err := c.Query(t.Context(), queryRequest())
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	if resp.TradeNo == nil || *resp.TradeNo != "2026" {
		t.Errorf("TradeNo = %v", resp.TradeNo)
	}
	if !alipay.Paid(resp.TradeStatus) {
		t.Errorf("TradeStatus = %v，未被判为已支付", resp.TradeStatus)
	}
	if resp.TotalAmount == nil || *resp.TotalAmount != "0.01" {
		t.Errorf("TotalAmount = %v", resp.TotalAmount)
	}
}
