package v1

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/alifcapital/fx-sdk/go/forexv1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// captureCore accepts every order and keeps the last request.
type captureCore struct {
	forexv1.OrderServiceClient
	req   *forexv1.SubmitOrderRequest
	calls int
}

func (s *captureCore) SubmitOrder(_ context.Context, req *forexv1.SubmitOrderRequest, _ ...grpc.CallOption) (*forexv1.SubmitOrderResponse, error) {
	s.calls++
	s.req = req
	return &forexv1.SubmitOrderResponse{Status: new(int32(Pending)), OrderId: new(int64(42))}, nil
}

func orderRow(t *testing.T, c *Client, o *CreateOrderResult) (st OrderStatus, cause string, orderId int64) {
	t.Helper()
	var s int16
	if err := c.db.QueryRow(t.Context(),
		`SELECT status, COALESCE(cause, ''), COALESCE(order_id, 0) FROM client_orders WHERE ref_id = $1 AND order_day = $2`,
		o.RefId, o.OrderDay).Scan(&s, &cause, &orderId); err != nil {
		t.Fatal(err)
	}
	return OrderStatus(s), cause, orderId
}

// CreateOrder sends nothing; SendOrder, on a client that knows only the key,
// sends exactly the order that was created, once.
func TestCreateThenSendOrder(t *testing.T) {
	pool := testPool(t)
	limit := submitParams("1000.50")
	limit.MinTradeQuantity = "100"
	market := submitParams("200")
	market.OrderType = MarketOrder
	treasury := submitParams("300")
	treasury.Segment, treasury.CounterpartySegment = Treasury, Treasury

	for name, tc := range map[string]struct {
		params *SubmitOrderParams
		want   *forexv1.SubmitOrderRequest
	}{
		"limit": {limit, &forexv1.SubmitOrderRequest{
			Segment: new(int32(Retail)), Quantity: new("1000.5"), LimitRate: new("10.95"), MinTradeQuantity: new("100"),
			OrderType: new(int32(LimitOrder)), CounterpartySegment: new(int32(0))}},
		"market": {market, &forexv1.SubmitOrderRequest{
			Segment: new(int32(Retail)), Quantity: new("200"),
			OrderType: new(int32(MarketOrder)), CounterpartySegment: new(int32(0))}},
		"treasury": {treasury, &forexv1.SubmitOrderRequest{
			Segment: new(int32(Treasury)), Quantity: new("300"), LimitRate: new("10.95"),
			OrderType: new(int32(LimitOrder)), CounterpartySegment: new(int32(Treasury))}},
	} {
		t.Run(name, func(t *testing.T) {
			core := &captureCore{}
			created, err := (&Client{db: pool, order: core}).CreateOrder(t.Context(), tc.params)
			if err != nil {
				t.Fatal(err)
			}
			if created.RefId == 0 || created.OrderDay == "" || core.calls != 0 {
				t.Fatalf("created = %+v, calls = %d, want a key and nothing sent", created, core.calls)
			}

			c := &Client{db: pool, order: core}
			res, err := c.SendOrder(t.Context(), created.RefId, created.OrderDay)
			if err != nil {
				t.Fatal(err)
			}
			if res.RefId != created.RefId || res.OrderId != 42 || res.Status != Pending {
				t.Errorf("result = %+v", res)
			}
			tc.want.Side, tc.want.PartnerId = new(int32(Buy)), new(reconPartner)
			tc.want.ClientId, tc.want.ClientInn = new("c1"), new("123456789")
			tc.want.CurrencyPair = new("USD/TJS")
			tc.want.RefId, tc.want.OrderDay = &created.RefId, &created.OrderDay
			if !proto.Equal(core.req, tc.want) {
				t.Errorf("sent %v\nwant %v", core.req, tc.want)
			}
			if st, _, id := orderRow(t, c, created); st != Pending || id != 42 {
				t.Errorf("row = %v order_id %d, want Pending 42", st, id)
			}

			// Accepted: not sent again.
			if _, err := c.SendOrder(t.Context(), created.RefId, created.OrderDay); !errors.Is(err, ErrOrderNotSendable) {
				t.Errorf("second send: err = %v, want ErrOrderNotSendable", err)
			}
			if core.calls != 1 {
				t.Errorf("calls = %d, want 1", core.calls)
			}
		})
	}
}

