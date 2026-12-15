//go:build unit

package provider

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/payment"
	"github.com/smartwalle/alipay/v3"
	"github.com/stretchr/testify/require"
	stripe "github.com/stripe/stripe-go/v85"
)

type identityStripeBackend struct {
	stripeRefundBackend
	pages []string
	calls int
	err   error
}

func (b *identityStripeBackend) CallRaw(method, path, key string, _ []byte, params *stripe.Params, v stripe.LastResponseSetter) error {
	return b.Call(method, path, key, params, v)
}

func (b *identityStripeBackend) Call(_ string, _ string, _ string, _ stripe.ParamsContainer, v stripe.LastResponseSetter) error {
	if b.err != nil {
		return b.err
	}
	if b.calls >= len(b.pages) {
		return errors.New("unexpected extra request")
	}
	page := b.pages[b.calls]
	b.calls++
	return json.Unmarshal([]byte(page), v)
}
func stripeIdentityFixture(id, no string) map[string]any {
	return map[string]any{"id": id, "payment_intent": "pi_target", "currency": "usd", "amount": 2000, "status": "succeeded", "metadata": map[string]string{"sub2_refund_no": no}}
}
func stripeIdentityPage(more bool, items ...map[string]any) string {
	raw, _ := json.Marshal(map[string]any{"object": "list", "has_more": more, "data": items})
	return string(raw)
}
func TestStripeRefundIdentityPaginatedAndNeverLatest(t *testing.T) {
	b := &identityStripeBackend{pages: []string{stripeIdentityPage(true, stripeIdentityFixture("re_old", "old")), stripeIdentityPage(false, stripeIdentityFixture("re_target", "attempt-7"))}}
	p := &Stripe{config: map[string]string{"currency": "USD"}, initialized: true, sc: stripe.NewClient("test", stripe.WithBackends(&stripe.Backends{API: b}))}
	resp, err := p.QueryRefund(context.Background(), payment.RefundQueryRequest{TradeNo: "pi_target", RefundNo: "attempt-7", Amount: "20.00"})
	require.NoError(t, err)
	require.Equal(t, "re_target", resp.RefundID)
	require.Equal(t, "attempt-7", resp.RefundNo)
	require.Equal(t, 2, b.calls)
}
func TestStripeRefundIdentityAmbiguousMissingAndMismatch(t *testing.T) {
	for _, tc := range []struct {
		name, page string
		want       error
	}{
		{"absent", stripeIdentityPage(false, stripeIdentityFixture("re_old", "other")), payment.ErrRefundNotFound},
		{"legacy", stripeIdentityPage(false, stripeIdentityFixture("re_old", "")), payment.ErrRefundQueryInconclusive},
		{"duplicate", stripeIdentityPage(false, stripeIdentityFixture("re_1", "attempt"), stripeIdentityFixture("re_2", "attempt")), payment.ErrRefundIdentityMismatch},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := &identityStripeBackend{pages: []string{tc.page}}
			p := &Stripe{config: map[string]string{"currency": "USD"}, initialized: true, sc: stripe.NewClient("test", stripe.WithBackends(&stripe.Backends{API: b}))}
			_, err := p.QueryRefund(context.Background(), payment.RefundQueryRequest{TradeNo: "pi_target", RefundNo: "attempt", Amount: "20.00"})
			require.ErrorIs(t, err, tc.want)
		})
	}
	p := &Stripe{config: map[string]string{"currency": "USD"}}
	r := &stripe.Refund{ID: "re_target", Amount: 2000, Currency: "usd", PaymentIntent: &stripe.PaymentIntent{ID: "pi_target"}, Metadata: map[string]string{"sub2_refund_no": "attempt"}}
	req := payment.RefundQueryRequest{RefundID: "re_target", TradeNo: "pi_target", RefundNo: "attempt", Amount: "20"}
	require.NoError(t, p.checkRefundIdentity(r, req))
	for _, mutate := range []func(*payment.RefundQueryRequest){func(x *payment.RefundQueryRequest) { x.TradeNo = "wrong" }, func(x *payment.RefundQueryRequest) { x.RefundNo = "wrong" }, func(x *payment.RefundQueryRequest) { x.Amount = "21" }, func(x *payment.RefundQueryRequest) { x.RefundID = "wrong" }} {
		copy := req
		mutate(&copy)
		require.ErrorIs(t, p.checkRefundIdentity(r, copy), payment.ErrRefundIdentityMismatch)
	}
}
func TestStripeRefundCreateStoresAttemptMetadata(t *testing.T) {
	b := &stripeRefundBackend{}
	p := &Stripe{config: map[string]string{"currency": "USD"}, initialized: true, sc: stripe.NewClient("test", stripe.WithBackends(&stripe.Backends{API: b}))}
	_, err := p.Refund(context.Background(), payment.RefundRequest{TradeNo: "pi_target", OrderID: "o", Amount: "20", RefundNo: "attempt"})
	require.NoError(t, err)
	require.Equal(t, "attempt", b.params[0].Metadata["sub2_refund_no"])
	require.Equal(t, "attempt", *b.params[0].IdempotencyKey)
}

