// Example демонстрирует, как использовать клиент fx-sdk v1 для подачи, отмены
// и запроса ордеров в FX Core через gRPC.
//
// Использование:
//
//	go run ./example \
//	    -target=fx-core.example.com:443 \
//	    -partner-id=YOUR_PARTNER_ID \
//	    -api-key=YOUR_API_KEY \
//	    -dsn="postgres://user:pass@localhost:5432/fx?sslmode=disable" \
//	    -client-id=CLIENT_42 \
//	    -client-inn=123456789 \
//	    -tls-cert=client.crt \
//	    -tls-key=client.key \
//	    -tls-ca=ca.crt \
//	    -market
//
// -tls-cert и -tls-key включают mTLS: клиент предъявляет этот сертификат
// FX Core. -tls-ca проверяет сервер по приватному CA вместо системных корневых
// сертификатов; опустите его, если сертификат сервера публично доверенный.
package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"slices"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"

	v1 "github.com/alifcapital/fx-sdk/go/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func main() {
	var (
		target    = flag.String("target", "test:843", "FX Core gRPC address")
		sdkId     = flag.String("sdk-id", "02347fcf7", "SDK identifier")
		apiKey    = flag.String("api-key", "", "API key")
		dsn       = flag.String("dsn", "postgres://postgres:pass123@192.168.215.2:5432/fxdb?sslmode=disable", "Postgres DSN for the local orders table")
		partnerId = flag.String("partner-id", "sdfe", "partner identifier")
		clientId  = flag.String("client-id", "1278", "client identifier (required for filter)")
		clientINN = flag.String("client-inn", "123456789", "client INN (taxpayer ID), 9 to 12 digits")
		insecureC = flag.Bool("insecure", false, "use plaintext gRPC (dev only)")
		cancel    = flag.Bool("cancel", false, "cancel the order after submission")
		market    = flag.Bool("market", false, "also submit a market order (priced by the book)")
		tlsCert   = flag.String("tls-cert", "test-c.crt", "client certificate PEM for mTLS")
		tlsKey    = flag.String("tls-key", "test-c.key", "client private key PEM for mTLS")
		// Намеренно пусто: сертификат сервера публично доверенный (ACM),
		// поэтому его проверяют системные корневые сертификаты. ca-bundle.pem —
		// это партнёрский CA fx, который выпустил только наш клиентский
		// сертификат, а не серверный.
		tlsCA = flag.String("tls-ca", "", "CA bundle PEM to verify the server; empty = system roots")
		mTLS  = flag.Bool("mTLS", true, "present the client certificate (-tls-cert/-tls-key)")
	)
	flag.Parse()

	if *sdkId == "" || *apiKey == "" || *dsn == "" || *clientId == "" || *clientINN == "" {
		log.Fatal("sdk-id, api-key, dsn, client-id and client-inn are required")
	}

	g, ctx := errgroup.WithContext(context.Background())
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt)
	defer stop()

	// Локальный пул Postgres, который SDK использует для учёта поданных ордеров.
	pool, err := pgxpool.New(ctx, *dsn)
	if err != nil {
		log.Fatalf("connect db: %v", err)
	}
	defer pool.Close()

	// Собираем опции SDK. В продакшене используйте TLS (mTLS, если заданы
	// -tls-cert/-tls-key) вместо grpc.WithTransportCredentials(insecure.NewCredentials()).
	opts := []v1.Option{
		v1.WithMaxRetries(3),
		v1.WithRetryBackoff(100*time.Millisecond, 5*time.Second),
	}

	if *insecureC {
		opts = append(opts, v1.WithDialOptions(
			grpc.WithTransportCredentials(insecure.NewCredentials()),
		))
	} else if *mTLS {

		tlsCfg, err := loadTLSConfig(*tlsCert, *tlsKey, *tlsCA)
		if err != nil {
			log.Fatalf("tls: %v", err)
		}
		opts = append(opts, v1.WithDialOptions(
			grpc.WithTransportCredentials(credentials.NewTLS(tlsCfg)),
		))
	} else {
		opts = append(opts, v1.WithDialOptions(
			grpc.WithTransportCredentials(
				credentials.NewTLS(&tls.Config{}),
			),
		))
	}

	client, err := v1.New(*target, *sdkId, *apiKey, *partnerId, pool, opts...)
	if err != nil {
		log.Fatalf("new client: %v", err)
	}
	defer client.Close()

	// 0. Подписываемся на события ордеров в фоне.
	// Получает обновления в реальном времени при любом изменении статуса ордера.
	//
	// На один SDK-ключ Core держит один стрим каждого вида. Если тем же ключом
	// подключится второй экземпляр приложения, этот стрим закроется с кодом
	// Aborted, а при отзыве ключа — с Unauthenticated. Обе ошибки SDK не
	// повторяет: подписка возвращает их, и errgroup останавливает приложение.
	// Молча продолжать работу без стрима нельзя — сделки и события не придут.
	g.Go(func() error {
		log.Printf("starting order events subscription...")
		err := client.SubscribeOrderEvents(ctx, *partnerId, handleOrderEvent)
		if err != nil && ctx.Err() == nil {
			log.Printf("subscription error: %v%s", err, streamHint(err))
		}
		return err
	})

	// 0b. Подписываемся на события сделок. SDK сохраняет сделку, считает
	// расчётную сумму и комиссию и обновляет ордер; обработчик ниже отвечает
	// за проводки по счетам, специфичные для партнёра.
	g.Go(func() error {
		log.Printf("starting trade subscription...")
		err := client.SubscribeTrades(ctx, handleTrade)
		if err != nil && ctx.Err() == nil {
			log.Printf("trade subscription error: %v%s", err, streamHint(err))
		}
		return err
	})

	// 0c. При старте разбираем сделки, которые сохранены, но не рассчитаны
	// (сбой обработчика или падение после ack, но до расчёта), затем
	// продолжаем повторять их по таймеру. handleTrade должен быть идемпотентным.
	g.Go(func() error {
		if err := client.RetryUnsettled(ctx, handleTrade); err != nil {
			log.Printf("retry unsettled (startup): %v", err)
		}
		t := time.NewTicker(time.Minute)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-t.C:
				if err := client.RetryUnsettled(ctx, handleTrade); err != nil {
					log.Printf("retry unsettled: %v", err)
				}
			}
		}
	})
	// 0c-bis. Сверка с Core — одна, по ордерам: при старте и раз в час. Берёт
	// ордера, поданные больше 25 часов назад, которые у нас всё ещё Pending или
	// FilledPartially, или уже закрыты, но сделок у них меньше, чем исполнено.
	// Спрашивает Core, чем они закончились: недостающие сделки сохраняет и
	// передаёт в handleTrade (проводка денег), закрывает ордер статусом Core и,
	// если остаток надо вернуть, вызывает handleOrderEvent — тот же
	// обработчик, что у стрима событий.
	g.Go(func() error {
		reconcile := func() {
			res, err := client.ReconcileOrders(ctx, &v1.ReconcileOrdersParams{PartnerId: *partnerId},
				handleTrade, handleOrderEvent)
			if err != nil {
				log.Printf("reconcile orders: %v", err)
				return
			}
			if res.Checked > 0 {
				log.Printf("reconciled orders: checked=%d trades_added=%d closed=%d released=%d corrected=%d lost=%d still_live=%d behind=%d",
					res.Checked, res.TradesAdded, res.Closed, res.Released, res.Corrected, res.Lost, res.StillLive, res.Behind)
			}
		}
		reconcile()
		t := time.NewTicker(time.Hour)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-t.C:
				reconcile()
			}
		}
	})

	// 0d. Получаем доступные валютные пары и их торговые спецификации.
	// Партнёр определяется по метаданным, поэтому параметры не нужны.
	pairs, err := client.GetCurrencyPairs(ctx)
	if err != nil {
		log.Printf("get currency pairs error: %v", err)
	} else {
		log.Printf("available currency pairs (%d):", len(pairs))
		for _, p := range pairs {
			log.Printf("  %s active=%v min_lot=%s min_trade_qty=%s valid_rate_percent=%d nbt_rate=%s tick_size=%s",
				p.Pair, p.IsActive, p.MinLot, p.MinTradeQuantity, p.ValidRatePercent, p.NbtRate, p.TickSize)
		}
	}

	segment := v1.Retail
	var acc = make(map[string]string)
	// реквизиты счетов
	acc["debit_account"] = "1278"
	acc["credit_account"] = "4578"
	var fee = make(map[string]string)
	// фиксированная комиссия в процентах
	fee["fixed"] = "0.05"

	// 1. Подаём небольшой лимитный ордер на покупку USD/TJS по 9.31. OrderType
	// не задан, и SDK трактует это как v1.LimitOrder.
	//
	// CreateOrder только записывает ордер в client_orders и возвращает ref_id;
	// в Core ничего не уходит.
	created, err := client.CreateOrder(ctx, &v1.SubmitOrderParams{
		Side:             v1.Buy,
		Segment:          segment,
		PartnerId:        *partnerId,
		ClientId:         *clientId,
		ClientINN:        *clientINN,
		CurrencyPair:     "USD/TJS",
		Quantity:         "50000.00",
		LimitRate:        "10.00", // кратен шагу курса пары (TickSize), иначе Core отклонит ордер
		MinTradeQuantity: "100.00",
		Account:          acc,
		Fee:              fee,
	})
	if err != nil {
		log.Fatalf("create order: %v", err)
	}
	// Здесь приложение блокирует средства клиента в АБС под created.RefId. Если
	// АБС отказала — client.CloseOrder вместо SendOrder.
	submitted, err := client.SendOrder(ctx, created.RefId, created.OrderDay)
	logSendResult("limit order", created.RefId, submitted, err)

	// 1b. Подаём рыночный ордер. У него нет LimitRate — цену определяет стакан,
	// а всё, что нельзя исполнить сразу, отменяется, а не остаётся в стакане.
	// Ответ только подтверждает приём: что исполнилось и по какому курсу,
	// приходит сделками в handleTrade, а отменённый остаток — событием
	// CancelledPartially (или Cancelled, если не исполнилось ничего) в
	// handleOrderEvent.
	if *market {
		created, err := client.CreateOrder(ctx, &v1.SubmitOrderParams{
			Side:         v1.Sell,
			Segment:      segment,
			PartnerId:    *partnerId,
			ClientId:     *clientId,
			ClientINN:    *clientINN,
			CurrencyPair: "USD/TJS",
			Quantity:     "30000.00",
			OrderType:    v1.MarketOrder,
			Account:      acc,
			Fee:          fee,
		})
		if err != nil {
			log.Fatalf("create market order: %v", err)
		}
		mkt, err := client.SendOrder(ctx, created.RefId, created.OrderDay)
		logSendResult("market order", created.RefId, mkt, err)
	}

	// 2. Фильтруем ордера клиента. ClientID обязателен; если OrderDayFrom/To
	// оба пусты, SDK подставляет сегодня и сегодня+1.
	filtered, err := client.FilterClientOrders(ctx, &v1.FilterClientOrdersParams{
		PartnerId:    *partnerId,
		ClientId:     *clientId,
		CurrencyPair: "USD/TJS",
		Limit:        50,
	})
	if err != nil {
		log.Fatalf("filter orders: %v", err)
	}
	log.Printf("found %d orders for client %s", len(filtered.Orders), *clientId)
	for _, o := range filtered.Orders {
		log.Printf("  order_id=%d day=%s side=%d status=%d type=%d counterparty=%d qty=%s remaining=%s rate=%s ref=%d expires=%s",
			o.OrderId, o.OrderDay, o.Side, o.Status, o.OrderType, o.CounterpartySegment,
			o.Quantity, o.RemainingQuantity, o.LimitRate, o.RefId, o.ExpiresAt)
	}

	// 3. Получаем глубину стакана.
	depth, err := client.GetOrderBookDepth(ctx, &v1.GetOrderBookDepthParams{
		Segment:      segment,
		MaxLevels:    10,
		ClientId:     *clientId,
		CurrencyPair: "USD/TJS",
		PartnerId:    *partnerId,
	})
	if err != nil {
		log.Printf("get order book depth error: %v", err)
	} else {
		log.Printf("Order Book USD/TJS:")
		log.Printf("  Asks:")
		for _, v := range slices.Backward(depth.Asks) {
			log.Printf("    %s: %s", v.Rate, v.TotalQuantity)
		}
		log.Printf("  Bids:")
		for _, b := range depth.Bids {
			log.Printf("    %s: %s", b.Rate, b.TotalQuantity)
		}
	}

	// 4. Отменяем открытый ордер. CancelOrder нужен order_id из Core: его
	// возвращает SendOrder (и он хранится в client_orders.order_id), но здесь
	// для примера запрашиваем открытые ордера клиента через FilterClientOrders
	// и отменяем первый из них.
	if *cancel {
		open, err := client.FilterClientOrders(ctx, &v1.FilterClientOrdersParams{
			PartnerId:    *partnerId,
			ClientId:     *clientId,
			CurrencyPair: "USD/TJS",
			Status:       v1.Pending,
			Limit:        50,
		})
		if err != nil {
			log.Fatalf("filter open orders: %v", err)
		}
		if len(open.Orders) == 0 {
			log.Fatalf("cancel order: no open orders for client %s", *clientId)
		}
		// клиент выбирает, какой ордер отменить
		target := open.Orders[0]
		cancelled, err := client.CancelOrder(ctx, &v1.CancelOrderParams{
			PartnerId: *partnerId,
			ClientId:  *clientId,
			OrderId:   target.OrderId,
			OrderDay:  target.OrderDay,
		})
		if err != nil {
			log.Fatalf("cancel order: %v", err)
		}
		log.Printf("cancelled: success=%v remaining=%s status=%d cause=%q",
			cancelled.Success, cancelled.RemainingQuantity, cancelled.Status, cancelled.Cause)
	}

	// Ждём, чтобы фоновая подписка успела поймать последние события.
	if err := g.Wait(); err != nil {
		log.Fatalln("shutdown:", err)
	}
}

