package v1

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/alifcapital/fx-sdk/go/forexv1"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// SubmitOrder creates the order locally and sends it to the Core in one call,
// so its ref_id is known only after the order has already been sent.
//
// Deprecated: use CreateOrder, reserve the funds under the returned RefId, then
// call SendOrder (or CloseOrder if the reservation was refused). SubmitOrder
// will be removed in a future version.
func (c *Client) SubmitOrder(ctx context.Context, p *SubmitOrderParams) (*SubmitOrderResult, error) {
	req, err := c.createOrder(ctx, p, true)
	if err != nil {
		return nil, err
	}
	return c.sendOrder(ctx, req)
}

// CreateOrder validates the order and stores it in client_orders as Pending.
// Nothing is sent to the Core. The returned RefId and OrderDay identify the
// order from here on: trades and order events carry the same RefId, so it is
// the id to reserve the client's funds under.
//
// Every created order must be followed by exactly one of:
//   - SendOrder, once the funds are reserved;
//   - CloseOrder, if they could not be.
//
// An order left with neither (the application crashed in between) is marked
// Failed by ReconcileOrders after its lifetime, and the order handler is called
// to release its funds. The handler must therefore look the reservation up by
// RefId and do nothing if there is none.
//
// On an error no order was created and there is nothing to send or discard.
func (c *Client) CreateOrder(ctx context.Context, p *SubmitOrderParams) (*CreateOrderResult, error) {
	req, err := c.createOrder(ctx, p, false)
	if err != nil {
		return nil, err
	}
	return &CreateOrderResult{RefId: req.GetRefId(), OrderDay: req.GetOrderDay()}, nil
}

// SendOrder sends an order stored by CreateOrder to the Core and records the
// answer in its row. The order is read back from client_orders, so it can be
// sent after a restart, knowing only its RefId and OrderDay. It must be sent on
// the day it was created: past midnight (UTC+05:00) the Core rejects it.
//
// An order is sent at most once. The row is marked (sent_at) before the request
// goes out, so a second call, a parallel one or one after a crash gets
// ErrOrderNotSendable.
//
// Release the reserved funds only when the error is ErrOrderNotAccepted, or
// when there is no error and Status is Rejected or Failed. On every other error
// keep them:
//   - ErrOrderOutcomeUnknown: the order may exist in the Core. The streams or
//     ReconcileOrders settle it; to give it up sooner, call CloseOrder.
//   - ErrOrderNotSendable: this call sent nothing, because the order was already
//     sent or closed, or does not exist. It says nothing about the funds; an
//     earlier call may have placed the order.
//   - any other error: the local database failed and this call sent nothing.
//     SendOrder can be called again.
func (c *Client) SendOrder(ctx context.Context, refId int64, orderDay string) (*SubmitOrderResult, error) {
	req, err := c.claimUnsentOrder(ctx, refId, orderDay)
	if err != nil {
		return nil, err
	}
	return c.sendOrder(ctx, req)
}