// An order closed before it was sent never reaches the Core and is never
// released by ReconcileOrders.
func TestCloseUnsentOrder(t *testing.T) {
	pool := testPool(t)
	core := &captureCore{}
	c := &Client{db: pool, order: core}
	created, err := c.CreateOrder(t.Context(), submitParams("100"))
	if err != nil {
		t.Fatal(err)
	}
	res, err := c.CloseOrder(t.Context(), created.RefId, created.OrderDay, "недостаточно средств")
	if err != nil || !res.Success || res.Status != Rejected || res.RemainingQuantity != "100.000000" || res.RefId != created.RefId {
		t.Fatalf("close = %+v, %v", res, err)
	}
	// Again: closed already, nothing more to release.
	res, err = c.CloseOrder(t.Context(), created.RefId, created.OrderDay, "x")
	if err != nil || res.Success || res.Status != Rejected || res.Cause != "недостаточно средств" {
		t.Errorf("second close = %+v, %v", res, err)
	}
	if st, cause, _ := orderRow(t, c, created); st != Rejected || cause != "недостаточно средств" {
		t.Errorf("row = %v %q, want Rejected with the cause", st, cause)
	}
	if _, err := c.SendOrder(t.Context(), created.RefId, created.OrderDay); !errors.Is(err, ErrOrderNotSendable) {
		t.Errorf("send: err = %v, want ErrOrderNotSendable", err)
	}
	if _, err := pool.Exec(t.Context(), `UPDATE client_orders SET submitted_at = NOW() - INTERVAL '26 hours'`); err != nil {
		t.Fatal(err)
	}
	rec, err := c.ReconcileOrders(t.Context(), &ReconcileOrdersParams{PartnerId: reconPartner}, nil,
		func(ev *OrderEvent) { t.Errorf("released %+v", ev) })
	if err != nil || rec.Checked != 0 {
		t.Errorf("reconcile = %+v, %v, want the order ignored", rec, err)
	}
	if core.calls != 0 {
		t.Errorf("calls = %d, want 0", core.calls)
	}
}

func TestSendOrderErrors(t *testing.T) {
	pool := testPool(t)
	core := &submitCore{err: status.Error(codes.Unauthenticated, "bad key")}
	c := &Client{db: pool, order: core}

	if _, err := c.SendOrder(t.Context(), 1, "today"); !errors.Is(err, ErrInvalidDay) {
		t.Errorf("bad day: err = %v", err)
	}
	if _, err := c.CloseOrder(t.Context(), 1, "", "x"); !errors.Is(err, ErrInvalidDay) {
		t.Errorf("close bad day: err = %v", err)
	}
	if _, err := c.CloseOrder(t.Context(), 999, Today(), "x"); !errors.Is(err, ErrOrderNotSendable) {
		t.Errorf("close missing: err = %v", err)
	}
	if _, err := c.SendOrder(t.Context(), 999, Today()); !errors.Is(err, ErrOrderNotSendable) || core.calls != 0 {
		t.Errorf("missing: err = %v, calls = %d", err, core.calls)
	}

	created, err := c.CreateOrder(t.Context(), submitParams("100"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.SendOrder(t.Context(), created.RefId, created.OrderDay); !errors.Is(err, ErrOrderNotAccepted) {
		t.Errorf("refused: err = %v", err)
	}
	if st, _, _ := orderRow(t, c, created); st != Rejected {
		t.Errorf("refused row = %v, want Rejected", st)
	}

	core.err = status.Error(codes.Unavailable, "down")
	created, err = c.CreateOrder(t.Context(), submitParams("200"))
	if err != nil {
		t.Fatal(err)
	}
	res, err := c.SendOrder(t.Context(), created.RefId, created.OrderDay)
	if !errors.Is(err, ErrOrderOutcomeUnknown) || res == nil || res.RefId != created.RefId {
		t.Errorf("unknown: res = %+v, err = %v", res, err)
	}
	if st, _, _ := orderRow(t, c, created); st != Pending {
		t.Errorf("unknown row = %v, want Pending", st)
	}
}

// lossyCore is a Core that may lose the answer to SubmitOrder, and that would
// reject a second request for an order it already holds.
type lossyCore struct {
	forexv1.OrderServiceClient
	lose      bool  // the answer to SubmitOrder does not arrive
	orderId   int64 // what GetOrderStatuses knows; 0 = not found
	submits   atomic.Int32
	lookups   int
	cancelled []*forexv1.CancelOrderRequest
	refuse    bool // CancelOrder: the order is final already
}

func (s *lossyCore) SubmitOrder(context.Context, *forexv1.SubmitOrderRequest, ...grpc.CallOption) (*forexv1.SubmitOrderResponse, error) {
	if s.submits.Add(1) > 1 {
		return &forexv1.SubmitOrderResponse{Status: new(int32(Rejected)), Cause: new("курс вне допустимого коридора")}, nil
	}
	if s.lose {
		return nil, status.Error(codes.DeadlineExceeded, "answer lost")
	}
	return &forexv1.SubmitOrderResponse{Status: new(int32(Pending)), OrderId: new(int64(42))}, nil
}

func (s *lossyCore) GetOrderStatuses(_ context.Context, req *forexv1.GetOrderStatusesRequest, _ ...grpc.CallOption) (*forexv1.GetOrderStatusesResponse, error) {
	s.lookups++
	k := req.GetKeys()[0]
	return &forexv1.GetOrderStatusesResponse{Orders: []*forexv1.OrderStatusInfo{{
		OrderDay: k.OrderDay, RefId: k.RefId, Found: new(s.orderId != 0), OrderId: &s.orderId,
	}}}, nil
}

func (s *lossyCore) CancelOrder(_ context.Context, req *forexv1.CancelOrderRequest, _ ...grpc.CallOption) (*forexv1.CancelOrderResponse, error) {
	s.cancelled = append(s.cancelled, req)
	if s.refuse {
		return &forexv1.CancelOrderResponse{OrderStatus: new(int32(Filled)), Cause: new("ордер нельзя отменить в текущем статусе")}, nil
	}
	return &forexv1.CancelOrderResponse{Success: new(true), RemainingQuantity: new("40"),
		OrderStatus: new(int32(CancelledPartially)), RefId: new(int64(1))}, nil
}

// Whatever became of the first SendOrder, there is no second request: the Core
// could reject it, and that would close a live order here.
func TestSendOrderOnce(t *testing.T) {
	pool := testPool(t)
	core := &lossyCore{lose: true}
	c := &Client{db: pool, order: core}
	o, err := c.CreateOrder(t.Context(), submitParams("100"))
	if err != nil {
		t.Fatal(err)
	}
	var unknown, notSendable atomic.Int32
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			switch _, err := c.SendOrder(t.Context(), o.RefId, o.OrderDay); {
			case errors.Is(err, ErrOrderOutcomeUnknown):
				unknown.Add(1)
			case errors.Is(err, ErrOrderNotSendable):
				notSendable.Add(1)
			}
		})
	}
	wg.Wait()
	if core.submits.Load() != 1 || unknown.Load() != 1 || notSendable.Load() != 19 {
		t.Errorf("requests = %d, unknown = %d, not sendable = %d, want 1, 1, 19", core.submits.Load(), unknown.Load(), notSendable.Load())
	}
	if st, _, _ := orderRow(t, c, o); st != Pending {
		t.Errorf("row = %v, want Pending", st)
	}
}