// loadTLSConfig собирает клиентский TLS-конфиг. Если заданы и certFile, и
// keyFile, включается mTLS; если задан caFile, он заменяет системные корневые
// сертификаты при проверке сервера.
func loadTLSConfig(certFile, keyFile, caFile string) (*tls.Config, error) {
	cfg := &tls.Config{MinVersion: tls.VersionTLS12}

	switch {
	case certFile != "" && keyFile != "":
		cert, err := tls.LoadX509KeyPair(certFile, keyFile)
		if err != nil {
			return nil, fmt.Errorf("load client cert: %w", err)
		}
		cfg.Certificates = []tls.Certificate{cert}
	case certFile != "" || keyFile != "":
		return nil, errors.New("-tls-cert and -tls-key must be set together")
	}

	if caFile != "" {
		pem, err := os.ReadFile(caFile)
		if err != nil {
			return nil, fmt.Errorf("read CA: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("no certificates found in %s", caFile)
		}
		cfg.RootCAs = pool
	}
	return cfg, nil
}

// streamHint объясняет две ошибки, после которых подписка не восстановится
// сама и которые требуют действия от оператора, а не повтора.
func streamHint(err error) string {
	switch status.Code(err) {
	case codes.Aborted:
		return " — этим же SDK-ключом открыто другое подключение; на каждый экземпляр нужен свой ключ"
	case codes.Unauthenticated:
		return " — ключ SDK отозван или недействителен; обратитесь к администратору FX"
	default:
		return ""
	}
}

// handleTrade проводит деньги клиента по сделке. Должен быть идемпотентным:
// одна сделка может прийти повторно — после переподключения стрима, через
// RetryUnsettled или через ReconcileOrders. Ключ — (TradeId, OrderId, TradingDay).
func handleTrade(ctx context.Context, ev *v1.TradeEvent) error {
	log.Printf("TRADE: id=%d order=%d side=%d order_status=%d  day=%s filled=%s rate=%s settlement=%s fee=%s side=%d pair=%s trade_type=%d",
		ev.TradeId, ev.OrderId, ev.Side, ev.OrderStatus, ev.TradingDay, ev.FilledQuantity, ev.ExecutionRate,
		ev.Settlement, ev.Fee, ev.Side, ev.CurrencyPair, ev.TradeType)
	log.Printf("  accounts: debit=%s credit=%s -> move %s %s (fee %s)",
		ev.Account["debit_account"], ev.Account["credit_account"], ev.Settlement, ev.CurrencyPair, ev.Fee)
	return nil
}

// handleOrderEvent снимает блокировку, когда ордер закрылся не исполненным
// до конца: истёк, отменён Core, отменён остаток рыночного ордера или ордер
// так и не дошёл до Core (Failed, только от ReconcileOrders). Вызывается и
// стримом событий, и ReconcileOrders — для одного ордера не больше одного раза.
func handleOrderEvent(event *v1.OrderEvent) {
	log.Printf("EVENT: ref_id=%d day=%s type=%d ts=%s remaining=%s",
		event.RefId, event.OrderDay, event.EventType, event.EventTimestamp, event.RemainingQuantity)
	if amount, release := event.GetReleaseAmount(); release {
		log.Printf("  release reserved funds: %s (order %s/%d)", amount, event.OrderDay, event.RefId)
	}
}

// logSendResult показывает, что делать с блокировкой средств при каждом ответе
// SendOrder. В своём приложении вместо log — ваши действия.
func logSendResult(name string, refId int64, res *v1.SubmitOrderResult, err error) {
	// Сначала ошибки: при них res может быть nil.
	switch {
	case err == nil:
	case errors.Is(err, v1.ErrOrderNotAccepted):
		// Core отказал до сохранения (ключ, права, неверный запрос): ордера нет.
		log.Printf("%s ref_id=%d: refused, release the funds: %v", name, refId, err)
		return
	case errors.Is(err, v1.ErrOrderOutcomeUnknown):
		// Запрос ушёл, ответа нет: ордер может существовать. Заново не подавать,
		// решат стримы или ReconcileOrders.
		log.Printf("%s ref_id=%d: outcome unknown, keep the funds reserved: %v", name, refId, err)
		return
	case errors.Is(err, v1.ErrOrderNotSendable):
		// Уже отправлен, закрыт или не существует: смотреть client_orders.
		log.Printf("%s ref_id=%d: already sent or closed, keep the funds reserved: %v", name, refId, err)
		return
	default:
		// Локальная база или неверный order_day: ничего не отправлено, SendOrder
		// можно повторить.
		log.Printf("%s ref_id=%d: nothing sent, keep the funds reserved: %v", name, refId, err)
		return
	}

	switch res.Status {
	case v1.Pending, v1.Duplicate:
		// Принят (Duplicate — Core уже получил его раньше). Исполнение придёт
		// сделками в handleTrade, истечение и отмена — в handleOrderEvent.
		log.Printf("%s ref_id=%d: accepted, keep the funds reserved: order_id=%d order_day=%s",
			name, refId, res.OrderId, res.OrderDay)
	case v1.Rejected, v1.Failed:
		// Не принят: Rejected — проверкой, Failed — сбой стакана в Core.
		log.Printf("%s ref_id=%d: not accepted, release the funds: status=%d cause=%q",
			name, refId, res.Status, res.Cause)
	default:
		// Неизвестный статус — как неизвестный результат.
		log.Printf("%s ref_id=%d: unexpected status %d, keep the funds reserved", name, refId, res.Status)
	}
}