// CloseOrder closes an order whatever became of it, and reports in
// RemainingQuantity how much of the reserved funds to release:
//
//   - never sent: the row is marked Rejected with cause and the Core is not
//     called. The whole quantity is released. This is the call to make when the
//     client's funds could not be reserved.
//   - in the Core: the order is cancelled there, exactly as CancelOrder does it.
//     If its order_id is unknown because the answer to SendOrder was lost, the
//     Core is first asked for it by ref_id.
//   - already closed, here or in the Core: Success is false, Status and Cause
//     say why. Release nothing: whatever closed it reports the release itself.
//
// Release funds only when the error is nil and Success is true. On an error keep
// them:
//   - ErrOrderOutcomeUnknown: the order was sent, and the Core does not have it.
//     The request may still be on its way, so the row is left as it is. Call
//     CloseOrder again later, or leave the order to ReconcileOrders.
//   - ErrOrderNotSendable: there is no such order in client_orders.
//   - any other error: the call may be repeated.
func (c *Client) CloseOrder(ctx context.Context, refId int64, orderDay, cause string) (*CancelOrderResult, error) {
	if _, err := time.Parse(dayLayout, orderDay); err != nil {
		return nil, fmt.Errorf("%w: %q", ErrInvalidDay, orderDay)
	}

	// Never sent. The condition is the one SendOrder claims the row under, so
	// of the two only one can succeed.
	var remaining string
	err := c.db.QueryRow(ctx,
		`UPDATE client_orders SET status = $1, cause = $2, updated_at = NOW()
		  WHERE ref_id = $3 AND order_day = $4 AND `+unsentOrder+`
		 RETURNING remaining_quantity::text`,
		int16(Rejected), cause, refId, orderDay).Scan(&remaining)
	if err == nil {
		return &CancelOrderResult{Success: true, RemainingQuantity: remaining, Status: Rejected, Cause: cause, RefId: refId}, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("fx-sdk: close order: %w", err)
	}

	var (
		st       int16
		orderId  int64
		p        = CancelOrderParams{OrderDay: orderDay}
		oldCause string
	)
	err = c.db.QueryRow(ctx,
		`SELECT status, COALESCE(order_id, 0), partner_id, client_id, remaining_quantity::text, COALESCE(cause, '')
		   FROM client_orders WHERE ref_id = $1 AND order_day = $2`,
		refId, orderDay).Scan(&st, &orderId, &p.PartnerId, &p.ClientId, &remaining, &oldCause)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("%w: ref_id=%d order_day=%s", ErrOrderNotSendable, refId, orderDay)
	}
	if err != nil {
		return nil, fmt.Errorf("fx-sdk: read order to close: %w", err)
	}
	if status := OrderStatus(st); status != Pending && status != FilledPartially {
		return &CancelOrderResult{
			RemainingQuantity: remaining,
			Status:            status,
			Cause:             cmp.Or(oldCause, "ордер уже закрыт"),
			RefId:             refId,
		}, nil
	}

	if orderId == 0 {
		if orderId, err = c.findOrderId(ctx, p.PartnerId, refId, orderDay); err != nil {
			return nil, err
		}
	}
	p.OrderId = orderId
	res, err := c.CancelOrder(ctx, &p)
	if err != nil {
		return nil, err
	}
	res.RefId = refId // the Core leaves it out of a refusal
	return res, nil
}

// findOrderId asks the Core for the order_id of an order whose SendOrder answer
// was lost, and stores it.
func (c *Client) findOrderId(ctx context.Context, partnerId string, refId int64, orderDay string) (int64, error) {
	resp, err := c.order.GetOrderStatuses(ctx, &forexv1.GetOrderStatusesRequest{
		PartnerId: &partnerId,
		Keys:      []*forexv1.OrderKey{{OrderDay: &orderDay, RefId: &refId}},
	})
	if err != nil {
		return 0, fmt.Errorf("fx-sdk: look up order: %w", err)
	}
	for _, o := range resp.GetOrders() {
		if o.GetRefId() != refId || o.GetOrderDay() != orderDay || !o.GetFound() || o.GetOrderId() == 0 {
			continue
		}
		if _, err := c.db.Exec(ctx,
			`UPDATE client_orders SET order_id = $1, updated_at = NOW() WHERE ref_id = $2 AND order_day = $3`,
			o.GetOrderId(), refId, orderDay); err != nil {
			return 0, fmt.Errorf("fx-sdk: store order_id: %w", err)
		}
		return o.GetOrderId(), nil
	}
	return 0, fmt.Errorf("%w: the Core has no order ref_id=%d order_day=%s yet", ErrOrderOutcomeUnknown, refId, orderDay)
}

// unsentOrder is the condition on a client_orders row for an order that no call
// has ever tried to send. sent_at is what tells it from an order whose answer
// was lost: both are Pending without an order_id.
const unsentOrder = `status = 1 AND order_id IS NULL AND sent_at IS NULL`