func TestAlipayRefundIdentityUsesAttemptNumber(t *testing.T) {
	old := alipayTradeFastPayRefundQuery
	t.Cleanup(func() { alipayTradeFastPayRefundQuery = old })
	reply := &alipay.TradeFastPayRefundQueryRsp{Error: alipay.Error{Code: alipay.CodeSuccess}, OutRequestNo: "sub2-rfa-7", RefundAmount: "20.00", RefundStatus: alipayRefundStatusSucc}
	calls := 0
	alipayTradeFastPayRefundQuery = func(_ context.Context, _ *alipay.Client, q alipay.TradeFastPayRefundQuery) (*alipay.TradeFastPayRefundQueryRsp, error) {
		calls++
		require.Equal(t, "sub2-rfa-7", q.OutRequestNo)
		return reply, nil
	}
	p := &Alipay{client: &alipay.Client{}}
	req := payment.RefundQueryRequest{OrderID: "order-1", RefundNo: "sub2-rfa-7", Amount: "20"}
	resp, err := p.QueryRefund(context.Background(), req)
	require.NoError(t, err)
	require.Equal(t, req.RefundNo, resp.RefundNo)
	reply.OutRequestNo = "old-attempt"
	_, err = p.QueryRefund(context.Background(), req)
	require.ErrorIs(t, err, payment.ErrRefundIdentityMismatch)
	req.RefundID = "wrong"
	_, err = p.QueryRefund(context.Background(), req)
	require.ErrorIs(t, err, payment.ErrRefundIdentityMismatch)
	require.Equal(t, 2, calls)
}

func TestAirwallexRefundIdentityLookupWithoutProviderID(t *testing.T) {
	for _, mismatch := range []bool{false, true} {
		t.Run(map[bool]string{false: "match", true: "wrong_amount"}[mismatch], func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.URL.Path == "/authentication/login" {
					_, _ = w.Write([]byte(`{"token":"test","expires_at":"2099-01-01T00:00:00Z"}`))
					return
				}
				require.Equal(t, "/pa/refunds", r.URL.Path)
				require.Equal(t, "pi", r.URL.Query().Get("payment_intent_id"))
				amount := 20
				if mismatch {
					amount = 21
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"has_more": false, "items": []map[string]any{{"id": "rf", "request_id": "attempt", "payment_intent_id": "pi", "amount": amount, "status": "SETTLED"}}})
			}))
			defer server.Close()
			p := &Airwallex{config: map[string]string{"apiBase": server.URL, "clientId": "client", "apiKey": "test"}, httpClient: server.Client()}
			resp, err := p.QueryRefund(context.Background(), payment.RefundQueryRequest{TradeNo: "pi", RefundNo: "attempt", Amount: "20"})
			if mismatch {
				require.ErrorIs(t, err, payment.ErrRefundIdentityMismatch)
			} else {
				require.NoError(t, err)
				require.Equal(t, "rf", resp.RefundID)
				require.Equal(t, "attempt", resp.RefundNo)
			}
		})
	}
}