// SubmitOrder sends in the same call, so its row is never taken for unsent.
func TestSubmitOrderIsMarkedSent(t *testing.T) {
	core := &lossyCore{lose: true}
	c := &Client{db: testPool(t), order: core}
	res, err := c.SubmitOrder(t.Context(), submitParams("100"))
	if !errors.Is(err, ErrOrderOutcomeUnknown) {
		t.Fatal(err)
	}
	if _, err := c.SendOrder(t.Context(), res.RefId, res.OrderDay); !errors.Is(err, ErrOrderNotSendable) {
		t.Errorf("send: err = %v, want ErrOrderNotSendable", err)
	}
	if _, err := c.CloseOrder(t.Context(), res.RefId, res.OrderDay, "x"); !errors.Is(err, ErrOrderOutcomeUnknown) {
		t.Errorf("close: err = %v, want ErrOrderOutcomeUnknown", err)
	}
}

func TestCloseSentOrder(t *testing.T) {
	for name, tc := range map[string]struct {
		core    *lossyCore
		lookups int
		cancels int
		wantErr error
		success bool
		row     OrderStatus
		orderId int64
	}{
		"order_id known":             {&lossyCore{}, 0, 1, nil, true, CancelledPartially, 42},
		"answer lost, Core has it":   {&lossyCore{lose: true, orderId: 77}, 1, 1, nil, true, CancelledPartially, 77},
		"answer lost, Core has none": {&lossyCore{lose: true}, 1, 0, ErrOrderOutcomeUnknown, false, Pending, 0},
		"final in the Core":          {&lossyCore{refuse: true}, 0, 1, nil, false, Pending, 42},
	} {
		t.Run(name, func(t *testing.T) {
			c := &Client{db: testPool(t), order: tc.core}
			o, err := c.CreateOrder(t.Context(), submitParams("100"))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := c.SendOrder(t.Context(), o.RefId, o.OrderDay); err != nil && !tc.core.lose {
				t.Fatal(err)
			}
			res, err := c.CloseOrder(t.Context(), o.RefId, o.OrderDay, "передумал")
			if !errors.Is(err, tc.wantErr) || (err == nil) != (tc.wantErr == nil) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
			if err == nil && (res.Success != tc.success || res.RefId != o.RefId) {
				t.Errorf("result = %+v, want success %v", res, tc.success)
			}
			if tc.success && res.RemainingQuantity != "40" {
				t.Errorf("release = %q, want the Core's remaining", res.RemainingQuantity)
			}
			if tc.core.lookups != tc.lookups || len(tc.core.cancelled) != tc.cancels {
				t.Errorf("lookups = %d, cancels = %d, want %d, %d", tc.core.lookups, len(tc.core.cancelled), tc.lookups, tc.cancels)
			}
			for _, r := range tc.core.cancelled {
				if r.GetOrderId() != tc.orderId || r.GetClientId() != "c1" || r.GetPartnerId() != reconPartner || r.GetOrderDay() != o.OrderDay {
					t.Errorf("cancel request = %v", r)
				}
			}
			if st, _, id := orderRow(t, c, o); st != tc.row || id != tc.orderId {
				t.Errorf("row = %v order_id %d, want %v %d", st, id, tc.row, tc.orderId)
			}
		})
	}
}