// claimUnsentOrder marks an unsent order as sent and rebuilds the Core request
// from its row. It runs before the request: the Core validates an order before
// its duplicate check, so a second request for an order it already holds can come
// back Rejected (the rate band moved, the working day ended) and would close a
// live order here. One order is therefore sent once, whatever happens after.
func (c *Client) claimUnsentOrder(ctx context.Context, refId int64, orderDay string) (*forexv1.SubmitOrderRequest, error) {
	if _, err := time.Parse(dayLayout, orderDay); err != nil {
		return nil, fmt.Errorf("%w: %q", ErrInvalidDay, orderDay)
	}
	req := &forexv1.SubmitOrderRequest{RefId: &refId, OrderDay: &orderDay}
	err := c.db.QueryRow(ctx,
		`UPDATE client_orders SET sent_at = NOW(), updated_at = NOW()
		  WHERE ref_id = $1 AND order_day = $2 AND `+unsentOrder+`
		 RETURNING side, segment, client_id, client_inn, currency_pair, partner_id,
		           trim_scale(quantity)::text, trim_scale(limit_rate)::text,
		           trim_scale(min_trade_quantity)::text, order_type, counterparty_segment`,
		refId, orderDay,
	).Scan(&req.Side, &req.Segment, &req.ClientId, &req.ClientInn, &req.CurrencyPair, &req.PartnerId,
		&req.Quantity, &req.LimitRate, &req.MinTradeQuantity, &req.OrderType, &req.CounterpartySegment)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("%w: ref_id=%d order_day=%s", ErrOrderNotSendable, refId, orderDay)
	}
	if err != nil {
		return nil, fmt.Errorf("fx-sdk: claim order to send: %w", err)
	}
	return req, nil
}

// createOrder validates p, inserts it into client_orders and returns the Core
// request for the stored row. The DB assigns ref_id (BIGSERIAL) and order_day.
// sent marks the row as sent already, for a caller about to send it.
func (c *Client) createOrder(ctx context.Context, p *SubmitOrderParams, sent bool) (*forexv1.SubmitOrderRequest, error) {
	if p == nil || p.ClientId == "" {
		return nil, ErrClientIDRequired
	}

	if p.PartnerId == "" {
		return nil, ErrPartnerIDRequired
	}

	if p.Segment < Retail || p.Segment > Treasury {
		return nil, ErrInvalidSegment
	}

	// order_type defaults to limit when the caller leaves it unset, matching the
	// Core's own default for an absent field.
	orderType := p.OrderType
	if orderType == 0 {
		orderType = LimitOrder
	}
	if orderType != LimitOrder && orderType != MarketOrder {
		return nil, ErrInvalidOrderType
	}

	// A market order is priced by the book, so limit_rate carries no meaning and
	// is dropped rather than stored as a rate the order never honoured. A limit
	// order without a rate has nothing to execute against.
	limitRate := &p.LimitRate
	if orderType == MarketOrder {
		limitRate = nil
	} else if p.LimitRate == "" {
		return nil, ErrLimitRateRequired
	}

	// counterparty_segment is a restriction, not a segment: only "any" and
	// "treasury only" exist on the wire, and the latter is reserved for treasury
	// orders.
	switch p.CounterpartySegment {
	case AnyCounterparty, Treasury:
	default:
		return nil, ErrInvalidCounterpartySegment
	}
	if p.CounterpartySegment == Treasury && p.Segment != Treasury {
		return nil, ErrTreasuryCounterpartyOnly
	}

	// min_trade_quantity is optional: unset, the Core applies the currency
	// pair's minimum. An empty string is not a decimal, so it goes to the DB as
	// NULL. A market order is not rested in the book, so the field has no
	// meaning there and is dropped like limit_rate.
	var minTradeQuantity *string
	if p.MinTradeQuantity != "" && orderType != MarketOrder {
		minTradeQuantity = &p.MinTradeQuantity
	}

	// Precision is checked before anything is written or sent. The local columns
	// are NUMERIC(28,6) and the Core refuses a finer value outright, so without
	// this a seven-decimal quantity would be stored rounded, rejected remotely,
	// and then block its own correction: the duplicate probe below compares the
	// caller's raw string against the rounded row, so it misses the mistake and
	// matches the fix instead, answering ErrDuplicateOrder for one minute.
	if err := checkDecimal("quantity", p.Quantity); err != nil {
		return nil, err
	}
	if limitRate != nil {
		if err := checkDecimal("limit_rate", *limitRate); err != nil {
			return nil, err
		}
	}
	if minTradeQuantity != nil {
		if err := checkDecimal("min_trade_quantity", *minTradeQuantity); err != nil {
			return nil, err
		}
	}

	// 0. Check for duplicates in the last minute.
	// Scoped to today's partition so the hypertable only scans a single chunk.
	// it is like rate limiter
	//
	// "Today" is the UTC+05:00 calendar day, matching the order_day default, so
	// the chunk this scans is the one the insert below lands in even when the
	// session timezone would put the two on different sides of midnight.
	var exists bool
	err := c.db.QueryRow(ctx,
		`SELECT EXISTS (
			SELECT 1 FROM client_orders
			WHERE order_day = (NOW() `+atTZ+`)::date
			  AND submitted_at > NOW() - INTERVAL '1 minutes'
			  AND partner_id = $3
			  AND client_id = $4
			  AND side = $1
			  AND limit_rate IS NOT DISTINCT FROM $2
			  AND quantity = $5
			  AND currency_pair = $6
			  AND order_type = $7);`, p.Side, limitRate, p.PartnerId, p.ClientId, p.Quantity, p.CurrencyPair, orderType).Scan(&exists)
	if err != nil {
		return nil, fmt.Errorf("%w: не удалось проверить ордер на повтор: %w", ErrOrderNotAccepted, err)
	}
	if exists {
		return nil, ErrDuplicateOrder
	}

	// 1. Insert into client_orders; the DB assigns ref_id (BIGSERIAL) and
	// order_day (defaults to the UTC+05:00 calendar day). Read both back so
	// subsequent updates can target the composite PK, and so the order_day sent
	// to the Core is the one actually stored.
	var (
		refId    int64
		orderDay string
	)
	err = c.db.QueryRow(ctx,
		`INSERT INTO client_orders (side, segment, quantity, limit_rate, remaining_quantity,
		                            min_trade_quantity, currency_pair, partner_id,
		                            client_id, client_inn, account, fee, order_type, counterparty_segment, sent_at)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14, CASE WHEN $15::boolean THEN NOW() END)
		 RETURNING ref_id, to_char(order_day, 'YYYY-MM-DD');`,
		p.Side, p.Segment,
		p.Quantity, limitRate, p.Quantity, // remaining_quantity starts equal to quantity
		minTradeQuantity,
		p.CurrencyPair, p.PartnerId, p.ClientId, p.ClientINN,
		p.Account, p.Fee,
		orderType, p.CounterpartySegment, sent,
	).Scan(&refId, &orderDay)
	if err != nil {
		return nil, fmt.Errorf("%w: insert order: %w", ErrOrderNotAccepted, err)
	}

	// 2. Build the gRPC request. ref_id is the local BIGSERIAL, carried over the
	// wire as int64.
	return &forexv1.SubmitOrderRequest{
		Side:                new(int32(p.Side)),
		Segment:             new(int32(p.Segment)),
		ClientId:            &p.ClientId,
		ClientInn:           &p.ClientINN,
		CurrencyPair:        &p.CurrencyPair,
		Quantity:            &p.Quantity,
		LimitRate:           limitRate,
		RefId:               &refId,
		OrderDay:            &orderDay,
		MinTradeQuantity:    minTradeQuantity,
		PartnerId:           &p.PartnerId,
		OrderType:           new(int32(orderType)),
		CounterpartySegment: new(int32(p.CounterpartySegment)),
	}, nil
}

