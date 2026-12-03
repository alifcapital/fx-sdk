package v1

import (
	"context"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/alifcapital/fx-sdk/go/forexv1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
)

// tradeStream is the Core's end of one Trade stream: it hands out the queued
// trades, then blocks until the test is over, and records every ack.
type tradeStream struct {
	grpc.ClientStream
	ctx    context.Context
	trades chan *forexv1.TradeResponse

	mu   sync.Mutex
	acks []*forexv1.TradeRequest
	got  chan struct{} // receives one value per ack
}

func (s *tradeStream) Header() (metadata.MD, error) { return metadata.MD{}, nil }

func (s *tradeStream) Recv() (*forexv1.TradeResponse, error) {
	select {
	case t := <-s.trades:
		return t, nil
	case <-s.ctx.Done():
		return nil, io.EOF
	}
}

func (s *tradeStream) Send(req *forexv1.TradeRequest) error {
	s.mu.Lock()
	s.acks = append(s.acks, req)
	s.mu.Unlock()
	select {
	case s.got <- struct{}{}:
	default:
	}
	return nil
}

type tradeCore struct {
	forexv1.TradeServiceClient
	stream *tradeStream
}

func (c *tradeCore) Trade(context.Context, ...grpc.CallOption) (grpc.BidiStreamingClient[forexv1.TradeRequest, forexv1.TradeResponse], error) {
	return c.stream, nil
}

// A slow handler must not hold up the acks of the trades behind it. The
// handler used to run in the read loop, so on a burst of fills each ack waited
// for every handler before it, and acks that came later than the Core's window
// were recorded there as never sent.
func TestSlowHandlerDoesNotDelayAcks(t *testing.T) {
	pool := testPool(t)
	day := seedOrder(t, pool, 1, reconPartner, Pending, "100", time.Minute)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	const n = 3
	stream := &tradeStream{
		ctx:    ctx,
		trades: make(chan *forexv1.TradeResponse, n),
		got:    make(chan struct{}, n),
	}
	for i := int64(1); i <= n; i++ {
		tr := trade(i, 1, "10", FilledPartially)
		tr.OrderDay = new(day)
		stream.trades <- tr
	}
	c := &Client{db: pool, trade: &tradeCore{stream: stream}, baseDelay: time.Millisecond, maxDelay: time.Millisecond}

	release := make(chan struct{})
	var handled sync.WaitGroup
	handled.Add(n)
	handler := func(ctx context.Context, _ *TradeEvent) error {
		defer handled.Done()
		select {
		case <-release:
		case <-ctx.Done():
		}
		return nil
	}

	done := make(chan error, 1)
	go func() { done <- c.SubscribeTrades(ctx, handler) }()

	// Every ack arrives while the first handler is still blocked.
	for i := 0; i < n; i++ {
		select {
		case <-stream.got:
		case <-time.After(5 * time.Second):
			t.Fatalf("only %d of %d acks sent while the handler was busy", i, n)
		}
	}
	stream.mu.Lock()
	for i, a := range stream.acks {
		if a.GetTradeId() != int64(i+1) {
			t.Errorf("ack %d is for trade %d, want %d", i, a.GetTradeId(), i+1)
		}
	}
	stream.mu.Unlock()

	// And the trades are still settled once the handler gets going.
	close(release)
	handled.Wait()
	deadline := time.Now().Add(5 * time.Second)
	for {
		var settled int
		if err := pool.QueryRow(context.Background(),
			`SELECT count(*) FROM client_trades WHERE settled AND ack`).Scan(&settled); err != nil {
			t.Fatal(err)
		}
		if settled == n {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d of %d trades settled and acked", settled, n)
		}
		time.Sleep(10 * time.Millisecond)
	}

	cancel()
	<-done
}

// A stream with no trades still sends something now and then, so the load
// balancer does not close it as idle; and what it sends is an empty request,
// which the Core takes for a heartbeat rather than an ack.
func TestQuietTradeStreamSendsHeartbeats(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	stream := &tradeStream{
		ctx:    ctx,
		trades: make(chan *forexv1.TradeResponse),
		got:    make(chan struct{}, 16),
	}
	c := &Client{trade: &tradeCore{stream: stream}, heartbeatEvery: 10 * time.Millisecond,
		baseDelay: time.Millisecond, maxDelay: time.Millisecond}

	done := make(chan error, 1)
	go func() { done <- c.SubscribeTrades(ctx, nil) }()

	for i := 0; i < 3; i++ {
		select {
		case <-stream.got:
		case <-time.After(2 * time.Second):
			t.Fatalf("%d heartbeats in 2s, want 3", i)
		}
	}
	cancel()
	<-done

	stream.mu.Lock()
	defer stream.mu.Unlock()
	for i, req := range stream.acks {
		if req.TradeId != nil || req.Side != nil || req.TradingDay != nil || req.PartnerId != nil {
			t.Errorf("heartbeat %d = %v, want an empty request", i, req)
		}
	}
}