// sendOrder sends a stored order to the Core and reflects the answer into its
// row. The composite PK (ref_id, order_day) is used on every update so the
// TimescaleDB hypertable can prune to a single partition.
func (c *Client) sendOrder(ctx context.Context, req *forexv1.SubmitOrderRequest) (*SubmitOrderResult, error) {
	refId, orderDay := req.GetRefId(), req.GetOrderDay()

	resp, err := c.order.SubmitOrder(ctx, req)
	if err != nil {
		if refusedBeforeStored(err) {
			// The Core turned the request away before storing an order, so
			// none will ever exist. The local row is closed now, with the
			// reason; left Pending, ReconcileOrders would release it a second
			// time a day later.
			if _, uerr := c.db.Exec(context.WithoutCancel(ctx),
				`UPDATE client_orders SET status = $1, cause = $2, updated_at = NOW()
				  WHERE ref_id = $3 AND order_day = $4 AND status = $5`,
				int16(Rejected), err.Error(), refId, orderDay, int16(Pending)); uerr != nil {
				log.Println("fx-sdk: submit order: record refusal: ", uerr)
			}
			return nil, fmt.Errorf("%w: submit order: %w", ErrOrderNotAccepted, err)
		}
		// Sent, and no usable answer: the order may well exist. The row stays
		// Pending for the streams or ReconcileOrders to settle.
		return &SubmitOrderResult{RefId: refId, OrderDay: orderDay, Status: Unknown},
			fmt.Errorf("%w: submit order: %w", ErrOrderOutcomeUnknown, err)
	}

	// Reflect the Core's response into the local row.
	orderStatus := OrderStatus(resp.GetStatus())

	// The response says only whether the order was accepted. Every outcome of
	// matching — fills, a market order's cancelled remainder, expiry — reaches
	// this SDK over the trade and order event streams, and from there the local
	// row; a lost one is repaired by ReconcileOrders. So only a refusal is
	// written here. Even a Core that still reports a fill in the response is not
	// believed: writing that status here is what once left an order Filled
	// locally with its trade missing and nothing to look for it.
	result := &SubmitOrderResult{
		RefId:    refId,
		OrderId:  resp.GetOrderId(),
		OrderDay: orderDay,
		Status:   orderStatus,
	}

	// order_id is zero when the Core rejected the order before saving it, and
	// is stored as NULL then rather than as an id no Core order carries.
	var cmd pgconn.CommandTag
	switch orderStatus {
	case Unknown:
		return result, nil
	case Rejected, Failed:
		// Not accepted: nothing will ever arrive on the streams for it.
		cmd, err = c.db.Exec(ctx,
			`UPDATE client_orders SET status = $1, cause = $2, order_id = NULLIF($3::bigint, 0), updated_at = NOW()
			  WHERE ref_id = $4 AND order_day = $5`, orderStatus, resp.GetCause(), result.OrderId, refId, orderDay)
	default:
		// Accepted, now or by an earlier request (Duplicate). The row keeps
		// whatever status the streams have already given it; only the Core's
		// order_id is recorded. An older Core sends none with Duplicate.
		if result.OrderId == 0 {
			return result, nil
		}
		cmd, err = c.db.Exec(ctx,
			`UPDATE client_orders SET order_id = $1, updated_at = NOW()
			  WHERE ref_id = $2 AND order_day = $3`, result.OrderId, refId, orderDay)
	}
	if err != nil {
		log.Println("fx-sdk: submit order update: ", err)
	}
	if cmd.RowsAffected() != 1 {
		log.Println("fx-sdk: submit order: expected 1 row affected, got: ", cmd.RowsAffected())
	}

	result.Cause = resp.GetCause()
	return result, nil
}

// CancelOrder sends a cancellation request to the Core for an existing order.
func (c *Client) CancelOrder(ctx context.Context, p *CancelOrderParams) (*CancelOrderResult, error) {
	if p == nil || p.ClientId == "" {
		return nil, ErrClientIDRequired
	}
	if p.PartnerId == "" {
		return nil, ErrPartnerIDRequired
	}
	if p.OrderId == 0 {
		return nil, fmt.Errorf("fx-sdk: cancel order: order_id is required")
	}
	if p.OrderDay == "" {
		return nil, fmt.Errorf("fx-sdk: cancel order: order_day is required")
	}
	req := &forexv1.CancelOrderRequest{
		ClientId:  &p.ClientId,
		OrderId:   &p.OrderId,
		OrderDay:  &p.OrderDay,
		PartnerId: &p.PartnerId,
	}

	resp, err := c.order.CancelOrder(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("fx-sdk: cancel order: %w", err)
	}

	// Update the local order table using the ref_id returned by the Core —
	// that's the local client_orders.ref_id we sent on submit.
	orderStatus := OrderStatus(resp.GetOrderStatus())

	if resp.GetSuccess() && resp.GetRefId() != 0 {
		_, _ = c.db.Exec(ctx,
			`UPDATE client_orders SET status = $1, cause = $2, remaining_quantity = $3, updated_at = NOW()
			  WHERE order_day = $4 AND ref_id = $5`,
			orderStatus, resp.GetCause(), resp.GetRemainingQuantity(), p.OrderDay, resp.GetRefId())
	}

	return &CancelOrderResult{
		Success:           resp.GetSuccess(),
		RemainingQuantity: resp.GetRemainingQuantity(),
		Status:            orderStatus,
		Cause:             resp.GetCause(),
		RefId:             resp.GetRefId(),
	}, nil
}

// FilterClientOrders queries the Core for a client's orders matching the given
// filters. ClientID is mandatory. If OrderDayFrom or OrderDayTo is empty, the
// SDK defaults them to today and today+1 (YYYY-MM-DD) respectively.
func (c *Client) FilterClientOrders(ctx context.Context, p *FilterClientOrdersParams) (*FilterClientOrdersResult, error) {
	if p == nil || p.ClientId == "" {
		return nil, ErrClientIDRequired
	}

	if p.PartnerId == "" {
		return nil, ErrPartnerIDRequired
	}

	from := p.OrderDayFrom
	to := p.OrderDayTo
	if from == "" || to == "" {
		today := time.Now()
		if from == "" {
			from = today.Format("2006-01-02")
		}
		if to == "" {
			to = today.AddDate(0, 0, 1).Format("2006-01-02")
		}
	}

	req := &forexv1.FilterClientOrdersRequest{
		ClientId:     &p.ClientId,
		OrderDayFrom: &from,
		OrderDayTo:   &to,
		PartnerId:    &p.PartnerId,
	}
	if p.Side != 0 {
		req.Side = new(int32(p.Side))
	}
	if p.Status != 0 {
		req.Status = new(int32(p.Status))
	}
	if p.CurrencyPair != "" {
		req.CurrencyPair = &p.CurrencyPair
	}
	if p.Limit > 0 {
		req.Limit = &p.Limit
	}
	if p.Offset > 0 {
		req.Offset = &p.Offset
	}

	resp, err := c.order.FilterClientOrders(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("fx-sdk: filter client orders: %w", err)
	}

	out := &FilterClientOrdersResult{
		Orders: make([]Order, 0, len(resp.GetOrders())),
	}

	for _, o := range resp.GetOrders() {
		out.Orders = append(out.Orders, Order{
			OrderId:           o.GetOrderId(),
			Side:              Side(o.GetSide()),
			Segment:           Segment(o.GetSegment()),
			Status:            OrderStatus(o.GetStatus()),
			CurrencyPair:      o.GetCurrencyPair(),
			Quantity:          o.GetQuantity(),
			LimitRate:         o.GetLimitRate(),
			RefId:             o.GetRefId(),
			MinTradeQuantity:  o.GetMinTradeQuantity(),
			RemainingQuantity: o.GetRemainingQuantity(),
			CreatedAt:         o.GetCreatedAt(),
			OrderDay:          o.GetOrderDay(),
			ExpiresAt:         o.GetExpiresAt(),

			OrderType:           OrderType(o.GetOrderType()),
			CounterpartySegment: Segment(o.GetCounterpartySegment()),
		})
	}
	return out, nil
}

// SubscribeOrderEvents subscribes to order status events from the Core.
// When an event is received, it updates the local DB and calls the provided handler.
//
// The stream is reopened on every error except the ones a reconnect cannot fix
// (see isStreamRetryable), backing off between attempts.
// Unlike unary calls, a subscription is long-lived and reconnects indefinitely:
// the method returns only when ctx is cancelled or the error is not retryable.
// (maxRetries bounds per-call unary retries, not the lifetime of a stream.)
func (c *Client) SubscribeOrderEvents(ctx context.Context, partnerId string, handler OrderEventHandler) error {
	attempt := 0
	for {
		err := c.runOrderEventStream(ctx, partnerId, handler, &attempt)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !isStreamRetryable(err) {
			return fmt.Errorf("fx-sdk: subscribe order events: %w", err)
		}
		delay := backoff(attempt, c.baseDelay, c.maxDelay)
		attempt++
		log.Printf("fx-sdk: order event stream disconnected, reconnecting in %s (attempt %d): %v", delay, attempt, err)
		t := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		case <-t.C:
		}
	}
}

// runOrderEventStream opens a single SubscribeOrderEvents stream and pumps
// events until the stream returns an error. Once the server accepts the stream
// the caller's attempt counter is reset, so a connection that re-establishes
// successfully starts its next backoff from the base delay.
func (c *Client) runOrderEventStream(ctx context.Context, partnerId string, handler OrderEventHandler, attempt *int) error {
	stream, err := c.order.SubscribeOrderEvents(ctx, &forexv1.SubscribeOrderEventsRequest{
		PartnerId: &partnerId,
	})
	if err != nil {
		return err
	}
	// SubscribeOrderEvents opens the stream lazily; Header() blocks until the
	// server actually accepts it. Reset the reconnect counter only once the
	// connection is established, so backoff keeps growing if the open fails.
	if _, err := stream.Header(); err != nil {
		return err
	}
	*attempt = 0
	for {
		resp, err := stream.Recv()
		if err != nil {
			return err
		}

		event := &OrderEvent{
			RefId:             resp.GetRefId(),
			OrderDay:          resp.GetOrderDay(),
			EventType:         OrderStatus(resp.GetEventType()),
			EventTimestamp:    resp.GetEventTimestamp(),
			RemainingQuantity: resp.GetRemainingQuantity(),
			PartnerId:         resp.GetPartnerId(),
		}

		// The Core sends order_day with every event. An older Core did not, and
		// an update keyed on an empty day matched nothing, leaving an expired or
		// cancelled order live here; ref_id alone is still unique (BIGSERIAL), it
		// just cannot prune partitions, so it is the fallback for that case.
		if resp.GetRefId() > 0 {
			var (
				cmd pgconn.CommandTag
				err error
			)
			if day := resp.GetOrderDay(); day != "" {
				cmd, err = c.db.Exec(ctx,
					`UPDATE client_orders SET status = $1, remaining_quantity = $2, updated_at = NOW() WHERE order_day = $3 AND ref_id = $4`,
					event.EventType, event.RemainingQuantity, day, resp.GetRefId())
			} else {
				cmd, err = c.db.Exec(ctx,
					`UPDATE client_orders SET status = $1, remaining_quantity = $2, updated_at = NOW() WHERE ref_id = $3`,
					event.EventType, event.RemainingQuantity, resp.GetRefId())
			}
			if err != nil {
				log.Println("fx-sdk: update order status: ", err, " refID: ", resp.GetRefId(), " remainingQuantity: ", event.RemainingQuantity)
			} else if cmd.RowsAffected() == 0 {
				log.Println("fx-sdk: no rows affected: ", resp.GetRefId())
			}
		}

		if handler != nil {
			handler(event)
		}
	}
}

// GetOrderBookDepth returns the aggregated order book (bids and asks) for a given currency pair.
func (c *Client) GetOrderBookDepth(ctx context.Context, p *GetOrderBookDepthParams) (*GetOrderBookDepthResult, error) {
	if p == nil || p.ClientId == "" {
		return nil, ErrClientIDRequired
	}
	if p.Segment < Retail || p.Segment > Treasury {
		return nil, fmt.Errorf("fx-sdk: get order book depth: segment is required")
	}
	if p.PartnerId == "" {
		return nil, ErrPartnerIDRequired
	}
	req := &forexv1.GetOrderBookDepthRequest{
		Segment:      new(int32(p.Segment)),
		MaxLevels:    &p.MaxLevels,
		ClientId:     &p.ClientId,
		CurrencyPair: &p.CurrencyPair,
		PartnerId:    &p.PartnerId,
	}

	resp, err := c.order.GetOrderBookDepth(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("fx-sdk: get order book depth: %w", err)
	}

	out := &GetOrderBookDepthResult{
		Bids: make([]PriceLevel, 0, len(resp.GetBids())),
		Asks: make([]PriceLevel, 0, len(resp.GetAsks())),
	}

	for _, b := range resp.GetBids() {
		out.Bids = append(out.Bids, PriceLevel{
			Rate:          b.GetRate(),
			TotalQuantity: b.GetTotalQuantity(),
		})
	}

	for _, a := range resp.GetAsks() {
		out.Asks = append(out.Asks, PriceLevel{
			Rate:          a.GetRate(),
			TotalQuantity: a.GetTotalQuantity(),
		})
	}

	return out, nil
}

// refusedBeforeStored reports whether a SubmitOrder error proves the Core
// stored no order. These codes come from authentication and request checks
// that run before the order is written. Everything else — Unavailable,
// DeadlineExceeded, Canceled, Internal, an error that is not a gRPC status at
// all — may have been raised after the order was stored, and is treated as an
// unknown outcome.
func refusedBeforeStored(err error) bool {
	st, ok := status.FromError(err)
	if !ok {
		return false
	}
	switch st.Code() {
	case codes.Unauthenticated, codes.PermissionDenied, codes.InvalidArgument,
		codes.FailedPrecondition, codes.Unimplemented:
		return true
	}
	return false
}
