package engine_test

import (
	"context"
	"errors"
	"math"
	"strings"
	"testing"
	"time"

	"pennyharvester/backend/internal/engine"
	"pennyharvester/backend/internal/market"
	"pennyharvester/backend/internal/netproxy"
	"pennyharvester/backend/internal/store"
	"pennyharvester/backend/internal/venue"
)

type fakeProvider struct {
	// venue lets a test model a second exchange. Empty means Polymarket.
	venue     market.Venue
	markets   map[string]market.Market
	localized map[string]market.Market
	eventTags map[string][]market.Tag
	err       error
	listErr   error
}

func (f *fakeProvider) Name() string { return "test" }

// Venue is required by venue.MarketData; the fakes model Polymarket unless a
// test builds a venue-specific provider.
func (f *fakeProvider) Venue() market.Venue {
	if f.venue == "" {
		return market.VenuePolymarket
	}
	return f.venue
}
func (f *fakeProvider) ListOpen(context.Context, int) ([]market.Market, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	if f.err != nil {
		return nil, f.err
	}
	items := []market.Market{}
	for _, item := range f.markets {
		if !item.Closed {
			items = append(items, item)
		}
	}
	return items, nil
}
func (f *fakeProvider) Get(_ context.Context, id string) (market.Market, error) {
	if f.err != nil {
		return market.Market{}, f.err
	}
	item, ok := f.markets[id]
	if !ok {
		return market.Market{}, errors.New("not found")
	}
	return item, nil
}

func (f *fakeProvider) MarketsLocale(_ context.Context, ids []string, locale string) ([]market.Market, error) {
	if locale != "zh" || f.localized == nil {
		return nil, nil
	}
	items := make([]market.Market, 0, len(ids))
	for _, id := range ids {
		if item, ok := f.localized[id]; ok {
			items = append(items, item)
		}
	}
	return items, nil
}

func (f *fakeProvider) EventTags(_ context.Context, ids []string) (map[string][]market.Tag, error) {
	items := make(map[string][]market.Tag, len(ids))
	for _, id := range ids {
		if tags, ok := f.eventTags[id]; ok {
			items[id] = tags
		}
	}
	return items, nil
}

type fakeLive struct {
	provider     *fakeProvider
	balance      float64
	allowance    float64
	fee          float64
	fill         engine.LiveFill
	sellFill     engine.LiveFill
	sellErr      error
	quote        engine.LiveQuote
	quoteErr     error
	err          error
	lookup       map[string]engine.LiveFill
	reloads      int
	lastMaxPrice float64
	// protocolV2 advertises the optional ProtocolExecutor surface. It mirrors
	// the deployment flag: without it the engine must refuse before signing.
	protocolV2   bool
	protocolBuys int
}

type providerAware interface {
	setProvider(*fakeProvider)
}

func (f *fakeLive) setProvider(p *fakeProvider) {
	f.provider = p
}

func (f *fakeLive) SupportsProtocol(version string) bool {
	return f.protocolV2 && strings.EqualFold(version, "v2")
}

func (f *fakeLive) BuyProtocol(ctx context.Context, order venue.ProtocolOrder, amount, maxPrice float64, onSigned func(string) error) (engine.LiveFill, error) {
	f.protocolBuys++
	return f.Buy(ctx, order.TokenID, order.ConditionID, amount, maxPrice, onSigned)
}

func (f *fakeLive) SellProtocol(ctx context.Context, order venue.ProtocolOrder, shares float64, onSigned func(string) error) (engine.LiveFill, error) {
	f.protocolBuys++
	return f.Sell(ctx, order.TokenID, order.ConditionID, shares, onSigned)
}

func (f *fakeLive) ReloadProxy() { f.reloads++ }

func (f *fakeLive) Configured() bool   { return true }
func (f *fakeLive) Signer() string     { return "0x0000000000000000000000000000000000000001" }
func (f *fakeLive) Maker() string      { return "0x0000000000000000000000000000000000000002" }
func (f *fakeLive) ReadyError() string { return "" }
func (f *fakeLive) Buy(_ context.Context, _, _ string, _, maxPrice float64, onSigned func(string) error) (engine.LiveFill, error) {
	f.lastMaxPrice = maxPrice
	orderID := f.fill.OrderID
	if orderID == "" {
		orderID = "fake-order"
	}
	if onSigned != nil {
		if err := onSigned(orderID); err != nil {
			return engine.LiveFill{}, err
		}
	}
	return f.fill, f.err
}
func (f *fakeLive) Sell(_ context.Context, _, _ string, shares float64, onSigned func(string) error) (engine.LiveFill, error) {
	orderID := f.sellFill.OrderID
	if orderID == "" {
		orderID = "fake-sell"
	}
	if onSigned != nil {
		if err := onSigned(orderID); err != nil {
			return engine.LiveFill{}, err
		}
	}
	fill := f.sellFill
	if fill.Shares == 0 && f.sellErr == nil {
		fill.Shares = shares
	}
	return fill, f.sellErr
}
func (f *fakeLive) LookupOrder(_ context.Context, orderID, _ string) (engine.LiveFill, bool, error) {
	fill, ok := f.lookup[orderID]
	return fill, ok, nil
}
func (f *fakeLive) EstimateBuyFee(context.Context, string, float64, float64) (float64, error) {
	return f.fee, nil
}
func (f *fakeLive) Quote(_ context.Context, tokenID, _ string, amount float64) (engine.LiveQuote, error) {
	if f.quoteErr != nil {
		return f.quote, f.quoteErr
	}
	if f.quote != (engine.LiveQuote{}) {
		return f.quote, nil
	}
	price := f.fill.Price
	if f.provider != nil {
		for _, item := range f.provider.markets {
			if out, ok := item.OutcomeByToken(tokenID); ok && out.Price > 0 && out.Price < 1 {
				price = out.Price
				break
			}
		}
	}
	if price <= 0 || price >= 1 {
		price = 0.98
	}
	if amount <= 0 {
		amount = 100
	}
	shares := amount / price
	bestBid := price * 0.99
	return engine.LiveQuote{
		BestBid:           bestBid,
		BestAsk:           price,
		SpreadBPS:         (price - bestBid) / price * 10000,
		LimitPrice:        price,
		FillPrice:         price,
		Shares:            shares,
		Notional:          amount,
		Fee:               f.fee,
		AvailableNotional: math.Max(amount*10, 10000),
		FullyFilled:       true,
	}, nil
}
func (f *fakeLive) Collateral(context.Context) (engine.CashSnapshot, error) {
	return engine.CashSnapshot{Amount: f.balance, Allowance: f.allowance, At: time.Now().UTC()}, nil
}

func binary(id string, price, liquidity float64, days int) market.Market {
	return market.Market{
		ID: id, ConditionID: "condition-" + id, Question: "Question " + id,
		Slug: id, Active: true, EndDate: time.Now().UTC().AddDate(0, 0, days),
		Liquidity: liquidity, Volume: 50000,
		Outcomes: []market.Outcome{
			{Name: "Yes", TokenID: id + "-yes", Price: price},
			{Name: "No", TokenID: id + "-no", Price: 1 - price},
		},
	}
}

// nearClose rewrites a test market's end date relative to now so automatic
// entry-window tests do not have to use multi-day fixtures.
func nearClose(item market.Market, remaining time.Duration) market.Market {
	item.EndDate = time.Now().UTC().Add(remaining)
	return item
}

func newTestEngine(t *testing.T, provider market.Provider, live engine.LiveExecutor) (*engine.Engine, *store.SQLite) {
	t.Helper()
	data, ok := provider.(venue.MarketData)
	if !ok {
		t.Fatalf("test provider %T does not implement venue.MarketData", provider)
	}
	if fp, ok := provider.(*fakeProvider); ok {
		if aware, ok := live.(providerAware); ok && aware != nil {
			aware.setProvider(fp)
		}
	}
	registry := venue.NewRegistry()
	if err := registry.Register(testCapabilities(data.Venue()), data, live); err != nil {
		t.Fatal(err)
	}
	return newTestEngineWithRegistry(t, registry)
}

// newTestEngineWithRegistry builds an engine over an arbitrary venue set. Tests
// that model two venues use it directly.
func newTestEngineWithRegistry(t *testing.T, registry *venue.Registry) (*engine.Engine, *store.SQLite) {
	t.Helper()
	repository, err := store.Open(context.Background(), ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { repository.Close() })
	instance, err := engine.New(context.Background(), repository, registry, nil)
	if err != nil {
		t.Fatal(err)
	}
	// The seeded paper account starts unfunded; tests that trade fund it here.
	paper := accountByMode(t, instance, engine.AccountModePaper)
	if err := repository.UpdateAccountBaseline(context.Background(), paper.ID, testPaperBankroll); err != nil {
		t.Fatal(err)
	}
	return instance, repository
}

const testPaperBankroll = 10000

func createTestAccount(instance *engine.Engine, ctx context.Context, name string, mode engine.AccountMode, v market.Venue) (engine.Account, error) {
	bankroll := 0.0
	if mode == engine.AccountModePaper {
		bankroll = testPaperBankroll
	}
	return instance.CreateAccountWithBankroll(ctx, name, mode, v, bankroll)
}

// testCapabilities is the Polymarket-shaped fact sheet the engine needs for
// settlement and currency decisions.
func testCapabilities(v market.Venue) venue.Capabilities {
	currency := market.CurrencyUSDC
	if v == market.VenuePredictFun {
		currency = market.CurrencyUSDT
	}
	return venue.Capabilities{
		Venue: v, Label: v.Label(), Currency: currency, QuoteDecimals: 6,
		OrderTypes: []string{"FAK"}, SupportsSettlement: v == market.VenuePolymarket,
	}
}

func accountByMode(t *testing.T, instance *engine.Engine, mode engine.AccountMode) engine.Account {
	t.Helper()
	accounts, err := instance.Accounts(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, account := range accounts.Items {
		if account.Mode == mode {
			return account
		}
	}
	t.Fatalf("no %s account found in %+v", mode, accounts.Items)
	return engine.Account{}
}

func boolPointer(value bool) *bool { return &value }

func TestDefaultAccountIsLiveAndPaperIsSeparate(t *testing.T) {
	instance, _ := newTestEngine(t, &fakeProvider{markets: map[string]market.Market{}}, nil)
	accounts, err := instance.Accounts(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if accounts.Total < 2 {
		t.Fatalf("expected seeded live and paper accounts, got %+v", accounts.Items)
	}
	var live, paper int
	for _, account := range accounts.Items {
		if account.IsDefault {
			if account.Mode != engine.AccountModeLive {
				t.Fatalf("default account must be live, got %+v", account)
			}
			live++
		}
		if account.Mode == engine.AccountModePaper {
			paper++
		}
	}
	if live != 1 || paper < 1 {
		t.Fatalf("expected one default live and at least one paper account, got %+v", accounts.Items)
	}
}

func TestQuoteOpportunityUsesRealBookAndFee(t *testing.T) {
	provider := &fakeProvider{markets: map[string]market.Market{
		"eligible": binary("eligible", 0.98, 20000, 2),
	}}
	live := &fakeLive{quote: engine.LiveQuote{
		BestAsk: 0.981, LimitPrice: 0.982, FillPrice: 0.982, Shares: 101.8329, Notional: 99.9999,
		Fee: 0.09, FeeRate: 0.05, AvailableNotional: 50000, FullyFilled: true,
	}}
	instance, _ := newTestEngine(t, provider, live)
	if err := instance.ScanOnly(context.Background()); err != nil {
		t.Fatal(err)
	}

	quote, err := instance.QuoteOpportunity(context.Background(), 0, "eligible-yes", 0, "")
	if err != nil {
		t.Fatal(err)
	}
	if quote.Amount != 100 {
		t.Fatalf("an empty amount should use the configured order size, got %f", quote.Amount)
	}
	if quote.FillPrice != 0.982 || quote.Fee != 0.09 || quote.FeeRate != 0.05 {
		t.Fatalf("real book and fee were not carried through: %+v", quote)
	}
	wantCost := 99.9999 + 0.09
	wantProfit := 101.8329 - wantCost
	if math.Abs(quote.TotalCost-wantCost) > 1e-9 || math.Abs(quote.NetProfit-wantProfit) > 1e-9 {
		t.Fatalf("net math must include the taker fee: %+v", quote)
	}
	if math.Abs(quote.NetYield-wantProfit/wantCost) > 1e-9 {
		t.Fatalf("unexpected net yield: %f", quote.NetYield)
	}
	if quote.ExceedsMaxPrice {
		t.Fatalf("0.982 is inside max_price: %+v", quote)
	}

	// A real fill above the strategy's max_price must be surfaced, because the
	// live order would be rejected even though the reference price passed.
	live.quote.FillPrice = 0.995
	live.quote.LimitPrice = 0.995
	quote, err = instance.QuoteOpportunity(context.Background(), 0, "eligible-yes", 50, "")
	if err != nil {
		t.Fatal(err)
	}
	if !quote.ExceedsMaxPrice || quote.Amount != 50 {
		t.Fatalf("a fill above max_price must be flagged: %+v", quote)
	}

	if _, err := instance.QuoteOpportunity(context.Background(), 0, "missing-token", 0, ""); !errors.Is(err, engine.ErrInvalidOrder) {
		t.Fatalf("an unknown token must be rejected, got %v", err)
	}
}

func TestScanFiltersAndSettlesPaperPosition(t *testing.T) {
	provider := &fakeProvider{markets: map[string]market.Market{
		"eligible": binary("eligible", 0.98, 20000, 2),
		"cheap":    binary("cheap", 0.94, 20000, 2),
		"thin":     binary("thin", 0.98, 100, 2),
	}}
	instance, _ := newTestEngine(t, provider, nil)
	paper := accountByMode(t, instance, engine.AccountModePaper)
	if err := instance.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	opportunities := instance.Opportunities()
	if opportunities.Total != 1 || opportunities.Items[0].MarketID != "eligible" {
		t.Fatalf("unexpected opportunities: %+v", opportunities)
	}

	position, err := instance.PlaceOrder(context.Background(), paper.ID, engine.OrderRequest{
		MarketID: "eligible", Outcome: "Yes", TokenID: "eligible-yes", Amount: 100,
	})
	if err != nil {
		t.Fatal(err)
	}
	if position.AccountID != paper.ID {
		t.Fatalf("position saved to wrong account: %+v", position)
	}
	if math.Abs(position.EntryPrice-0.98196) > 1e-9 {
		t.Fatalf("slippage not applied: %f", position.EntryPrice)
	}
	if position.Shares <= 100 || position.Status != "open" {
		t.Fatalf("invalid paper fill: %+v", position)
	}

	resolved := provider.markets["eligible"]
	resolved.Closed = true
	resolved.Active = false
	resolved.ResolutionStatus = "resolved"
	resolved.Outcomes[0].Price = 1
	resolved.Outcomes[1].Price = 0
	provider.markets["eligible"] = resolved
	if err := instance.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	positions, err := instance.Positions(context.Background(), paper.ID, "won", "")
	if err != nil {
		t.Fatal(err)
	}
	if positions.Total != 1 || positions.Items[0].RealizedPNL <= 0 {
		t.Fatalf("position was not settled with a win: %+v", positions)
	}
	dashboard, err := instance.Dashboard(context.Background(), paper.ID)
	if err != nil {
		t.Fatal(err)
	}
	if dashboard.Metrics.Cash <= 10000 || dashboard.Metrics.OpenPositions != 0 || dashboard.Metrics.WinRate != 1 {
		t.Fatalf("unexpected metrics: %+v", dashboard.Metrics)
	}
}

func TestStaleMarketIsVisibleButCannotBeTraded(t *testing.T) {
	item := binary("eligible", 0.98, 20000, 2)
	item.Stale = true
	item.StaleReason = "upstream 503"
	provider := &fakeProvider{markets: map[string]market.Market{"eligible": item}}
	instance, _ := newTestEngine(t, provider, nil)
	paper := accountByMode(t, instance, engine.AccountModePaper)
	if err := instance.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	radar := instance.Opportunities()
	if radar.Total != 1 || !radar.Items[0].Stale {
		t.Fatalf("stale row should stay visible and marked: %+v", radar)
	}
	_, err := instance.PlaceOrder(context.Background(), paper.ID, engine.OrderRequest{
		MarketID: "eligible", Outcome: "Yes", TokenID: "eligible-yes", Amount: 100,
	})
	if !errors.Is(err, engine.ErrInvalidOrder) {
		t.Fatalf("stale market order error = %v, want ErrInvalidOrder", err)
	}
}

func TestStaleSnapshotDoesNotSettlePosition(t *testing.T) {
	provider := &fakeProvider{markets: map[string]market.Market{
		"eligible": binary("eligible", 0.98, 20000, 2),
	}}
	instance, _ := newTestEngine(t, provider, nil)
	paper := accountByMode(t, instance, engine.AccountModePaper)
	if err := instance.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := instance.PlaceOrder(context.Background(), paper.ID, engine.OrderRequest{
		MarketID: "eligible", Outcome: "Yes", TokenID: "eligible-yes", Amount: 100,
	}); err != nil {
		t.Fatal(err)
	}

	resolved := provider.markets["eligible"]
	resolved.Closed = true
	resolved.Active = false
	resolved.ResolutionStatus = "resolved"
	resolved.Outcomes[0].Price = 1
	resolved.Outcomes[1].Price = 0
	resolved.Stale = true
	resolved.StaleReason = "cached 24h"
	provider.markets["eligible"] = resolved
	if err := instance.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	open, err := instance.Positions(context.Background(), paper.ID, "open", "")
	if err != nil {
		t.Fatal(err)
	}
	if open.Total != 1 {
		t.Fatalf("stale settlement closed the position: %+v", open)
	}

	resolved.Stale = false
	provider.markets["eligible"] = resolved
	if err := instance.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	won, err := instance.Positions(context.Background(), paper.ID, "won", "")
	if err != nil {
		t.Fatal(err)
	}
	if won.Total != 1 {
		t.Fatalf("fresh resolution did not settle: %+v", won)
	}
}

func TestScanRefreshesMissingPositionMarketsInOneBatch(t *testing.T) {
	provider := &batchProvider{fakeProvider: fakeProvider{markets: map[string]market.Market{
		"eligible": binary("eligible", 0.98, 20000, 2),
	}}}
	instance, _ := newTestEngine(t, provider, nil)
	paper := accountByMode(t, instance, engine.AccountModePaper)
	if err := instance.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := instance.PlaceOrder(context.Background(), paper.ID, engine.OrderRequest{
		MarketID: "eligible", Outcome: "Yes", TokenID: "eligible-yes", Amount: 100,
	}); err != nil {
		t.Fatal(err)
	}

	// A resolved market drops out of ListOpen, so its position has to be marked
	// from a direct read. The batch route must answer that read in one call; one
	// GET per position is what expired the scan deadline on a 10s cadence.
	provider.getCalls = 0
	provider.batchCalls = 0
	resolved := provider.markets["eligible"]
	resolved.Closed = true
	resolved.Active = false
	resolved.ResolutionStatus = "resolved"
	resolved.Outcomes[0].Price = 1
	resolved.Outcomes[1].Price = 0
	provider.markets["eligible"] = resolved
	if err := instance.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	if provider.batchCalls != 1 || provider.getCalls != 0 {
		t.Fatalf("missing position markets must be batched, batches=%d gets=%d", provider.batchCalls, provider.getCalls)
	}
	if len(provider.batchIDs) != 1 || provider.batchIDs[0] != "eligible" {
		t.Fatalf("batch asked for the wrong ids: %v", provider.batchIDs)
	}
	positions, err := instance.Positions(context.Background(), paper.ID, "won", "")
	if err != nil {
		t.Fatal(err)
	}
	if positions.Total != 1 {
		t.Fatalf("batched market was not settled: %+v", positions.Items)
	}
}

type batchProvider struct {
	fakeProvider
	getCalls   int
	batchCalls int
	batchIDs   []string
	omitIDs    map[string]bool
}

func (b *batchProvider) Get(ctx context.Context, id string) (market.Market, error) {
	b.getCalls++
	return b.fakeProvider.Get(ctx, id)
}

func (b *batchProvider) GetMany(ctx context.Context, ids []string) (map[string]market.Market, error) {
	b.batchCalls++
	b.batchIDs = append(b.batchIDs, ids...)
	items := make(map[string]market.Market, len(ids))
	for _, id := range ids {
		if b.omitIDs[id] {
			continue
		}
		item, err := b.fakeProvider.Get(ctx, id)
		if err != nil {
			return items, err
		}
		items[id] = item
	}
	return items, nil
}

func TestScanAppliesSportsPolicyAndVolatilityGuard(t *testing.T) {
	start := time.Now().UTC().Add(time.Hour)
	sportsGame := binary("sports-game", 0.98, 20000, 2)
	sportsGame.EventID = "e-sports"
	sportsGame.GameStartTime = &start
	sportsFuture := binary("sports-future", 0.98, 20000, 2)
	sportsFuture.EventID = "e-sports-future"
	politics := binary("politics", 0.98, 20000, 2)
	politics.EventID = "e-politics"
	volatile := binary("volatile", 0.98, 20000, 2)
	volatile.EventID = "e-politics"
	change := 0.20
	volatile.PriceChange24h = &change

	provider := &fakeProvider{
		markets: map[string]market.Market{
			"sports-game": sportsGame, "sports-future": sportsFuture,
			"politics": politics, "volatile": volatile,
		},
		eventTags: map[string][]market.Tag{
			"e-sports":        {{Slug: "sports"}},
			"e-sports-future": {{Slug: "sports"}},
			"e-politics":      {{Slug: "politics"}},
		},
	}
	instance, _ := newTestEngine(t, provider, nil)
	if err := instance.ScanOnly(context.Background()); err != nil {
		t.Fatal(err)
	}

	// The default policy removes game markets (overtime risk) but keeps
	// season-long sports futures. The 24h volatility guard removes the
	// volatile market before categories are resolved.
	opportunities := instance.Opportunities()
	if opportunities.Total != 2 {
		t.Fatalf("expected sports future and politics, got %+v", opportunities.Items)
	}
	byID := map[string]engine.Opportunity{}
	for _, item := range opportunities.Items {
		byID[item.MarketID] = item
	}
	if _, ok := byID["sports-game"]; ok {
		t.Fatalf("sports game should be excluded by default: %+v", byID)
	}
	if _, ok := byID["volatile"]; ok {
		t.Fatalf("volatile market should be excluded: %+v", byID)
	}
	if item := byID["sports-future"]; item.Category != "sports" || item.SportsGame || item.OvertimeRisk {
		t.Fatalf("sports future flags are wrong: %+v", item)
	}
	if item := byID["politics"]; item.Category != "politics" || item.SportsGame {
		t.Fatalf("politics flags are wrong: %+v", item)
	}

	settings := instance.Settings()
	settings.SportsPolicy = engine.SportsPolicyExcludeAll
	if err := instance.UpdateSettings(context.Background(), settings); err != nil {
		t.Fatal(err)
	}
	if err := instance.ScanOnly(context.Background()); err != nil {
		t.Fatal(err)
	}
	opportunities = instance.Opportunities()
	if opportunities.Total != 1 || opportunities.Items[0].MarketID != "politics" {
		t.Fatalf("exclude_all should leave only politics, got %+v", opportunities.Items)
	}

	settings.SportsPolicy = engine.SportsPolicyAllow
	if err := instance.UpdateSettings(context.Background(), settings); err != nil {
		t.Fatal(err)
	}
	if err := instance.ScanOnly(context.Background()); err != nil {
		t.Fatal(err)
	}
	opportunities = instance.Opportunities()
	if opportunities.Total != 3 {
		t.Fatalf("allow should keep all non-volatile markets, got %+v", opportunities.Items)
	}
	for _, item := range opportunities.Items {
		if item.MarketID == "sports-game" && (!item.SportsGame || !item.OvertimeRisk) {
			t.Fatalf("sports game must be flagged when allowed: %+v", item)
		}
	}
}

func TestPlaceOrderRejectsSportsGameByDefault(t *testing.T) {
	start := time.Now().UTC().Add(time.Hour)
	item := binary("sports-game", 0.98, 20000, 2)
	item.EventID = "e-sports"
	item.GameStartTime = &start
	provider := &fakeProvider{
		markets:   map[string]market.Market{"sports-game": item},
		eventTags: map[string][]market.Tag{"e-sports": {{Slug: "sports"}}},
	}
	instance, _ := newTestEngine(t, provider, nil)
	paper := accountByMode(t, instance, engine.AccountModePaper)
	if _, err := instance.PlaceOrder(context.Background(), paper.ID, engine.OrderRequest{
		MarketID: "sports-game", Outcome: "Yes", TokenID: "sports-game-yes", Amount: 100,
	}); !errors.Is(err, engine.ErrInvalidOrder) {
		t.Fatalf("manual sports game order must be rejected by default, got %v", err)
	}

	settings := instance.Settings()
	settings.SportsPolicy = engine.SportsPolicyAllow
	if err := instance.UpdateSettings(context.Background(), settings); err != nil {
		t.Fatal(err)
	}
	if _, err := instance.PlaceOrder(context.Background(), paper.ID, engine.OrderRequest{
		MarketID: "sports-game", Outcome: "Yes", TokenID: "sports-game-yes", Amount: 100,
	}); err != nil {
		t.Fatalf("manual order should be allowed when policy is allow, got %v", err)
	}
}

func TestScanUsesMarketTagsDirectly(t *testing.T) {
	item := binary("tagged", 0.98, 20000, 2)
	item.EventID = "e-tagged"
	item.Tags = []market.Tag{{ID: "21", Label: "Crypto", Slug: "crypto"}}
	provider := &fakeProvider{markets: map[string]market.Market{"tagged": item}}
	instance, _ := newTestEngine(t, provider, nil)
	if err := instance.ScanOnly(context.Background()); err != nil {
		t.Fatal(err)
	}
	opportunities := instance.Opportunities()
	if opportunities.Total != 1 || opportunities.Items[0].Category != "crypto" {
		t.Fatalf("market tags should classify without an event request: %+v", opportunities.Items)
	}
}

func TestSettingsValidateCategoryAndVolatility(t *testing.T) {
	settings := engine.DefaultSettings()
	if settings.DefaultCategory != engine.RadarCategoryNonSports || settings.SportsPolicy != engine.SportsPolicyExcludeGames {
		t.Fatalf("unexpected radar defaults: %+v", settings)
	}
	if settings.StopLossEnabled || settings.StopLossRatio != 0.70 {
		t.Fatalf("stop-loss must default to disabled with a 70%% trigger: %+v", settings)
	}
	if err := settings.Validate(); err != nil {
		t.Fatalf("default settings must be valid: %v", err)
	}
	settings.DefaultCategory = "not-a-category"
	if err := settings.Validate(); err == nil {
		t.Fatal("invalid default category must be rejected")
	}
	settings = engine.DefaultSettings()
	settings.SportsPolicy = "not-a-policy"
	if err := settings.Validate(); err == nil {
		t.Fatal("invalid sports policy must be rejected")
	}
	settings = engine.DefaultSettings()
	settings.MaxPriceChange24h = 1.5
	if err := settings.Validate(); err == nil {
		t.Fatal("out-of-range volatility limit must be rejected")
	}
	settings = engine.DefaultSettings()
	settings.StopLossRatio = 1.2
	if err := settings.Validate(); err == nil {
		t.Fatal("an out-of-range stop-loss ratio must be rejected")
	}
}

func TestScanAddsPolymarketChineseText(t *testing.T) {
	en := binary("eligible", 0.98, 20000, 2)
	zh := binary("eligible", 0.98, 20000, 2)
	zh.Question = "会如期结算吗？"
	zh.GroupItemTitle = "O/U 0.5"
	zh.EventTitle = "中文赛事 -更多市场"
	zh.Outcomes[0].Name = "是"
	zh.Outcomes[1].Name = "否"
	provider := &fakeProvider{
		markets:   map[string]market.Market{"eligible": en},
		localized: map[string]market.Market{"eligible": zh},
	}
	instance, _ := newTestEngine(t, provider, nil)
	if err := instance.ScanOnly(context.Background()); err != nil {
		t.Fatal(err)
	}
	opportunities := instance.Opportunities()
	if opportunities.Total != 1 {
		t.Fatalf("unexpected opportunities: %+v", opportunities)
	}
	item := opportunities.Items[0]
	if item.QuestionZH != zh.Question {
		t.Fatalf("question_zh = %q, want %q", item.QuestionZH, zh.Question)
	}
	if item.OutcomeZH != "是" || item.Outcome != "Yes" {
		t.Fatalf("unexpected outcomes: canonical=%q zh=%q", item.Outcome, item.OutcomeZH)
	}
	if item.EventTitleZH != zh.EventTitle || item.GroupItemTitle != zh.GroupItemTitle {
		t.Fatalf("missing localized context: %+v", item)
	}
}

func TestPaperStopLossClosesPositionAtRatio(t *testing.T) {
	ctx := context.Background()
	provider := &fakeProvider{markets: map[string]market.Market{"one": binary("one", 0.98, 20000, 2)}}
	instance, _ := newTestEngine(t, provider, nil)
	paper := accountByMode(t, instance, engine.AccountModePaper)
	// Stop-loss must work without enabling automatic entries: this position is
	// opened manually and the account keeps auto-trade disabled.
	position, err := instance.PlaceOrder(ctx, paper.ID, engine.OrderRequest{
		MarketID: "one", Outcome: "Yes", TokenID: "one-yes", Amount: 100,
	})
	if err != nil {
		t.Fatal(err)
	}

	// A price fall below 80% of entry with the stop disabled must leave the
	// position untouched.
	drop := provider.markets["one"]
	drop.Outcomes[0].Price = 0.75
	drop.Outcomes[1].Price = 0.25
	provider.markets["one"] = drop
	if err := instance.Scan(ctx); err != nil {
		t.Fatal(err)
	}
	open, err := instance.Positions(ctx, paper.ID, "open", "")
	if err != nil || open.Total != 1 {
		t.Fatalf("stop disabled must keep the position open: %+v err=%v", open, err)
	}

	settings := instance.Settings()
	settings.StopLossEnabled = true
	settings.StopLossRatio = 0.80
	if err := instance.UpdateSettings(ctx, settings); err != nil {
		t.Fatal(err)
	}
	if err := instance.Scan(ctx); err != nil {
		t.Fatal(err)
	}
	sold, err := instance.Positions(ctx, paper.ID, "sold", "")
	if err != nil {
		t.Fatal(err)
	}
	if sold.Total != 1 {
		t.Fatalf("stop-loss did not close the position: %+v", sold.Items)
	}
	closed := sold.Items[0]
	if closed.ID != position.ID || closed.Status != "lost" || closed.ExitKind != "stop" || closed.RealizedPNL >= 0 {
		t.Fatalf("unexpected stopped position: %+v", closed)
	}
	trigger := position.EntryPrice * settings.StopLossRatio
	if closed.CurrentPrice > trigger || closed.CurrentPrice <= 0 {
		t.Fatalf("exit price %.4f is not below trigger %.4f", closed.CurrentPrice, trigger)
	}
	wantGross := closed.CurrentPrice * closed.Shares
	wantFee := wantGross * settings.FeeBPS / 10000
	if math.Abs(closed.RealizedPNL-(wantGross-wantFee-position.Cost)) > 1e-6 {
		t.Fatalf("realized pnl does not net the sell fee: %+v", closed)
	}
	if math.Abs(closed.Fee-(position.Fee+wantFee)) > 1e-9 {
		t.Fatalf("position fee must include the sell fee: got %v want %v", closed.Fee, position.Fee+wantFee)
	}

	orders, err := instance.Orders(ctx, paper.ID, "all", 10, 0, "")
	if err != nil {
		t.Fatal(err)
	}
	var sellOrder *engine.Order
	for i := range orders.Items {
		if orders.Items[i].Action == "stop" {
			sellOrder = &orders.Items[i]
		}
	}
	if sellOrder == nil || sellOrder.Type != "settle" || sellOrder.Status != "filled" || sellOrder.Shares != closed.Shares {
		t.Fatalf("stop-loss order was not recorded: %+v", orders.Items)
	}
	dashboard, err := instance.Dashboard(ctx, paper.ID)
	if err != nil {
		t.Fatal(err)
	}
	if dashboard.Metrics.OpenPositions != 0 || dashboard.Metrics.StoppedPositions != 1 ||
		dashboard.Metrics.WinRate != 0 || dashboard.Metrics.RealizedPNL >= 0 {
		t.Fatalf("unexpected metrics after stop-loss: %+v", dashboard.Metrics)
	}
}

// TestWinRateCountsStopLossAsLoss pins the reporting rule behind the dashboard
// win rate: a stop-loss exit is a decided, losing outcome, so one win plus one
// stop-out reports 50%, not a 100% rate that erases the losing trade.
func TestWinRateCountsStopLossAsLoss(t *testing.T) {
	ctx := context.Background()
	provider := &fakeProvider{markets: map[string]market.Market{
		"win":  binary("win", 0.98, 20000, 2),
		"stop": binary("stop", 0.98, 20000, 2),
	}}
	instance, _ := newTestEngine(t, provider, nil)
	paper := accountByMode(t, instance, engine.AccountModePaper)
	for _, id := range []string{"win", "stop"} {
		if _, err := instance.PlaceOrder(ctx, paper.ID, engine.OrderRequest{
			MarketID: id, Outcome: "Yes", TokenID: id + "-yes", Amount: 100,
		}); err != nil {
			t.Fatal(err)
		}
	}
	settings := instance.Settings()
	settings.StopLossEnabled = true
	settings.StopLossRatio = 0.80
	if err := instance.UpdateSettings(ctx, settings); err != nil {
		t.Fatal(err)
	}
	crash := provider.markets["stop"]
	crash.Outcomes[0].Price = 0.75
	crash.Outcomes[1].Price = 0.25
	provider.markets["stop"] = crash
	if err := instance.Scan(ctx); err != nil {
		t.Fatal(err)
	}
	resolved := provider.markets["win"]
	resolved.Closed = true
	resolved.Active = false
	resolved.ResolutionStatus = "resolved"
	resolved.Outcomes[0].Price = 1
	resolved.Outcomes[1].Price = 0
	provider.markets["win"] = resolved
	if err := instance.Scan(ctx); err != nil {
		t.Fatal(err)
	}
	dashboard, err := instance.Dashboard(ctx, paper.ID)
	if err != nil {
		t.Fatal(err)
	}
	if dashboard.Metrics.SettledPositions != 2 || dashboard.Metrics.StoppedPositions != 1 ||
		dashboard.Metrics.SplitPositions != 0 || math.Abs(dashboard.Metrics.WinRate-0.5) > 1e-9 {
		t.Fatalf("stop-loss must count as a decided loss: %+v", dashboard.Metrics)
	}
}

// TestDashboardReportsAutoTradeStartAndAnnualizedReturn pins the two performance
// read-outs: the account's first automatic buy marks the start of the strategy
// window, and the annualized estimate scales the booked return over it.
func TestDashboardReportsAutoTradeStartAndAnnualizedReturn(t *testing.T) {
	ctx := context.Background()
	provider := &fakeProvider{markets: map[string]market.Market{
		"manual": nearClose(binary("manual", 0.98, 20000, 2), 10*time.Minute),
		"auto":   nearClose(binary("auto", 0.98, 20000, 2), 10*time.Minute),
	}}
	instance, repository := newTestEngine(t, provider, nil)
	paper := accountByMode(t, instance, engine.AccountModePaper)
	if _, err := instance.PlaceOrder(ctx, paper.ID, engine.OrderRequest{
		MarketID: "manual", Outcome: "Yes", TokenID: "manual-yes", Amount: 100,
	}); err != nil {
		t.Fatal(err)
	}

	// A manually traded account has no auto entry, so it must not claim a
	// strategy start time and cannot publish an annualized figure.
	dashboard, err := instance.Dashboard(ctx, paper.ID)
	if err != nil {
		t.Fatal(err)
	}
	if dashboard.Metrics.AutoTradeStartedAt != nil || dashboard.Metrics.AnnualizedDays != 0 || dashboard.Metrics.AnnualizedReturn != 0 {
		t.Fatalf("manual orders must not start the strategy window: %+v", dashboard.Metrics)
	}

	if _, err := instance.UpdateAccount(ctx, paper.ID, nil, boolPointer(true), nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := instance.Scan(ctx); err != nil {
		t.Fatal(err)
	}
	dashboard, err = instance.Dashboard(ctx, paper.ID)
	if err != nil {
		t.Fatal(err)
	}
	// Even a fresh auto entry is annualized over its positive elapsed window.
	// Fees and slippage make this book a loss, bounded at -100% when scaled.
	if dashboard.Metrics.AutoTradeStartedAt == nil || dashboard.Metrics.AnnualizedDays <= 0 || dashboard.Metrics.AnnualizedDays >= 1 {
		t.Fatalf("a fresh auto entry must publish its elapsed window: %+v", dashboard.Metrics)
	}
	if dashboard.Metrics.TotalReturn >= 0 {
		t.Fatalf("fees and slippage must produce a loss on entry: %+v", dashboard.Metrics)
	}
	wantFresh := math.Max(-1, dashboard.Metrics.TotalReturn*365/dashboard.Metrics.AnnualizedDays)
	if math.IsNaN(dashboard.Metrics.AnnualizedReturn) || math.Abs(dashboard.Metrics.AnnualizedReturn-wantFresh) > 1e-9 {
		t.Fatalf("a fresh auto entry must be annualized with a -100%% loss floor: got %v, want %v (%+v)",
			dashboard.Metrics.AnnualizedReturn, wantFresh, dashboard.Metrics)
	}

	// Settle that entry as a win so the booked return is non-zero, then plant an
	// older automatic buy to open a thirty-day window.
	resolved := provider.markets["auto"]
	resolved.Closed = true
	resolved.Active = false
	resolved.ResolutionStatus = "resolved"
	resolved.Outcomes[0].Price = 1
	resolved.Outcomes[1].Price = 0
	provider.markets["auto"] = resolved
	if err := instance.Scan(ctx); err != nil {
		t.Fatal(err)
	}
	startedAt := time.Now().UTC().Add(-30 * 24 * time.Hour)
	if _, err := repository.CreateOrder(ctx, engine.Order{
		AccountID: paper.ID, MarketID: "backdated", Question: "backdated", Outcome: "Yes",
		TokenID: "backdated-yes", Kind: "auto", Type: "buy", Amount: 100, Price: 0.98,
		Shares: 102, Status: "filled", Reason: "auto", CreatedAt: startedAt,
	}); err != nil {
		t.Fatal(err)
	}
	dashboard, err = instance.Dashboard(ctx, paper.ID)
	if err != nil {
		t.Fatal(err)
	}
	metrics := dashboard.Metrics
	if metrics.AutoTradeStartedAt == nil || !metrics.AutoTradeStartedAt.Equal(startedAt) {
		t.Fatalf("strategy window must start at the first automatic buy: %+v", metrics)
	}
	if math.Abs(metrics.AnnualizedDays-30) > 0.02 {
		t.Fatalf("strategy window should be about thirty days: %+v", metrics)
	}
	if metrics.TotalReturn <= 0 {
		t.Fatalf("the settled win must produce a positive return: %+v", metrics)
	}
	// Thirty days is a partial period, so it is annualized linearly; compounding
	// here would turn a modest return into an unusable number.
	want := metrics.TotalReturn * 365 / metrics.AnnualizedDays
	if math.Abs(metrics.AnnualizedReturn-want) > 1e-9 {
		t.Fatalf("annualized return = %v, want %v (total return %v over %v days)",
			metrics.AnnualizedReturn, want, metrics.TotalReturn, metrics.AnnualizedDays)
	}
}

// annualizedWindow reports a profitable book over the given strategy window.
// A settled manual buy supplies the return without starting the strategy clock;
// a filled automatic buy supplies the only strategy start time.
func annualizedWindow(t *testing.T, window time.Duration) engine.Metrics {
	t.Helper()
	ctx := context.Background()
	provider := &fakeProvider{markets: map[string]market.Market{
		"auto": nearClose(binary("auto", 0.98, 20000, 2), 10*time.Minute),
	}}
	instance, repository := newTestEngine(t, provider, nil)
	paper := accountByMode(t, instance, engine.AccountModePaper)
	if _, err := instance.PlaceOrder(ctx, paper.ID, engine.OrderRequest{
		MarketID: "auto", Outcome: "Yes", TokenID: "auto-yes", Amount: 100,
	}); err != nil {
		t.Fatal(err)
	}
	resolved := provider.markets["auto"]
	resolved.Closed = true
	resolved.Active = false
	resolved.ResolutionStatus = "resolved"
	resolved.Outcomes[0].Price = 1
	resolved.Outcomes[1].Price = 0
	provider.markets["auto"] = resolved
	if err := instance.Scan(ctx); err != nil {
		t.Fatal(err)
	}
	startedAt := time.Now().UTC().Add(-window)
	if _, err := repository.CreateOrder(ctx, engine.Order{
		AccountID: paper.ID, MarketID: "backdated", Question: "backdated", Outcome: "Yes",
		TokenID: "backdated-yes", Kind: "auto", Type: "buy", Amount: 100, Price: 0.98,
		Shares: 102, Status: "filled", Reason: "auto", CreatedAt: startedAt,
	}); err != nil {
		t.Fatal(err)
	}
	minDays := math.Max(0, time.Since(startedAt).Hours()/24)
	dashboard, err := instance.Dashboard(ctx, paper.ID)
	maxDays := math.Max(0, time.Since(startedAt).Hours()/24)
	if err != nil {
		t.Fatal(err)
	}
	metrics := dashboard.Metrics
	if metrics.AutoTradeStartedAt == nil || !metrics.AutoTradeStartedAt.Equal(startedAt) {
		t.Fatalf("window %v: strategy must start at the filled automatic buy: %+v", window, metrics)
	}
	if metrics.AnnualizedDays < minDays || metrics.AnnualizedDays > maxDays {
		t.Fatalf("window %v: elapsed days = %v, want unrounded duration in [%v, %v]", window, metrics.AnnualizedDays, minDays, maxDays)
	}
	if metrics.TotalReturn <= 0 {
		t.Fatalf("window %v: the settled win must produce a positive return: %+v", window, metrics)
	}
	return metrics
}

// TestAnnualizedReturnScalesEveryPositiveWindow pins the formulas across short
// histories and the yearly boundary without rounding elapsed days.
func TestAnnualizedReturnScalesEveryPositiveWindow(t *testing.T) {
	for _, tc := range []struct {
		name   string
		window time.Duration
	}{
		{name: "five_days", window: 5 * 24 * time.Hour},
		{name: "five_minutes", window: 5 * time.Minute},
		{name: "thirty_seconds", window: 30 * time.Second},
		{name: "thirty_days", window: 30 * 24 * time.Hour},
		{name: "one_year", window: 365 * 24 * time.Hour},
		{name: "four_hundred_days", window: 400 * 24 * time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			metrics := annualizedWindow(t, tc.window)
			if metrics.AnnualizedDays <= 0 || metrics.AnnualizedReturn <= 0 {
				t.Fatalf("a positive strategy window and return must be annualized: %+v", metrics)
			}
			want := metrics.TotalReturn * 365 / metrics.AnnualizedDays
			if tc.window >= 365*24*time.Hour {
				want = math.Pow(1+metrics.TotalReturn, 365/metrics.AnnualizedDays) - 1
			}
			if math.IsNaN(metrics.AnnualizedReturn) || math.IsInf(metrics.AnnualizedReturn, 0) || math.Abs(metrics.AnnualizedReturn-want) > 1e-9 {
				t.Fatalf("annualized return = %v, want %v (%v over %v days)",
					metrics.AnnualizedReturn, want, metrics.TotalReturn, metrics.AnnualizedDays)
			}
		})
	}
}

func TestDashboardClampsFutureAnnualizedWindow(t *testing.T) {
	metrics := annualizedWindow(t, -time.Hour)
	if metrics.AnnualizedDays != 0 || metrics.AnnualizedReturn != 0 {
		t.Fatalf("a future automatic buy must report zero elapsed days and annualized return: %+v", metrics)
	}
}

// TestStopLossIsScopedToAccount pins the isolation rule: the stop-loss switch
// and ratio live in each account's own strategy block, so arming one account
// must neither arm another account nor sell a position it does not own.
func TestStopLossIsScopedToAccount(t *testing.T) {
	ctx := context.Background()
	provider := &fakeProvider{markets: map[string]market.Market{"one": binary("one", 0.98, 20000, 2)}}
	instance, _ := newTestEngine(t, provider, nil)
	armed := accountByMode(t, instance, engine.AccountModePaper)
	idle, err := createTestAccount(instance, ctx, "闲置模拟账户", engine.AccountModePaper, market.VenuePolymarket)
	if err != nil {
		t.Fatal(err)
	}
	for _, account := range []engine.Account{armed, idle} {
		if _, err := instance.PlaceOrder(ctx, account.ID, engine.OrderRequest{
			MarketID: "one", Outcome: "Yes", TokenID: "one-yes", Amount: 100,
		}); err != nil {
			t.Fatal(err)
		}
	}

	settings, err := instance.SettingsFor(ctx, armed.ID)
	if err != nil {
		t.Fatal(err)
	}
	settings.StopLossEnabled = true
	settings.StopLossRatio = 0.80
	if err := instance.UpdateAccountSettings(ctx, armed.ID, settings); err != nil {
		t.Fatal(err)
	}
	// Saving one account must leave the other account's block untouched, which
	// is what makes the switch follow the account instead of the installation.
	idleSettings, err := instance.SettingsFor(ctx, idle.ID)
	if err != nil {
		t.Fatal(err)
	}
	if idleSettings.StopLossEnabled || idleSettings.StopLossRatio != engine.DefaultStopLossRatio {
		t.Fatalf("另一账户的止损参数被改动: enabled=%v ratio=%v", idleSettings.StopLossEnabled, idleSettings.StopLossRatio)
	}
	armedSettings, err := instance.SettingsFor(ctx, armed.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !armedSettings.StopLossEnabled || armedSettings.StopLossRatio != 0.80 {
		t.Fatalf("当前账户的止损参数未保存: enabled=%v ratio=%v", armedSettings.StopLossEnabled, armedSettings.StopLossRatio)
	}

	drop := provider.markets["one"]
	drop.Outcomes[0].Price = 0.75
	drop.Outcomes[1].Price = 0.25
	provider.markets["one"] = drop
	if err := instance.Scan(ctx); err != nil {
		t.Fatal(err)
	}

	stopped, err := instance.Positions(ctx, armed.ID, "sold", "")
	if err != nil || stopped.Total != 1 {
		t.Fatalf("开启止损的账户没有卖出: total=%d err=%v", stopped.Total, err)
	}
	open, err := instance.Positions(ctx, idle.ID, "open", "")
	if err != nil || open.Total != 1 {
		t.Fatalf("未开启止损的账户被误卖: total=%d err=%v", open.Total, err)
	}
}

func TestLiveStopLossSellsThroughExecutor(t *testing.T) {
	ctx := context.Background()
	provider := &fakeProvider{markets: map[string]market.Market{"one": binary("one", 0.98, 20000, 2)}}
	live := &fakeLive{
		balance: 10000, allowance: 10000,
		fill:     engine.LiveFill{Shares: 100, Cost: 98.2, Price: 0.982, Fee: 0.1, Status: "matched"},
		sellFill: engine.LiveFill{Shares: 100, Cost: 74.9, Price: 0.75, Fee: 0.1, Status: "matched"},
	}
	instance, _ := newTestEngine(t, provider, live)
	account := accountByMode(t, instance, engine.AccountModeLive)
	position, err := instance.PlaceOrder(ctx, account.ID, engine.OrderRequest{
		MarketID: "one", Outcome: "Yes", TokenID: "one-yes", Amount: 100,
	})
	if err != nil {
		t.Fatal(err)
	}
	drop := provider.markets["one"]
	drop.Outcomes[0].Price = 0.75
	drop.Outcomes[1].Price = 0.25
	provider.markets["one"] = drop

	settings := instance.Settings()
	settings.StopLossEnabled = true
	settings.StopLossRatio = 0.80
	if err := instance.UpdateSettings(ctx, settings); err != nil {
		t.Fatal(err)
	}
	if err := instance.Scan(ctx); err != nil {
		t.Fatal(err)
	}
	sold, err := instance.Positions(ctx, account.ID, "sold", "")
	if err != nil || sold.Total != 1 {
		t.Fatalf("live stop-loss did not close the position: %+v err=%v", sold, err)
	}
	if sold.Items[0].ID != position.ID || sold.Items[0].RealizedPNL >= 0 {
		t.Fatalf("unexpected live stopped position: %+v", sold.Items[0])
	}
	orders, err := instance.Orders(ctx, account.ID, "all", 10, 0, "")
	if err != nil {
		t.Fatal(err)
	}
	var liveSell *engine.Order
	for i := range orders.Items {
		if orders.Items[i].Action == "stop" {
			liveSell = &orders.Items[i]
		}
	}
	if liveSell == nil || liveSell.Status != "filled" || liveSell.ExternalID != "fake-sell" {
		t.Fatalf("live stop-loss order was not finalized: %+v", orders.Items)
	}
	// The executor reports the gross notional (98.2 buy, 74.9 sell) and the
	// taker fee separately; the engine must fold it in exactly once, otherwise
	// the two booking paths (direct fill vs reconciliation) disagree by a fee.
	if math.Abs(position.Cost-98.3) > 1e-9 {
		t.Fatalf("live entry basis must include the fee once: %+v", position)
	}
	if math.Abs(liveSell.Amount-74.8) > 1e-9 {
		t.Fatalf("live exit proceeds must net the fee once: %+v", liveSell)
	}
}

func TestUnknownLiveStopLossIsReconciled(t *testing.T) {
	ctx := context.Background()
	provider := &fakeProvider{markets: map[string]market.Market{"one": binary("one", 0.98, 20000, 2)}}
	live := &fakeLive{
		balance: 10000, allowance: 10000,
		fill:     engine.LiveFill{Shares: 100, Cost: 98.2, Price: 0.982, Fee: 0.1, Status: "matched"},
		sellFill: engine.LiveFill{OrderID: "pending-sell", Status: "unknown"},
		sellErr:  errors.New("timeout"),
	}
	instance, _ := newTestEngine(t, provider, live)
	account := accountByMode(t, instance, engine.AccountModeLive)
	if _, err := instance.UpdateAccount(ctx, account.ID, nil, boolPointer(true), nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := instance.PlaceOrder(ctx, account.ID, engine.OrderRequest{
		MarketID: "one", Outcome: "Yes", TokenID: "one-yes", Amount: 100,
	}); err != nil {
		t.Fatal(err)
	}
	drop := provider.markets["one"]
	drop.Outcomes[0].Price = 0.75
	drop.Outcomes[1].Price = 0.25
	provider.markets["one"] = drop
	settings := instance.Settings()
	settings.StopLossEnabled = true
	settings.StopLossRatio = 0.80
	if err := instance.UpdateSettings(ctx, settings); err != nil {
		t.Fatal(err)
	}
	if err := instance.Scan(ctx); err != nil {
		t.Fatal(err)
	}
	unresolved, err := instance.Orders(ctx, account.ID, "unresolved", 10, 0, "")
	if err != nil || unresolved.Total != 1 || unresolved.Items[0].Action != "stop" {
		t.Fatalf("unknown sell was not persisted: %+v err=%v", unresolved, err)
	}

	live.sellErr = nil
	live.lookup = map[string]engine.LiveFill{
		"pending-sell": {OrderID: "pending-sell", Shares: 100, Cost: 74.9, Price: 0.75, Fee: 0.1, Status: "matched"},
	}
	if err := instance.ScanOnly(ctx); err != nil {
		t.Fatal(err)
	}
	sold, err := instance.Positions(ctx, account.ID, "sold", "")
	if err != nil || sold.Total != 1 {
		t.Fatalf("reconciliation did not close the position: %+v err=%v", sold, err)
	}
	orders, err := instance.Orders(ctx, account.ID, "all", 10, 0, "")
	if err != nil {
		t.Fatal(err)
	}
	var sell *engine.Order
	for i := range orders.Items {
		if orders.Items[i].Action == "stop" {
			sell = &orders.Items[i]
		}
	}
	if sell == nil || sell.Status != "filled" || math.Abs(sell.Amount-(74.9-0.1)) > 1e-9 {
		t.Fatalf("sell reconciliation did not net the fee: %+v", orders.Items)
	}
}

// Predict.fun books are routinely thinner than Polymarket's, so the liquidity
// floor is per venue: one global number would either hide every Predict.fun row
// or let Polymarket noise through.
func TestVenueMinLiquidityOverridesGlobalFloor(t *testing.T) {
	ctx := context.Background()
	registry := venue.NewRegistry()
	addVenue(t, registry, market.VenuePolymarket, &fakeProvider{markets: map[string]market.Market{
		"pm": binary("pm", 0.97, 5000, 3),
	}}, nil)
	addVenue(t, registry, market.VenuePredictFun, &fakeProvider{
		venue: market.VenuePredictFun, markets: map[string]market.Market{"pf": binary("pf", 0.96, 5000, 2)},
	}, nil)
	instance, _ := newTestEngineWithRegistry(t, registry)
	settings := instance.Settings()
	settings.MinPrice = 0.10
	settings.MaxPrice = 0.99
	// The global floor hides both fixtures; the Predict.fun override admits its own.
	settings.MinLiquidity = 10000
	if err := instance.UpdateSettings(ctx, settings); err != nil {
		t.Fatal(err)
	}
	enableVenue(t, instance, market.VenuePredictFun, engine.VenueSettings{MinLiquidity: 100})

	if err := instance.ScanOnly(ctx); err != nil {
		t.Fatal(err)
	}
	list := instance.Opportunities()
	if list.Total != 1 || list.Items[0].Venue != market.VenuePredictFun {
		t.Fatalf("only the venue with a lower floor may pass: %+v", list.Items)
	}

	// The override must be per venue, not a global rewrite.
	full := instance.Settings()
	if full.MinLiquidity != 10000 {
		t.Fatalf("global floor must stay 10000, got %v", full.MinLiquidity)
	}
	if got := full.For(market.VenuePolymarket).MinLiquidity; got != 10000 {
		t.Fatalf("polymarket must inherit the global floor, got %v", got)
	}
	if got := full.For(market.VenuePredictFun).MinLiquidity; got != 100 {
		t.Fatalf("predictfun must use its own floor, got %v", got)
	}
}

func TestScopedScanKeepsOtherVenueRows(t *testing.T) {
	ctx := context.Background()
	registry := venue.NewRegistry()
	addVenue(t, registry, market.VenuePolymarket, &fakeProvider{markets: map[string]market.Market{
		"pm": binary("pm", 0.97, 20000, 3),
	}}, nil)
	addVenue(t, registry, market.VenuePredictFun, &fakeProvider{
		venue: market.VenuePredictFun, markets: map[string]market.Market{"pf": binary("pf", 0.96, 20000, 2)},
	}, nil)
	instance, _ := newTestEngineWithRegistry(t, registry)
	// Widen the default 0.95–0.99 window so both fixtures are candidates.
	settings := instance.Settings()
	settings.MinPrice = 0.10
	settings.MaxPrice = 0.99
	if err := instance.UpdateSettings(ctx, settings); err != nil {
		t.Fatal(err)
	}
	enableVenue(t, instance, market.VenuePredictFun, engine.VenueSettings{})

	if err := instance.ScanOnly(ctx); err != nil {
		t.Fatal(err)
	}
	full := instance.Opportunities()
	if full.Total != 2 {
		t.Fatalf("a full scan must hold both venues: %+v", full.Items)
	}

	// A venue-scoped scan (the radar chip, a per-venue scan button) must not
	// empty the other venue's rows: that is exactly the table the operator is
	// looking at when they click the chip.
	if _, err := instance.ManualScan(ctx, 0, false, market.VenuePredictFun); err != nil {
		t.Fatal(err)
	}
	scoped := instance.Opportunities()
	if scoped.Total != 2 {
		t.Fatalf("a scoped scan dropped rows from other venues: %+v", scoped.Items)
	}
	seen := map[market.Venue]bool{}
	for _, item := range scoped.Items {
		seen[item.EffectiveVenue()] = true
	}
	if !seen[market.VenuePolymarket] || !seen[market.VenuePredictFun] {
		t.Fatalf("scoped radar must still report both venues: %+v", scoped.Items)
	}
	if len(scoped.Venues) != 2 {
		t.Fatalf("radar must report every venue it holds, got %v", scoped.Venues)
	}

	// A full scan replaces the radar outright.
	if err := instance.ScanOnly(ctx); err != nil {
		t.Fatal(err)
	}
	if got := instance.Opportunities(); got.Total != 2 {
		t.Fatalf("a full scan must replace the radar: %+v", got.Items)
	}
}

func TestPaperBuyBooksFeeAndReportsIt(t *testing.T) {
	provider := &fakeProvider{markets: map[string]market.Market{"one": binary("one", 0.98, 20000, 2)}}
	instance, _ := newTestEngine(t, provider, nil)
	paper := accountByMode(t, instance, engine.AccountModePaper)
	settings := instance.Settings()
	if settings.FeeBPS <= 0 {
		t.Fatalf("paper accounts must charge a fee by default, got %+v", settings)
	}
	position, err := instance.PlaceOrder(context.Background(), paper.ID, engine.OrderRequest{
		MarketID: "one", Outcome: "Yes", TokenID: "one-yes", Amount: 100,
	})
	if err != nil {
		t.Fatal(err)
	}
	wantFee := 100 * settings.FeeBPS / 10000
	if math.Abs(position.Fee-wantFee) > 1e-9 {
		t.Fatalf("position fee = %v, want %v", position.Fee, wantFee)
	}
	if math.Abs(position.Cost-(100+wantFee)) > 1e-9 {
		t.Fatalf("fee was not added to cost: %+v", position)
	}
	if math.Abs(position.EntryPrice-0.98196) > 1e-9 {
		t.Fatalf("entry price must stay the execution price: %+v", position)
	}
	orders, err := instance.Orders(context.Background(), paper.ID, "all", 10, 0, "")
	if err != nil {
		t.Fatal(err)
	}
	if orders.Total != 1 || math.Abs(orders.Items[0].Fee-wantFee) > 1e-9 {
		t.Fatalf("order fee was not recorded: %+v", orders.Items)
	}
	if math.Abs(orders.Items[0].Amount-position.Cost) > 1e-9 {
		t.Fatalf("a filled order amount should be the cash spent: %+v", orders.Items[0])
	}
	dashboard, err := instance.Dashboard(context.Background(), paper.ID)
	if err != nil {
		t.Fatal(err)
	}
	if math.Abs(dashboard.Metrics.FeesPaid-wantFee) > 1e-9 {
		t.Fatalf("dashboard fees_paid = %v, want %v", dashboard.Metrics.FeesPaid, wantFee)
	}
}

func TestUpdateSettingsForcesFeeModelVersion(t *testing.T) {
	instance, _ := newTestEngine(t, &fakeProvider{markets: map[string]market.Market{}}, nil)
	settings := instance.Settings()
	settings.FeeModelVersion = 0
	settings.FeeBPS = 0
	if err := instance.UpdateSettings(context.Background(), settings); err != nil {
		t.Fatal(err)
	}
	stored := instance.Settings()
	if stored.FeeModelVersion != engine.FeeModelVersion {
		t.Fatalf("fee model version must be server managed: %+v", stored)
	}
	if stored.FeeBPS != 0 {
		t.Fatalf("an explicit zero fee must be kept: %+v", stored)
	}
}

func TestPaperOrderRiskAndSlippageRejection(t *testing.T) {
	provider := &fakeProvider{markets: map[string]market.Market{
		"at-max": binary("at-max", 0.99, 20000, 2),
	}}
	instance, _ := newTestEngine(t, provider, nil)
	paper := accountByMode(t, instance, engine.AccountModePaper)
	_, err := instance.PlaceOrder(context.Background(), paper.ID, engine.OrderRequest{
		MarketID: "at-max", Outcome: "Yes", TokenID: "at-max-yes", Amount: 100,
	})
	if !errors.Is(err, engine.ErrInvalidOrder) {
		t.Fatalf("expected slippage rejection, got %v", err)
	}
	orders, err := instance.Orders(context.Background(), paper.ID, "all", 10, 0, "")
	if err != nil || orders.Total != 1 || orders.Items[0].Status != "rejected" {
		t.Fatalf("rejection was not logged: %+v, %v", orders, err)
	}
}

func TestAutoPaperTradeHonorsExposureAndDoesNotDuplicate(t *testing.T) {
	provider := &fakeProvider{markets: map[string]market.Market{
		"one": nearClose(binary("one", 0.98, 20000, 2), 10*time.Minute),
		"two": nearClose(binary("two", 0.97, 20000, 3), 11*time.Minute),
	}}
	instance, _ := newTestEngine(t, provider, nil)
	paper := accountByMode(t, instance, engine.AccountModePaper)
	if _, err := instance.UpdateAccount(context.Background(), paper.ID, nil, boolPointer(true), nil, nil); err != nil {
		t.Fatal(err)
	}
	settings := instance.Settings()
	// The caps are ordered (single market must not exceed the total), so both
	// have to move for the total cap to be the binding one.
	settings.MaxPosition = 140
	settings.MaxExposure = 150
	if err := instance.UpdateSettings(context.Background(), settings); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := instance.Scan(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	positions, err := instance.Positions(context.Background(), paper.ID, "open", "")
	if err != nil {
		t.Fatal(err)
	}
	if positions.Total != 1 {
		t.Fatalf("expected exactly one capped position, got %+v", positions.Items)
	}
}

// One election or one game lists many markets that all settle on the same
// outcome. Filling every one of them inside a single entry window is one
// correlated bet, so the per-event cap has to bind before the total cap does.
func TestAutoPaperTradeCapsExposurePerEvent(t *testing.T) {
	shared := func(id string, price float64) market.Market {
		item := nearClose(binary(id, price, 20000, 2), 10*time.Minute)
		item.EventID = "event-nz"
		return item
	}
	other := nearClose(binary("other", 0.98, 20000, 2), 10*time.Minute)
	other.EventID = "event-other"
	provider := &fakeProvider{markets: map[string]market.Market{
		"a":     shared("a", 0.98),
		"b":     shared("b", 0.97),
		"c":     shared("c", 0.96),
		"other": other,
	}}
	instance, _ := newTestEngine(t, provider, nil)
	paper := accountByMode(t, instance, engine.AccountModePaper)
	if _, err := instance.UpdateAccount(context.Background(), paper.ID, nil, boolPointer(true), nil, nil); err != nil {
		t.Fatal(err)
	}
	settings := instance.Settings()
	settings.MaxEventExposure = 150
	if err := instance.UpdateSettings(context.Background(), settings); err != nil {
		t.Fatal(err)
	}
	if err := instance.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	positions, err := instance.Positions(context.Background(), paper.ID, "open", "")
	if err != nil {
		t.Fatal(err)
	}
	perEvent := map[string]int{}
	for _, position := range positions.Items {
		perEvent[position.EventID]++
	}
	if perEvent["event-nz"] != 1 || perEvent["event-other"] != 1 || positions.Total != 2 {
		t.Fatalf("expected one entry per event, got %+v", positions.Items)
	}
}

func TestAutoTradeWithInsufficientCashSkipsWithoutSpam(t *testing.T) {
	provider := &fakeProvider{markets: map[string]market.Market{
		"one": nearClose(binary("one", 0.98, 20000, 2), 10*time.Minute),
		"two": nearClose(binary("two", 0.97, 20000, 3), 11*time.Minute),
	}}
	instance, repository := newTestEngine(t, provider, nil)
	paper := accountByMode(t, instance, engine.AccountModePaper)
	if _, err := instance.UpdateAccount(context.Background(), paper.ID, nil, boolPointer(true), nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := repository.UpdateAccountBaseline(context.Background(), paper.ID, 50); err != nil {
		t.Fatal(err)
	}
	settings := instance.Settings()
	settings.OrderSize = 100
	settings.MaxPosition = 250
	settings.MaxExposure = 1000
	if err := instance.UpdateSettings(context.Background(), settings); err != nil {
		t.Fatal(err)
	}
	if err := instance.Scan(context.Background()); err != nil {
		t.Fatalf("insufficient cash must not fail the scan: %v", err)
	}
	positions, _ := instance.Positions(context.Background(), paper.ID, "open", "")
	if positions.Total != 0 {
		t.Fatalf("expected no positions without cash, got %+v", positions.Items)
	}
	orders, _ := instance.Orders(context.Background(), paper.ID, "all", 10, 0, "")
	if orders.Total != 0 {
		t.Fatalf("automatic cash rejection should be skipped before logging: %+v", orders.Items)
	}
}

func TestAutoTradeWaitsForEntryWindow(t *testing.T) {
	provider := &fakeProvider{markets: map[string]market.Market{
		"soon": nearClose(binary("soon", 0.98, 20000, 2), 30*time.Minute),
	}}
	instance, _ := newTestEngine(t, provider, nil)
	paper := accountByMode(t, instance, engine.AccountModePaper)
	if _, err := instance.UpdateAccount(context.Background(), paper.ID, nil, boolPointer(true), nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := instance.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	positions, err := instance.Positions(context.Background(), paper.ID, "open", "")
	if err != nil {
		t.Fatal(err)
	}
	if positions.Total != 0 {
		t.Fatalf("auto trade must wait until the 20-minute window: %+v", positions.Items)
	}

	item := provider.markets["soon"]
	item.EndDate = time.Now().UTC().Add(10 * time.Minute)
	provider.markets["soon"] = item
	if err := instance.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	positions, err = instance.Positions(context.Background(), paper.ID, "open", "")
	if err != nil {
		t.Fatal(err)
	}
	if positions.Total != 1 {
		t.Fatalf("auto trade should enter inside the window: %+v", positions.Items)
	}
}

func TestAutoTradeUsesShorterSportsEntryWindow(t *testing.T) {
	item := nearClose(binary("sports-future", 0.98, 20000, 2), 10*time.Minute)
	item.Tags = []market.Tag{{ID: "sports", Label: "Sports", Slug: "sports"}}
	provider := &fakeProvider{markets: map[string]market.Market{"sports-future": item}}
	instance, _ := newTestEngine(t, provider, nil)
	paper := accountByMode(t, instance, engine.AccountModePaper)
	if _, err := instance.UpdateAccount(context.Background(), paper.ID, nil, boolPointer(true), nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := instance.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	positions, err := instance.Positions(context.Background(), paper.ID, "open", "")
	if err != nil {
		t.Fatal(err)
	}
	if positions.Total != 0 {
		t.Fatalf("sports markets must wait until the 5-minute window: %+v", positions.Items)
	}

	item.EndDate = time.Now().UTC().Add(4 * time.Minute)
	provider.markets["sports-future"] = item
	if err := instance.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	positions, err = instance.Positions(context.Background(), paper.ID, "open", "")
	if err != nil {
		t.Fatal(err)
	}
	if positions.Total != 1 {
		t.Fatalf("sports markets should enter inside their 5-minute window: %+v", positions.Items)
	}
}

func TestAutoTradeUsesCryptoEntryWindowSeconds(t *testing.T) {
	item := nearClose(binary("crypto-hourly", 0.98, 20000, 2), 5*time.Minute)
	item.Tags = []market.Tag{{ID: "crypto", Label: "Crypto", Slug: "crypto"}}
	provider := &fakeProvider{markets: map[string]market.Market{"crypto-hourly": item}}
	instance, _ := newTestEngine(t, provider, nil)
	paper := accountByMode(t, instance, engine.AccountModePaper)
	if _, err := instance.UpdateAccount(context.Background(), paper.ID, nil, boolPointer(true), nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := instance.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	positions, err := instance.Positions(context.Background(), paper.ID, "open", "")
	if err != nil {
		t.Fatal(err)
	}
	if positions.Total != 0 {
		t.Fatalf("crypto markets must wait until the 60-second window: %+v", positions.Items)
	}

	// Five minutes is inside the 20-minute generic window but far outside the
	// crypto window, so only the seconds gate keeps this row out.
	item.EndDate = time.Now().UTC().Add(30 * time.Second)
	provider.markets["crypto-hourly"] = item
	if err := instance.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	positions, err = instance.Positions(context.Background(), paper.ID, "open", "")
	if err != nil {
		t.Fatal(err)
	}
	if positions.Total != 1 {
		t.Fatalf("crypto markets should enter inside their 60-second window: %+v", positions.Items)
	}
}

func TestAutoTradeMarksMarketAsOrdered(t *testing.T) {
	provider := &fakeProvider{markets: map[string]market.Market{
		// Both outcomes are inside the configured price range, so only the
		// per-market mark prevents a second automatic entry.
		"two-sided": nearClose(binary("two-sided", 0.60, 20000, 2), 10*time.Minute),
	}}
	instance, _ := newTestEngine(t, provider, nil)
	paper := accountByMode(t, instance, engine.AccountModePaper)
	if _, err := instance.UpdateAccount(context.Background(), paper.ID, nil, boolPointer(true), nil, nil); err != nil {
		t.Fatal(err)
	}
	settings := instance.Settings()
	settings.MinPrice = 0.40
	settings.MaxPrice = 0.99
	if err := instance.UpdateSettings(context.Background(), settings); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := instance.Scan(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	positions, err := instance.Positions(context.Background(), paper.ID, "all", "")
	if err != nil {
		t.Fatal(err)
	}
	if positions.Total != 1 {
		t.Fatalf("a market must only be auto-ordered once: %+v", positions.Items)
	}
	orders, err := instance.Orders(context.Background(), paper.ID, "filled", 10, 0, "")
	if err != nil {
		t.Fatal(err)
	}
	if orders.Total != 1 {
		t.Fatalf("expected exactly one filled automatic order, got %+v", orders.Items)
	}
}

func TestAutoTradeDoesNotReenterSettledMarket(t *testing.T) {
	provider := &fakeProvider{markets: map[string]market.Market{
		"one": nearClose(binary("one", 0.98, 20000, 2), 10*time.Minute),
	}}
	instance, _ := newTestEngine(t, provider, nil)
	paper := accountByMode(t, instance, engine.AccountModePaper)
	if _, err := instance.UpdateAccount(context.Background(), paper.ID, nil, boolPointer(true), nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := instance.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}

	item := provider.markets["one"]
	item.Closed = true
	item.Active = false
	item.ResolutionStatus = "resolved"
	item.Outcomes[0].Price = 1
	item.Outcomes[1].Price = 0
	provider.markets["one"] = item
	if err := instance.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}

	// Simulate the upstream listing the same market as an open opportunity
	// again. The settled position must still block a second automatic entry.
	item.Closed = false
	item.Active = true
	item.ResolutionStatus = ""
	item.Outcomes[0].Price = 0.98
	item.Outcomes[1].Price = 0.02
	item.EndDate = time.Now().UTC().Add(10 * time.Minute)
	provider.markets["one"] = item
	if err := instance.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}

	open, err := instance.Positions(context.Background(), paper.ID, "open", "")
	if err != nil {
		t.Fatal(err)
	}
	if open.Total != 0 {
		t.Fatalf("a settled market must not be re-entered: %+v", open.Items)
	}
	won, err := instance.Positions(context.Background(), paper.ID, "won", "")
	if err != nil {
		t.Fatal(err)
	}
	if won.Total != 1 {
		t.Fatalf("expected the original settled position to remain: %+v", won.Items)
	}
	filled, err := instance.Orders(context.Background(), paper.ID, "filled", 10, 0, "")
	if err != nil {
		t.Fatal(err)
	}
	if filled.Total != 1 {
		t.Fatalf("expected exactly one filled order, got %+v", filled.Items)
	}
}

func TestUpstreamFailureKeepsPositionsOpen(t *testing.T) {
	provider := &fakeProvider{markets: map[string]market.Market{"one": binary("one", 0.98, 20000, 2)}}
	instance, _ := newTestEngine(t, provider, nil)
	paper := accountByMode(t, instance, engine.AccountModePaper)
	_, err := instance.PlaceOrder(context.Background(), paper.ID, engine.OrderRequest{MarketID: "one", Outcome: "Yes", TokenID: "one-yes", Amount: 100})
	if err != nil {
		t.Fatal(err)
	}
	provider.err = errors.New("offline")
	if err := instance.Scan(context.Background()); !errors.Is(err, engine.ErrUpstream) {
		t.Fatalf("expected upstream error, got %v", err)
	}
	positions, _ := instance.Positions(context.Background(), paper.ID, "open", "")
	if positions.Total != 1 {
		t.Fatal("an upstream failure must not close positions")
	}
}

func TestLiveOrderRefusedWithoutCredentials(t *testing.T) {
	provider := &fakeProvider{markets: map[string]market.Market{
		"one": binary("one", 0.98, 20000, 2),
	}}
	instance, _ := newTestEngine(t, provider, nil)
	liveAccount := accountByMode(t, instance, engine.AccountModeLive)
	_, err := instance.PlaceOrder(context.Background(), liveAccount.ID, engine.OrderRequest{
		MarketID: "one", Outcome: "Yes", TokenID: "one-yes", Amount: 100,
	})
	if !errors.Is(err, engine.ErrVenueReadOnly) && !errors.Is(err, engine.ErrVenueNotConfigured) {
		t.Fatalf("expected the venue to refuse live orders, got %v", err)
	}
	orders, err := instance.Orders(context.Background(), liveAccount.ID, "all", 10, 0, "")
	if err != nil || orders.Total != 1 || orders.Items[0].Status != "rejected" {
		t.Fatalf("live rejection was not logged: %+v, %v", orders, err)
	}
}

func TestLiveOrderRecordsExchangeFill(t *testing.T) {
	provider := &fakeProvider{markets: map[string]market.Market{
		"one": binary("one", 0.98, 20000, 2),
	}}
	executor := &fakeLive{
		balance: 1000,
		fill: engine.LiveFill{
			OrderID: "clob-order-1", Shares: 101.5, Cost: 99.5, Price: 0.9803, Status: "matched",
		},
	}
	instance, _ := newTestEngine(t, provider, executor)
	liveAccount := accountByMode(t, instance, engine.AccountModeLive)
	position, err := instance.PlaceOrder(context.Background(), liveAccount.ID, engine.OrderRequest{
		MarketID: "one", Outcome: "Yes", TokenID: "one-yes", Amount: 100,
	})
	if err != nil {
		t.Fatal(err)
	}
	if position.AccountID != liveAccount.ID || math.Abs(position.Shares-101.5) > 1e-9 {
		t.Fatalf("unexpected live position: %+v", position)
	}
	orders, err := instance.Orders(context.Background(), liveAccount.ID, "all", 10, 0, "")
	if err != nil || orders.Total != 1 || orders.Items[0].ExternalID != "clob-order-1" {
		t.Fatalf("live fill was not logged: %+v, %v", orders, err)
	}
	dashboard, err := instance.Dashboard(context.Background(), liveAccount.ID)
	if err != nil {
		t.Fatal(err)
	}
	if dashboard.Metrics.WalletCash != 1000 || dashboard.Metrics.OpenPositions != 1 || dashboard.Metrics.Cash <= 0 {
		t.Fatalf("unexpected live metrics: %+v", dashboard.Metrics)
	}
}

// TestLiveOrderRefusesProtocolV2Market guards the Protocol V2 boundary: when
// the executor cannot sign ExchangeV3 orders, the engine must refuse before
// signing anything rather than submit a CTF-signed order.
func TestLiveOrderRefusesProtocolV2Market(t *testing.T) {
	item := binary("v2", 0.98, 20000, 2)
	item.Version = "v2"
	provider := &fakeProvider{markets: map[string]market.Market{"v2": item}}
	executor := &fakeLive{
		balance: 1000,
		fill:    engine.LiveFill{OrderID: "must-not-submit", Shares: 1, Cost: 1, Price: 0.98},
	}
	instance, _ := newTestEngine(t, provider, executor)
	liveAccount := accountByMode(t, instance, engine.AccountModeLive)
	_, err := instance.PlaceOrder(context.Background(), liveAccount.ID, engine.OrderRequest{
		MarketID: "v2", Outcome: "Yes", TokenID: "v2-yes", Amount: 100,
	})
	if err == nil || !strings.Contains(err.Error(), "Protocol V2") {
		t.Fatalf("a Protocol V2 market must be refused before signing: %v", err)
	}
	orders, orderErr := instance.Orders(context.Background(), liveAccount.ID, "all", 10, 0, "")
	if orderErr != nil || orders.Total != 1 || orders.Items[0].Status != "rejected" {
		t.Fatalf("the refusal must be recorded as a rejected order: %+v, %v", orders, orderErr)
	}
	if executor.protocolBuys != 0 {
		t.Fatalf("an unsupported V2 market must not reach the versioned signer: %d", executor.protocolBuys)
	}
}

// TestLiveOrderSignsProtocolV2Market is the positive half: with a Protocol
// executor, a v2 market is routed through BuyProtocol and the position keeps
// the version so the eventual stop-loss sells with the same domain.
func TestLiveOrderSignsProtocolV2Market(t *testing.T) {
	item := binary("v2", 0.98, 20000, 2)
	item.Version = "v2"
	provider := &fakeProvider{markets: map[string]market.Market{"v2": item}}
	executor := &fakeLive{
		balance:    1000,
		protocolV2: true,
		fill:       engine.LiveFill{OrderID: "v2-order", Shares: 1, Cost: 1, Price: 0.98},
	}
	instance, _ := newTestEngine(t, provider, executor)
	liveAccount := accountByMode(t, instance, engine.AccountModeLive)
	position, err := instance.PlaceOrder(context.Background(), liveAccount.ID, engine.OrderRequest{
		MarketID: "v2", Outcome: "Yes", TokenID: "v2-yes", Amount: 100,
	})
	if err != nil {
		t.Fatal(err)
	}
	if executor.protocolBuys != 1 {
		t.Fatalf("a supported V2 market must use the versioned buyer, got %d", executor.protocolBuys)
	}
	if position.ProtocolVersion != "v2" || position.TokenID != "v2-yes" {
		t.Fatalf("the position must keep the signing version: %+v", position)
	}
	positions, err := instance.Positions(context.Background(), liveAccount.ID, "open", "")
	if err != nil || positions.Total != 1 || positions.Items[0].ProtocolVersion != "v2" {
		t.Fatalf("protocol version was not persisted: %+v, %v", positions, err)
	}
}

// TestOrderRefusesPausedOrderBook covers acceptingOrders: a market can stay
// active and unclosed while its book is paused, and only the acceptingOrders
// flag says so.
func TestOrderRefusesPausedOrderBook(t *testing.T) {
	item := binary("paused", 0.98, 20000, 2)
	paused := false
	item.AcceptingOrders = &paused
	provider := &fakeProvider{markets: map[string]market.Market{"paused": item}}
	instance, _ := newTestEngine(t, provider, nil)
	paper := accountByMode(t, instance, engine.AccountModePaper)
	_, err := instance.PlaceOrder(context.Background(), paper.ID, engine.OrderRequest{
		MarketID: "paused", Outcome: "Yes", TokenID: "paused-yes", Amount: 100,
	})
	if err == nil || !strings.Contains(err.Error(), "暂停") {
		t.Fatalf("a paused order book must be refused: %v", err)
	}
}

func TestPaperBaselineIsStableAcrossSettingsChanges(t *testing.T) {
	provider := &fakeProvider{markets: map[string]market.Market{"one": binary("one", 0.98, 20000, 2)}}
	instance, _ := newTestEngine(t, provider, nil)
	paper := accountByMode(t, instance, engine.AccountModePaper)
	if _, err := instance.PlaceOrder(context.Background(), paper.ID, engine.OrderRequest{
		MarketID: "one", Outcome: "Yes", TokenID: "one-yes", Amount: 100,
	}); err != nil {
		t.Fatal(err)
	}
	before, err := instance.Dashboard(context.Background(), paper.ID)
	if err != nil {
		t.Fatal(err)
	}
	if before.Metrics.InitialBankroll != testPaperBankroll {
		t.Fatalf("seeded paper baseline = %v, want %v", before.Metrics.InitialBankroll, testPaperBankroll)
	}
	settings := instance.Settings()
	settings.OrderSize = 150
	settings.MaxPosition = 300
	if err := instance.UpdateSettings(context.Background(), settings); err != nil {
		t.Fatal(err)
	}
	after, err := instance.Dashboard(context.Background(), paper.ID)
	if err != nil {
		t.Fatal(err)
	}
	if math.Abs(after.Metrics.Cash-before.Metrics.Cash) > 1e-9 {
		t.Fatalf("changing strategy settings rewrote an existing paper account: before=%+v after=%+v", before.Metrics, after.Metrics)
	}
	if math.Abs(after.Metrics.InitialBankroll-before.Metrics.InitialBankroll) > 1e-9 {
		t.Fatalf("paper baseline changed: before=%v after=%v", before.Metrics.InitialBankroll, after.Metrics.InitialBankroll)
	}
}

func TestSplitSettlementUsesSplitStatusAndManualKind(t *testing.T) {
	provider := &fakeProvider{markets: map[string]market.Market{"one": binary("one", 0.98, 20000, 2)}}
	instance, _ := newTestEngine(t, provider, nil)
	paper := accountByMode(t, instance, engine.AccountModePaper)
	if _, err := instance.PlaceOrder(context.Background(), paper.ID, engine.OrderRequest{
		MarketID: "one", Outcome: "Yes", TokenID: "one-yes", Amount: 100,
	}); err != nil {
		t.Fatal(err)
	}
	item := provider.markets["one"]
	item.Closed = true
	item.Active = false
	item.ResolutionStatus = "resolved"
	item.Outcomes[0].Price = 0.5
	item.Outcomes[1].Price = 0.5
	provider.markets["one"] = item
	if err := instance.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	positions, err := instance.Positions(context.Background(), paper.ID, "all", "")
	if err != nil {
		t.Fatal(err)
	}
	if positions.Total != 1 || positions.Items[0].Status != "split" {
		t.Fatalf("expected split position, got %+v", positions.Items)
	}
	dashboard, err := instance.Dashboard(context.Background(), paper.ID)
	if err != nil {
		t.Fatal(err)
	}
	if dashboard.Metrics.SplitPositions != 1 || dashboard.Metrics.SettledPositions != 1 || dashboard.Metrics.WinRate != 0 {
		t.Fatalf("unexpected split metrics: %+v", dashboard.Metrics)
	}
	orders, err := instance.Orders(context.Background(), paper.ID, "settled", 10, 0, "")
	if err != nil {
		t.Fatal(err)
	}
	if orders.Total != 1 || orders.Items[0].Kind != "manual" {
		t.Fatalf("settlement must retain the original order kind: %+v", orders.Items)
	}
}

func TestScanOnlyDoesNotAutoTrade(t *testing.T) {
	provider := &fakeProvider{markets: map[string]market.Market{"one": nearClose(binary("one", 0.98, 20000, 2), 10*time.Minute)}}
	instance, _ := newTestEngine(t, provider, nil)
	paper := accountByMode(t, instance, engine.AccountModePaper)
	if _, err := instance.UpdateAccount(context.Background(), paper.ID, nil, boolPointer(true), nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := instance.ScanOnly(context.Background()); err != nil {
		t.Fatal(err)
	}
	positions, err := instance.Positions(context.Background(), paper.ID, "open", "")
	if err != nil {
		t.Fatal(err)
	}
	if positions.Total != 0 {
		t.Fatalf("scan-only must not place orders: %+v", positions.Items)
	}
	if err := instance.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	positions, err = instance.Positions(context.Background(), paper.ID, "open", "")
	if err != nil {
		t.Fatal(err)
	}
	if positions.Total != 1 {
		t.Fatalf("full scan should auto-trade: %+v", positions.Items)
	}
}

func TestManualScanAutoTradesSelectedAccountAndSkipsHeld(t *testing.T) {
	provider := &fakeProvider{markets: map[string]market.Market{
		"held":  nearClose(binary("held", 0.98, 20000, 2), 10*time.Minute),
		"fresh": nearClose(binary("fresh", 0.98, 20000, 2), 10*time.Minute),
	}}
	instance, _ := newTestEngine(t, provider, nil)
	focused := accountByMode(t, instance, engine.AccountModePaper)
	other, err := createTestAccount(instance, context.Background(), "other paper", engine.AccountModePaper, market.VenuePolymarket)
	if err != nil {
		t.Fatal(err)
	}
	// The focused account already holds one of the two markets. Its AutoTrade
	// switch stays off: an explicit manual scan is the user's consent for this
	// one pass and must not leak into other accounts.
	if _, err := instance.PlaceOrder(context.Background(), focused.ID, engine.OrderRequest{
		MarketID: "held", Outcome: "Yes", TokenID: "held-yes", Amount: 50,
	}); err != nil {
		t.Fatal(err)
	}
	summary, err := instance.ManualScan(context.Background(), focused.ID, true, "")
	if err != nil {
		t.Fatal(err)
	}
	if summary.AccountID != focused.ID || !summary.Execute || summary.OrdersPlaced != 1 || summary.SkippedHeld != 1 {
		t.Fatalf("unexpected manual scan summary: %+v", summary)
	}
	positions, err := instance.Positions(context.Background(), focused.ID, "all", "")
	if err != nil {
		t.Fatal(err)
	}
	if positions.Total != 2 {
		t.Fatalf("manual scan should add exactly one position: %+v", positions.Items)
	}
	otherPositions, err := instance.Positions(context.Background(), other.ID, "open", "")
	if err != nil {
		t.Fatal(err)
	}
	if otherPositions.Total != 0 {
		t.Fatalf("manual scan leaked into another account: %+v", otherPositions.Items)
	}
	// Re-running must skip both markets instead of stacking another entry.
	summary, err = instance.ManualScan(context.Background(), focused.ID, true, "")
	if err != nil {
		t.Fatal(err)
	}
	if summary.OrdersPlaced != 0 || summary.SkippedHeld != 2 {
		t.Fatalf("repeat scan should skip held markets: %+v", summary)
	}
}

func TestOrdersTotalAndStatusFilter(t *testing.T) {
	provider := &fakeProvider{markets: map[string]market.Market{"one": binary("one", 0.98, 20000, 2)}}
	instance, _ := newTestEngine(t, provider, nil)
	paper := accountByMode(t, instance, engine.AccountModePaper)
	for i := 0; i < 3; i++ {
		if _, err := instance.PlaceOrder(context.Background(), paper.ID, engine.OrderRequest{
			MarketID: "one", Outcome: "Yes", TokenID: "one-yes", Amount: 50,
		}); err != nil {
			t.Fatal(err)
		}
	}
	orders, err := instance.Orders(context.Background(), paper.ID, "all", 2, 0, "")
	if err != nil {
		t.Fatal(err)
	}
	if orders.Total != 3 || len(orders.Items) != 2 {
		t.Fatalf("expected total 3 and two rows, got total=%d rows=%d", orders.Total, len(orders.Items))
	}
	filled, err := instance.Orders(context.Background(), paper.ID, "filled", 10, 0, "")
	if err != nil {
		t.Fatal(err)
	}
	if filled.Total != 3 {
		t.Fatalf("expected 3 filled orders, got %d", filled.Total)
	}
	rejected, err := instance.Orders(context.Background(), paper.ID, "rejected", 10, 0, "")
	if err != nil {
		t.Fatal(err)
	}
	if rejected.Total != 0 {
		t.Fatalf("expected no rejected orders, got %d", rejected.Total)
	}
}

func TestLiveAllowanceIsCheckedBeforeSubmit(t *testing.T) {
	provider := &fakeProvider{markets: map[string]market.Market{"one": binary("one", 0.98, 20000, 2)}}
	executor := &fakeLive{
		balance: 1000, allowance: 50,
		fill: engine.LiveFill{OrderID: "should-not-submit", Shares: 100, Cost: 98, Price: 0.98, Status: "matched"},
	}
	instance, _ := newTestEngine(t, provider, executor)
	liveAccount := accountByMode(t, instance, engine.AccountModeLive)
	_, err := instance.PlaceOrder(context.Background(), liveAccount.ID, engine.OrderRequest{
		MarketID: "one", Outcome: "Yes", TokenID: "one-yes", Amount: 100,
	})
	if !errors.Is(err, engine.ErrInvalidOrder) {
		t.Fatalf("expected allowance rejection, got %v", err)
	}
	orders, err := instance.Orders(context.Background(), liveAccount.ID, "all", 10, 0, "")
	if err != nil || orders.Total != 1 || orders.Items[0].Status != "rejected" {
		t.Fatalf("allowance rejection was not logged: %+v, %v", orders, err)
	}
	if !strings.Contains(orders.Items[0].Reason, "授权") {
		t.Fatalf("unexpected rejection reason: %s", orders.Items[0].Reason)
	}
}

func TestUnknownLiveOrderIsReconciled(t *testing.T) {
	marketOne := binary("one", 0.98, 20000, 2)
	marketOne.EventID = "ev-reconciled"
	provider := &fakeProvider{markets: map[string]market.Market{"one": marketOne}}
	executor := &fakeLive{
		balance: 1000, allowance: 1000,
		fill: engine.LiveFill{OrderID: "pending-1", Status: "unknown"},
		err:  errors.New("timeout"),
	}
	instance, _ := newTestEngine(t, provider, executor)
	liveAccount := accountByMode(t, instance, engine.AccountModeLive)
	_, err := instance.PlaceOrder(context.Background(), liveAccount.ID, engine.OrderRequest{
		MarketID: "one", Outcome: "Yes", TokenID: "one-yes", Amount: 100,
	})
	if !errors.Is(err, engine.ErrUpstream) {
		t.Fatalf("expected upstream error for an unknown live order, got %v", err)
	}
	orders, err := instance.Orders(context.Background(), liveAccount.ID, "unresolved", 10, 0, "")
	if err != nil || orders.Total != 1 || orders.Items[0].Status != "unknown" {
		t.Fatalf("unknown order was not persisted: %+v, %v", orders, err)
	}
	executor.err = nil
	executor.fill = engine.LiveFill{OrderID: "pending-1", Shares: 100, Cost: 98, Price: 0.98, Status: "matched"}
	executor.lookup = map[string]engine.LiveFill{"pending-1": executor.fill}
	if err := instance.ScanOnly(context.Background()); err != nil {
		t.Fatal(err)
	}
	positions, err := instance.Positions(context.Background(), liveAccount.ID, "open", "")
	if err != nil {
		t.Fatal(err)
	}
	if positions.Total != 1 || math.Abs(positions.Items[0].Shares-100) > 1e-9 {
		t.Fatalf("reconciliation did not create the position: %+v", positions.Items)
	}
	if positions.Items[0].EventID != "ev-reconciled" {
		t.Fatalf("reconciled position lost its event id: %+v", positions.Items[0])
	}
	orders, err = instance.Orders(context.Background(), liveAccount.ID, "all", 10, 0, "")
	if err != nil || orders.Total != 1 || orders.Items[0].Status != "filled" || orders.Items[0].ExternalID != "pending-1" {
		t.Fatalf("reconciliation did not finalize the order: %+v, %v", orders, err)
	}
	if orders.Items[0].EventID != "ev-reconciled" {
		t.Fatalf("reconciled order lost its event id: %+v", orders.Items[0])
	}
}

func TestUpdateSystemSettingsAppliesProxyAndReloadsLive(t *testing.T) {
	ctx := context.Background()
	executor := &fakeLive{}
	instance, repository := newTestEngine(t, &fakeProvider{markets: map[string]market.Market{}}, executor)

	if instance.SystemSettings().Proxy.Mode != netproxy.ModeEnvironment {
		t.Fatalf("default system settings should follow the environment")
	}

	custom := engine.SystemSettings{Proxy: netproxy.Config{
		Mode: netproxy.ModeCustom, URL: "http://127.0.0.1:7890", NoProxy: "localhost",
	}}
	if err := instance.UpdateSystemSettings(ctx, custom); err != nil {
		t.Fatal(err)
	}
	if got := instance.SystemSettings(); got.Proxy.URL != custom.Proxy.URL || got.Proxy.Mode != netproxy.ModeCustom {
		t.Fatalf("system settings were not applied: %+v", got)
	}
	if executor.reloads != 1 {
		t.Fatalf("live executor reloads = %d, want 1", executor.reloads)
	}
	stored, err := repository.LoadSystemSettings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Proxy.URL != custom.Proxy.URL {
		t.Fatalf("stored proxy = %q", stored.Proxy.URL)
	}

	if err := instance.UpdateSystemSettings(ctx, engine.SystemSettings{Proxy: netproxy.Config{Mode: "sometimes"}}); err == nil {
		t.Fatalf("an invalid proxy mode must be rejected")
	}
	if executor.reloads != 1 {
		t.Fatalf("a rejected update must not reload the live executor")
	}
}

type runtimeProvider struct {
	*fakeProvider
	baseURL    string
	defaultURL string
}

func (p *runtimeProvider) SetBaseURL(value string) error {
	if value == "" {
		value = p.defaultURL
	}
	p.baseURL = value
	return nil
}

func (p *runtimeProvider) BaseURL() string        { return p.baseURL }
func (p *runtimeProvider) DefaultBaseURL() string { return p.defaultURL }
func (p *runtimeProvider) Venue() market.Venue    { return market.VenuePolymarket }

type runtimeLive struct {
	*fakeLive
	clobURL     string
	defaultCLOB string
	settings    engine.LiveSettings
	endpoints   engine.WalletEndpoints
	probeURL    string
	probeErr    error
	relayerKey  string
}

func (l *runtimeLive) UpdateSettings(settings engine.LiveSettings, clobURL string) error {
	if clobURL == "" {
		clobURL = l.defaultCLOB
	}
	l.clobURL = clobURL
	l.settings = settings
	return nil
}

func (l *runtimeLive) EffectiveCLOBURL() string { return l.clobURL }

func (l *runtimeLive) Environment() engine.LiveEnvironment {
	return engine.LiveEnvironment{
		CLOBBaseURL:   l.defaultCLOB,
		PrivateKeySet: true,
		SignatureType: 0,
	}
}

func intPointer(value int) *int { return &value }

func TestUpdateSystemSettingsAppliesEndpointsAndLiveOverrides(t *testing.T) {
	ctx := context.Background()
	provider := &runtimeProvider{
		fakeProvider: &fakeProvider{markets: map[string]market.Market{}},
		baseURL:      "https://default-gamma.example",
		defaultURL:   "https://default-gamma.example",
	}
	live := &runtimeLive{
		fakeLive:    &fakeLive{},
		clobURL:     "https://default-clob.example",
		defaultCLOB: "https://default-clob.example",
	}
	instance, repository := newTestEngine(t, provider, live)

	if provider.BaseURL() != provider.DefaultBaseURL() || live.EffectiveCLOBURL() != live.defaultCLOB {
		t.Fatalf("engine startup should inherit defaults: gamma=%q clob=%q", provider.BaseURL(), live.EffectiveCLOBURL())
	}

	key := "0x" + strings.Repeat("1", 64)
	settings := engine.SystemSettings{
		Proxy: netproxy.DefaultConfig(),
		DataSource: engine.DataSourceSettings{
			GammaBaseURL: "https://gamma.example.com",
			CLOBBaseURL:  "https://clob.example.com",
		},
		Live: engine.LiveSettings{PrivateKey: key, SignatureType: intPointer(0)},
	}
	if err := instance.UpdateSystemSettings(ctx, settings); err != nil {
		t.Fatal(err)
	}
	if provider.BaseURL() != settings.DataSource.GammaBaseURL {
		t.Fatalf("gamma URL = %q", provider.BaseURL())
	}
	if live.EffectiveCLOBURL() != settings.DataSource.CLOBBaseURL {
		t.Fatalf("clob URL = %q", live.EffectiveCLOBURL())
	}
	if live.settings.PrivateKey != key {
		t.Fatalf("live settings were not applied: %+v", live.settings)
	}
	runtime := instance.SystemRuntime()
	if runtime.GammaBaseURL != settings.DataSource.GammaBaseURL || runtime.CLOBBaseURL != settings.DataSource.CLOBBaseURL {
		t.Fatalf("runtime endpoints = %+v", runtime)
	}
	if runtime.GammaDefault != provider.DefaultBaseURL() || runtime.CLOBDefault != live.defaultCLOB {
		t.Fatalf("runtime defaults = %+v", runtime)
	}
	stored, err := repository.LoadSystemSettings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Live.PrivateKey != key || stored.DataSource.GammaBaseURL != settings.DataSource.GammaBaseURL {
		t.Fatalf("stored settings = %+v", stored)
	}

	// Clearing the overrides falls back to the startup values.
	cleared := engine.SystemSettings{Proxy: netproxy.DefaultConfig()}
	if err := instance.UpdateSystemSettings(ctx, cleared); err != nil {
		t.Fatal(err)
	}
	if provider.BaseURL() != provider.DefaultBaseURL() || live.EffectiveCLOBURL() != live.defaultCLOB {
		t.Fatalf("cleared overrides did not restore defaults: gamma=%q clob=%q", provider.BaseURL(), live.EffectiveCLOBURL())
	}

	invalid := cleared
	invalid.Live.PrivateKey = "not-a-key"
	if err := instance.UpdateSystemSettings(ctx, invalid); err == nil {
		t.Fatal("an invalid private key must be rejected")
	}
}

func (l *runtimeLive) Probe(_ context.Context, settings engine.LiveSettings, clobURL string) (engine.LiveProbe, error) {
	l.settings = settings
	l.probeURL = clobURL
	if l.probeErr != nil {
		return engine.LiveProbe{}, l.probeErr
	}
	return engine.LiveProbe{
		Signer: "0x0000000000000000000000000000000000000001",
		Maker:  "0x0000000000000000000000000000000000000002",
		APIKey: "abcd1234…", Source: "derived",
		Cash: 42, Allowance: 42, LatencyMS: 12,
	}, nil
}

func (l *runtimeLive) ProbeRelayer(_ context.Context, settings engine.LiveSettings, clobURL, apiKey, address string) (engine.RelayerProbe, error) {
	l.settings = settings
	l.probeURL = clobURL
	l.relayerKey = apiKey
	return engine.RelayerProbe{
		Signer:  "0x0000000000000000000000000000000000000001",
		Address: address, APIKey: "01967c03…", KeyCount: 2, LatencyMS: 8,
	}, nil
}

func (l *runtimeLive) DiscoverWallet(_ context.Context, settings engine.LiveSettings, endpoints engine.WalletEndpoints) (engine.WalletDiscovery, error) {
	l.settings = settings
	l.probeURL = endpoints.CLOB
	l.endpoints = endpoints
	return engine.WalletDiscovery{
		Signer:     "0x0000000000000000000000000000000000000001",
		Funder:     "0x0000000000000000000000000000000000000003",
		WalletType: 3, WalletName: "Deposit Wallet（POLY_1271）", Deployed: true,
		Source:  "polymarket-profile",
		Wallets: []string{"0x0000000000000000000000000000000000000003"},
	}, nil
}

func TestDiscoverWalletUsesStoredSigner(t *testing.T) {
	ctx := context.Background()
	live := &runtimeLive{fakeLive: &fakeLive{}}
	instance, _ := newTestEngine(t, &fakeProvider{markets: map[string]market.Market{}}, live)
	key := "0x" + strings.Repeat("1", 64)
	if err := instance.UpdateSystemSettings(ctx, engine.SystemSettings{
		Proxy: netproxy.DefaultConfig(),
		Live:  engine.LiveSettings{PrivateKey: key, SignatureType: intPointer(0)},
	}); err != nil {
		t.Fatal(err)
	}
	discovery, err := instance.DiscoverWallet(ctx, market.VenuePolymarket, instance.SystemSettings().Live.Redacted(), engine.WalletEndpoints{
		CLOB: "https://clob.example.com"})
	if err != nil {
		t.Fatal(err)
	}
	if discovery.WalletType != 3 || discovery.Funder == "" || live.settings.PrivateKey != key {
		t.Fatalf("unexpected discovery: %+v %+v", discovery, live.settings)
	}
	// An empty Gamma endpoint falls back to the effective data-source URL, so
	// the profile lookup always has somewhere to go.
	if live.endpoints.Gamma != instance.SystemRuntime().GammaBaseURL {
		t.Fatalf("gamma endpoint = %q, want %q", live.endpoints.Gamma, instance.SystemRuntime().GammaBaseURL)
	}
}

func TestProbeLiveRestoresStoredSecrets(t *testing.T) {
	ctx := context.Background()
	live := &runtimeLive{fakeLive: &fakeLive{}}
	instance, _ := newTestEngine(t, &fakeProvider{markets: map[string]market.Market{}}, live)

	key := "0x" + strings.Repeat("1", 64)
	stored := engine.SystemSettings{
		Proxy: netproxy.DefaultConfig(),
		Live: engine.LiveSettings{
			PrivateKey: key, SignatureType: intPointer(0),
			APIKey: "stored-key", APISecret: "stored-secret", APIPassphrase: "stored-passphrase",
		},
	}
	if err := instance.UpdateSystemSettings(ctx, stored); err != nil {
		t.Fatal(err)
	}
	// The browser only ever sees masked secrets; echoing them back must not
	// wipe the stored values before the probe runs.
	masked := stored.Live.Redacted()
	probe, err := instance.ProbeLive(ctx, market.VenuePolymarket, masked, "https://clob.example.com")
	if err != nil {
		t.Fatal(err)
	}
	if probe.Cash != 42 || probe.Source != "derived" {
		t.Fatalf("unexpected probe: %+v", probe)
	}
	if live.settings.APISecret != "stored-secret" || live.settings.APIPassphrase != "stored-passphrase" {
		t.Fatalf("masked secrets were not restored: %+v", live.settings)
	}
	if live.probeURL != "https://clob.example.com" {
		t.Fatalf("probe CLOB URL = %q", live.probeURL)
	}
}

func TestProbeLiveRejectsPartialCredentials(t *testing.T) {
	live := &runtimeLive{fakeLive: &fakeLive{}}
	instance, _ := newTestEngine(t, &fakeProvider{markets: map[string]market.Market{}}, live)
	_, err := instance.ProbeLive(context.Background(), market.VenuePolymarket, engine.LiveSettings{APIKey: "only-key"}, "")
	if err == nil || !errors.Is(err, engine.ErrInvalidSettings) {
		t.Fatalf("partial credentials must be rejected as invalid settings: %v", err)
	}
}

func TestProbeRelayerUsesStoredSignerSettings(t *testing.T) {
	ctx := context.Background()
	live := &runtimeLive{fakeLive: &fakeLive{}}
	instance, _ := newTestEngine(t, &fakeProvider{markets: map[string]market.Market{}}, live)
	key := "0x" + strings.Repeat("1", 64)
	if err := instance.UpdateSystemSettings(ctx, engine.SystemSettings{
		Proxy: netproxy.DefaultConfig(),
		Live:  engine.LiveSettings{PrivateKey: key, SignatureType: intPointer(0)},
	}); err != nil {
		t.Fatal(err)
	}
	probe, err := instance.ProbeRelayer(ctx, market.VenuePolymarket, instance.SystemSettings().Live.Redacted(), "https://clob.example.com", "relayer-key", "0x0000000000000000000000000000000000000001")
	if err != nil {
		t.Fatal(err)
	}
	if probe.KeyCount != 2 || live.relayerKey != "relayer-key" {
		t.Fatalf("unexpected relayer probe: %+v key=%q", probe, live.relayerKey)
	}
	if live.settings.PrivateKey != key {
		t.Fatalf("stored private key was not restored: %+v", live.settings)
	}
}

// addVenue registers one fake venue with the engine's test capabilities.
func addVenue(t *testing.T, registry *venue.Registry, v market.Venue, data venue.MarketData, live engine.LiveExecutor) {
	t.Helper()
	addVenueCaps(t, registry, testCapabilities(v), data, live)
}

// addVenueCaps registers a venue with an explicit fact sheet, for the few tests
// that care about a capability rather than about the venue itself.
func addVenueCaps(t *testing.T, registry *venue.Registry, caps venue.Capabilities, data venue.MarketData, live engine.LiveExecutor) {
	t.Helper()
	if fp, ok := data.(*fakeProvider); ok {
		if aware, ok := live.(providerAware); ok && aware != nil {
			aware.setProvider(fp)
		}
	}
	if err := registry.Register(caps, data, live); err != nil {
		t.Fatal(err)
	}
}

// enableVenue turns a venue on and applies the given overrides. The map is
// rebuilt so a test never mutates the engine's stored settings in place.
func enableVenue(t *testing.T, instance *engine.Engine, v market.Venue, override engine.VenueSettings) {
	t.Helper()
	settings := instance.Settings()
	venues := make(map[market.Venue]engine.VenueSettings, len(settings.Venues)+1)
	for key, entry := range settings.Venues {
		venues[key] = entry
	}
	override.Enabled = true
	venues[v] = override
	settings.Venues = venues
	if err := instance.UpdateSettings(context.Background(), settings); err != nil {
		t.Fatal(err)
	}
}

func TestPaperFeeIsVenueAware(t *testing.T) {
	ctx := context.Background()
	t.Run("polymarket keeps the historical notional rate", func(t *testing.T) {
		provider := &fakeProvider{markets: map[string]market.Market{"pm": binary("pm", 0.98, 20000, 2)}}
		instance, _ := newTestEngine(t, provider, nil)
		paper := accountByMode(t, instance, engine.AccountModePaper)
		settings := instance.Settings()
		position, err := instance.PlaceOrder(ctx, paper.ID, engine.OrderRequest{
			MarketID: "pm", Outcome: "Yes", TokenID: "pm-yes", Amount: 100,
		})
		if err != nil {
			t.Fatal(err)
		}
		wantFee := 100 * settings.FeeBPS / 10000
		if math.Abs(position.Fee-wantFee) > 1e-9 {
			t.Fatalf("polymarket paper fee changed: got %v want %v", position.Fee, wantFee)
		}
		if math.Abs(position.Cost-(100+wantFee)) > 1e-9 {
			t.Fatalf("polymarket paper cost changed: %+v", position)
		}
	})

	t.Run("predictfun charges rate times min(p, 1-p)", func(t *testing.T) {
		pfMarket := binary("pf", 0.40, 20000, 2)
		pfMarket.FeeRateBPS = 200
		registry := venue.NewRegistry()
		addVenue(t, registry, market.VenuePolymarket, &fakeProvider{markets: map[string]market.Market{}}, nil)
		addVenue(t, registry, market.VenuePredictFun, &fakeProvider{
			venue: market.VenuePredictFun, markets: map[string]market.Market{"pf": pfMarket},
		}, nil)
		instance, _ := newTestEngineWithRegistry(t, registry)
		settings := instance.Settings()
		settings.MinPrice = 0.10
		settings.MaxPrice = 0.99
		if err := instance.UpdateSettings(ctx, settings); err != nil {
			t.Fatal(err)
		}
		enableVenue(t, instance, market.VenuePredictFun, engine.VenueSettings{})
		pfPaper, err := createTestAccount(instance, ctx, "PF paper", engine.AccountModePaper, market.VenuePredictFun)
		if err != nil {
			t.Fatal(err)
		}
		position, err := instance.PlaceOrder(ctx, pfPaper.ID, engine.OrderRequest{
			MarketID: "pf", Outcome: "Yes", TokenID: "pf-yes", Amount: 100,
		})
		if err != nil {
			t.Fatal(err)
		}
		wantFee := 0.02 * math.Min(position.EntryPrice, 1-position.EntryPrice) * position.Shares
		if math.Abs(position.Fee-wantFee) > 1e-9 {
			t.Fatalf("predictfun paper fee = %v, want rate*min(p,1-p)*shares = %v", position.Fee, wantFee)
		}
		if position.Venue != market.VenuePredictFun || position.Currency != market.CurrencyUSDT {
			t.Fatalf("predictfun position must carry its own venue/currency: %+v", position)
		}
		orders, err := instance.Orders(ctx, pfPaper.ID, "all", 10, 0, "")
		if err != nil || orders.Total != 1 {
			t.Fatalf("unexpected orders: %+v err=%v", orders, err)
		}
		if orders.Items[0].Venue != market.VenuePredictFun || orders.Items[0].Currency != market.CurrencyUSDT {
			t.Fatalf("predictfun order must carry its own venue/currency: %+v", orders.Items[0])
		}
	})
}

func TestExposureCapsAreVenueScoped(t *testing.T) {
	ctx := context.Background()
	pfMarket := binary("pf-a", 0.40, 20000, 2)
	pfMarket.FeeRateBPS = 200
	pfMarket2 := binary("pf-b", 0.40, 20000, 2)
	pfMarket2.FeeRateBPS = 200
	registry := venue.NewRegistry()
	addVenue(t, registry, market.VenuePolymarket, &fakeProvider{markets: map[string]market.Market{
		"pm": binary("pm", 0.98, 20000, 2),
	}}, nil)
	addVenue(t, registry, market.VenuePredictFun, &fakeProvider{
		venue:   market.VenuePredictFun,
		markets: map[string]market.Market{"pf-a": pfMarket, "pf-b": pfMarket2},
	}, nil)
	instance, _ := newTestEngineWithRegistry(t, registry)
	settings := instance.Settings()
	settings.MinPrice = 0.10
	settings.MaxPrice = 0.99
	if err := instance.UpdateSettings(ctx, settings); err != nil {
		t.Fatal(err)
	}
	// Predict.fun is capped at 120 total while Polymarket keeps the generous
	// global 1000. A Predict.fun order must not consume the Polymarket bucket.
	enableVenue(t, instance, market.VenuePredictFun, engine.VenueSettings{
		OrderSize: 100, MaxPosition: 110, MaxExposure: 120,
	})
	pfPaper, err := createTestAccount(instance, ctx, "PF paper", engine.AccountModePaper, market.VenuePredictFun)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := instance.PlaceOrder(ctx, pfPaper.ID, engine.OrderRequest{
		MarketID: "pf-a", Outcome: "Yes", TokenID: "pf-a-yes", Amount: 100,
	}); err != nil {
		t.Fatalf("first predictfun order must fit the per-venue cap: %v", err)
	}
	if _, err := instance.PlaceOrder(ctx, pfPaper.ID, engine.OrderRequest{
		MarketID: "pf-b", Outcome: "Yes", TokenID: "pf-b-yes", Amount: 100,
	}); !errors.Is(err, engine.ErrInvalidOrder) {
		t.Fatalf("second predictfun order should breach the venue cap, got %v", err)
	}
	pmPaper := accountByMode(t, instance, engine.AccountModePaper)
	if _, err := instance.PlaceOrder(ctx, pmPaper.ID, engine.OrderRequest{
		MarketID: "pm", Outcome: "Yes", TokenID: "pm-yes", Amount: 100,
	}); err != nil {
		t.Fatalf("polymarket must keep its own exposure bucket: %v", err)
	}
}

func TestScanErrorIsolationKeepsOtherVenueOpportunities(t *testing.T) {
	ctx := context.Background()
	registry := venue.NewRegistry()
	addVenue(t, registry, market.VenuePolymarket, &fakeProvider{markets: map[string]market.Market{
		"pm": binary("pm", 0.98, 20000, 2),
	}}, nil)
	addVenue(t, registry, market.VenuePredictFun, &fakeProvider{
		venue: market.VenuePredictFun, err: errors.New("predictfun is down"),
	}, nil)
	instance, _ := newTestEngineWithRegistry(t, registry)
	enableVenue(t, instance, market.VenuePredictFun, engine.VenueSettings{})
	if err := instance.ScanOnly(ctx); err != nil {
		t.Fatalf("one degraded venue must not fail the whole scan: %v", err)
	}
	opportunities := instance.Opportunities()
	if opportunities.Total != 1 || opportunities.Items[0].Venue != market.VenuePolymarket {
		t.Fatalf("polymarket opportunities must survive: %+v", opportunities.Items)
	}
	if len(opportunities.Venues) != 1 || opportunities.Venues[0] != market.VenuePolymarket {
		t.Fatalf("only the successful venue should be reported as contributing: %v", opportunities.Venues)
	}
	status := instance.Status()
	if !strings.Contains(status.LastError, "Predict.fun") {
		t.Fatalf("last error must name the failing venue, got %q", status.LastError)
	}
}

func TestVenueAndTokenIdentityAreNamespaced(t *testing.T) {
	ctx := context.Background()
	// Both venues use the same decimal ids; the engine must keep them apart.
	pmMarket := binary("shared", 0.98, 20000, 2)
	pfMarket := binary("shared", 0.40, 20000, 2)
	pfMarket.FeeRateBPS = 200
	registry := venue.NewRegistry()
	addVenue(t, registry, market.VenuePolymarket, &fakeProvider{markets: map[string]market.Market{"shared": pmMarket}}, nil)
	addVenue(t, registry, market.VenuePredictFun, &fakeProvider{
		venue: market.VenuePredictFun, markets: map[string]market.Market{"shared": pfMarket},
	}, nil)
	instance, _ := newTestEngineWithRegistry(t, registry)
	settings := instance.Settings()
	settings.MinPrice = 0.10
	settings.MaxPrice = 0.99
	if err := instance.UpdateSettings(ctx, settings); err != nil {
		t.Fatal(err)
	}
	enableVenue(t, instance, market.VenuePredictFun, engine.VenueSettings{})
	if err := instance.ScanOnly(ctx); err != nil {
		t.Fatal(err)
	}
	opportunities := instance.Opportunities()
	byVenue := map[market.Venue]engine.Opportunity{}
	for _, item := range opportunities.Items {
		if item.TokenID != "shared-yes" {
			continue
		}
		byVenue[item.Venue] = item
	}
	pm, pmOK := byVenue[market.VenuePolymarket]
	pf, pfOK := byVenue[market.VenuePredictFun]
	if !pmOK || !pfOK || pm.Price == pf.Price {
		t.Fatalf("same token id from two venues was not kept apart: %+v", opportunities.Items)
	}
	if pm.TokenID != pf.TokenID || pm.Venue == pf.Venue {
		t.Fatalf("unexpected venue identity: pm=%+v pf=%+v", pm, pf)
	}
	if len(opportunities.Venues) != 2 {
		t.Fatalf("both venues contributed: %v", opportunities.Venues)
	}
	if caps := instance.VenueCapabilities(); len(caps) != 2 || caps[0].Venue != market.VenuePolymarket ||
		caps[1].Venue != market.VenuePredictFun || caps[1].Currency != market.CurrencyUSDT {
		t.Fatalf("unexpected capabilities: %+v", caps)
	}
	if venues := instance.Venues(); len(venues) != 2 || venues[0] != market.VenuePolymarket || venues[1] != market.VenuePredictFun {
		t.Fatalf("unexpected venue order: %v", venues)
	}
}

func TestLiveAccountIsUniquePerVenue(t *testing.T) {
	ctx := context.Background()
	registry := venue.NewRegistry()
	addVenue(t, registry, market.VenuePolymarket, &fakeProvider{markets: map[string]market.Market{}}, nil)
	addVenue(t, registry, market.VenuePredictFun, &fakeProvider{
		venue: market.VenuePredictFun, markets: map[string]market.Market{},
	}, nil)
	instance, _ := newTestEngineWithRegistry(t, registry)
	if _, err := createTestAccount(instance, ctx, "another PM live", engine.AccountModeLive, market.VenuePolymarket); !errors.Is(err, engine.ErrAccountConflict) {
		t.Fatalf("a second Polymarket live account must conflict, got %v", err)
	}
	pfLive, err := createTestAccount(instance, ctx, "PF live", engine.AccountModeLive, market.VenuePredictFun)
	if err != nil {
		t.Fatalf("a Predict.fun live account may coexist: %v", err)
	}
	if pfLive.Venue != market.VenuePredictFun || pfLive.Currency != market.CurrencyUSDT {
		t.Fatalf("unexpected predictfun account: %+v", pfLive)
	}
	if _, err := createTestAccount(instance, ctx, "second PF live", engine.AccountModeLive, market.VenuePredictFun); !errors.Is(err, engine.ErrAccountConflict) {
		t.Fatalf("a second Predict.fun live account must conflict, got %v", err)
	}
	pmVenue := market.VenuePolymarket
	if _, err := instance.UpdateAccount(ctx, pfLive.ID, nil, nil, nil, &pmVenue); !errors.Is(err, engine.ErrInvalidOrder) {
		t.Fatalf("changing an account's venue must be rejected, got %v", err)
	}
}

func TestSettlementIsSkippedForVenuesWithoutSupport(t *testing.T) {
	ctx := context.Background()
	pfMarket := binary("pf", 0.40, 20000, 2)
	pfMarket.FeeRateBPS = 200
	pf := &fakeProvider{venue: market.VenuePredictFun, markets: map[string]market.Market{"pf": pfMarket}}
	registry := venue.NewRegistry()
	addVenue(t, registry, market.VenuePolymarket, &fakeProvider{markets: map[string]market.Market{}}, nil)
	// Predict.fun does settle (its provider maps the published winner), so the
	// mechanism under test is "no settler capability" and the fact sheet has to
	// say so explicitly.
	noSettler := testCapabilities(market.VenuePredictFun)
	noSettler.SupportsSettlement = false
	addVenueCaps(t, registry, noSettler, pf, nil)
	instance, _ := newTestEngineWithRegistry(t, registry)
	settings := instance.Settings()
	settings.MinPrice = 0.10
	settings.MaxPrice = 0.99
	if err := instance.UpdateSettings(ctx, settings); err != nil {
		t.Fatal(err)
	}
	enableVenue(t, instance, market.VenuePredictFun, engine.VenueSettings{})
	paper, err := createTestAccount(instance, ctx, "PF paper", engine.AccountModePaper, market.VenuePredictFun)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := instance.PlaceOrder(ctx, paper.ID, engine.OrderRequest{
		MarketID: "pf", Outcome: "Yes", TokenID: "pf-yes", Amount: 100,
	}); err != nil {
		t.Fatal(err)
	}
	// The market resolves according to reference data, but Predict.fun has no
	// settler in this build: the position must stay open and no fabricated
	// settlement order may be written.
	pfMarket.Closed = true
	pfMarket.Active = false
	pfMarket.ResolutionStatus = "resolved"
	pfMarket.Outcomes[0].Price = 1
	pfMarket.Outcomes[1].Price = 0
	pf.markets["pf"] = pfMarket
	if err := instance.ScanOnly(ctx); err != nil {
		t.Fatal(err)
	}
	open, err := instance.Positions(ctx, paper.ID, "open", "")
	if err != nil || open.Total != 1 || open.Items[0].Status != "open" {
		t.Fatalf("predictfun position must stay open: %+v err=%v", open, err)
	}
	settled, err := instance.Orders(ctx, paper.ID, "settled", 10, 0, "")
	if err != nil || settled.Total != 0 {
		t.Fatalf("no settlement order may be fabricated: %+v err=%v", settled, err)
	}
	runtime := instance.SystemRuntime()
	if !strings.Contains(runtime.Error, "暂不支持自动结算") || !strings.Contains(runtime.Error, "Predict.fun") {
		t.Fatalf("runtime must surface the missing settler: %q", runtime.Error)
	}
}

// Predict.fun publishes resolution.winningIndexSet, the provider maps it onto a
// 1/0 payout, and the engine must then close the position exactly the way it
// closes a Polymarket one.
func TestPredictFunPositionSettlesOnPublishedWinner(t *testing.T) {
	ctx := context.Background()
	pfMarket := binary("pf", 0.40, 20000, 2)
	pfMarket.FeeRateBPS = 200
	pfMarket.Venue = market.VenuePredictFun
	pfMarket.Currency = market.CurrencyUSDT
	pf := &fakeProvider{venue: market.VenuePredictFun, markets: map[string]market.Market{"pf": pfMarket}}
	registry := venue.NewRegistry()
	addVenue(t, registry, market.VenuePolymarket, &fakeProvider{markets: map[string]market.Market{}}, nil)
	settling := testCapabilities(market.VenuePredictFun)
	settling.SupportsSettlement = true
	addVenueCaps(t, registry, settling, pf, nil)
	instance, _ := newTestEngineWithRegistry(t, registry)
	settings := instance.Settings()
	settings.MinPrice = 0.10
	settings.MaxPrice = 0.99
	if err := instance.UpdateSettings(ctx, settings); err != nil {
		t.Fatal(err)
	}
	enableVenue(t, instance, market.VenuePredictFun, engine.VenueSettings{})
	paper, err := createTestAccount(instance, ctx, "PF paper", engine.AccountModePaper, market.VenuePredictFun)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := instance.PlaceOrder(ctx, paper.ID, engine.OrderRequest{
		MarketID: "pf", Outcome: "Yes", TokenID: "pf-yes", Amount: 100,
	}); err != nil {
		t.Fatal(err)
	}

	pfMarket.Closed = true
	pfMarket.Active = false
	pfMarket.ResolutionStatus = "resolved"
	pfMarket.Outcomes[0].Price = 1
	pfMarket.Outcomes[1].Price = 0
	pf.markets["pf"] = pfMarket
	if err := instance.ScanOnly(ctx); err != nil {
		t.Fatal(err)
	}

	won, err := instance.Positions(ctx, paper.ID, "won", "")
	if err != nil {
		t.Fatal(err)
	}
	if won.Total != 1 {
		t.Fatalf("predictfun position must settle as won: %+v", won.Items)
	}
	position := won.Items[0]
	if position.RealizedPNL <= 0 {
		t.Fatalf("a winning position must book a payout: %+v", position)
	}
	settled, err := instance.Orders(ctx, paper.ID, "settled", 10, 0, "")
	if err != nil {
		t.Fatal(err)
	}
	if settled.Total != 1 || settled.Items[0].Type != "settle" {
		t.Fatalf("expected one settle order: %+v", settled.Items)
	}
	if strings.Contains(instance.SystemRuntime().Error, "暂不支持自动结算") {
		t.Fatalf("a settling venue must not be reported as unsupported: %q", instance.SystemRuntime().Error)
	}
}

func TestSettingsVenueDefaultsAndValidation(t *testing.T) {
	settings := engine.DefaultSettings()
	settings.Venues = nil
	if !settings.For(market.VenuePolymarket).Enabled {
		t.Fatal("polymarket must be enabled when the venue map is absent")
	}
	if settings.For(market.VenuePredictFun).Enabled {
		t.Fatal("predictfun must be disabled when the venue map is absent")
	}
	settings.Venues = map[market.Venue]engine.VenueSettings{
		market.VenuePredictFun: {OrderSize: 3, MaxPosition: 15, MaxExposure: 45, FeeBPS: 200},
	}
	pf := settings.For(market.VenuePredictFun)
	if pf.Enabled {
		t.Fatal("an entry without enabled=true must not start trading")
	}
	if pf.OrderSize != 3 || pf.MaxPosition != 15 || pf.MaxExposure != 45 || pf.FeeBPS != 200 {
		t.Fatalf("venue overrides were not applied: %+v", pf)
	}
	if settings.For(market.VenuePolymarket).OrderSize != settings.OrderSize {
		t.Fatal("an absent venue must inherit the global order size")
	}
	if err := settings.Validate(); err != nil {
		t.Fatalf("valid venue overrides were rejected: %v", err)
	}

	invalid := settings
	invalid.Venues = map[market.Venue]engine.VenueSettings{
		market.VenuePredictFun: {Enabled: true, OrderSize: 10, MaxPosition: 5, MaxExposure: 20},
	}
	if err := invalid.Validate(); !errors.Is(err, engine.ErrInvalidSettings) || !strings.Contains(err.Error(), "Predict.fun") {
		t.Fatalf("invalid venue caps must name the venue: %v", err)
	}
	unknown := settings
	unknown.Venues = map[market.Venue]engine.VenueSettings{"binance": {Enabled: true}}
	if err := unknown.Validate(); !errors.Is(err, engine.ErrInvalidSettings) {
		t.Fatalf("an unknown venue key must be rejected: %v", err)
	}
}

func TestPredictFunAmountsAreRoundedForAPI(t *testing.T) {
	ctx := context.Background()
	registry := venue.NewRegistry()
	addVenue(t, registry, market.VenuePolymarket, &fakeProvider{markets: map[string]market.Market{}}, nil)
	addVenue(t, registry, market.VenuePredictFun, &fakeProvider{
		venue: market.VenuePredictFun, markets: map[string]market.Market{},
	}, nil)
	instance, repository := newTestEngineWithRegistry(t, registry)
	pfPaper, err := createTestAccount(instance, ctx, "PF paper", engine.AccountModePaper, market.VenuePredictFun)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	noisy := 1.0000000000000002
	if _, err := repository.CreatePosition(ctx, engine.Position{
		AccountID: pfPaper.ID, Venue: market.VenuePredictFun, Currency: market.CurrencyUSDT,
		MarketID: "pf", ConditionID: "c-pf", Question: "q", Outcome: "Yes", TokenID: "t-pf",
		Side: "BUY", Kind: "manual", EntryPrice: 0.4, CurrentPrice: 0.4,
		Shares: 10 * noisy, Cost: noisy, Fee: noisy / 10, Status: "open",
		OpenedAt: now, EndDate: now.Add(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	list, err := instance.Positions(ctx, pfPaper.ID, "all", "")
	if err != nil || list.Total != 1 {
		t.Fatalf("unexpected positions: %+v err=%v", list, err)
	}
	position := list.Items[0]
	if position.Cost != 1 || position.Fee != 0.1 || position.Shares != 10 {
		t.Fatalf("predictfun amounts must be rounded to 6 decimals for the API: %+v", position)
	}
	dashboard, err := instance.Dashboard(ctx, pfPaper.ID)
	if err != nil {
		t.Fatal(err)
	}
	if dashboard.Metrics.Venue != market.VenuePredictFun || dashboard.Metrics.Currency != market.CurrencyUSDT {
		t.Fatalf("metrics must be scoped to the account venue: %+v", dashboard.Metrics)
	}
	pmPaper := accountByMode(t, instance, engine.AccountModePaper)
	pmDashboard, err := instance.Dashboard(ctx, pmPaper.ID)
	if err != nil {
		t.Fatal(err)
	}
	if pmDashboard.Metrics.Venue != market.VenuePolymarket || pmDashboard.Metrics.Currency != market.CurrencyUSDC {
		t.Fatalf("polymarket metrics must stay on their own venue: %+v", pmDashboard.Metrics)
	}
}

func TestSystemSettingsRejectSharedVenuePrivateKey(t *testing.T) {
	key := "0x" + strings.Repeat("5", 64)
	settings := engine.DefaultSystemSettings()
	settings.Live = engine.LiveSettings{PrivateKey: key}
	settings.Venues[market.VenuePredictFun] = engine.VenueSystemSettings{
		Live: engine.VenueLiveSettings{LiveSettings: engine.LiveSettings{PrivateKey: key, APIKey: "pf-key"}},
	}
	settings = settings.SyncPolymarketVenue()
	err := settings.Validate()
	if err == nil || !strings.Contains(err.Error(), "不能与") {
		t.Fatalf("reusing the Polymarket private key for Predict.fun must be rejected: %v", err)
	}
}

// redeemLive is the venue.Redeemer half of a fake execution venue: it records
// each redemption request so a test can assert that exactly one transaction was
// attempted for a settled position.
type redeemLive struct {
	*fakeLive
	redemptions []venue.RedeemRequest
	err         error
	hash        string
	statusFn    func(hash string) (bool, bool, error)
	statusCalls []string
	skipSigned  bool
}

func (r *redeemLive) signedHash() string {
	if r.hash != "" {
		return r.hash
	}
	return "0xredeemed"
}

func (r *redeemLive) Redeem(_ context.Context, request venue.RedeemRequest, onSigned venue.ChainTxRecorder) (venue.RedeemResult, error) {
	r.redemptions = append(r.redemptions, request)
	if onSigned != nil && !r.skipSigned {
		if err := onSigned(venue.ChainTxSigned{Hash: r.signedHash(), From: r.Signer(), Nonce: 1, ChainID: 97}); err != nil {
			return venue.RedeemResult{}, err
		}
	}
	if r.err != nil {
		return venue.RedeemResult{}, r.err
	}
	return venue.RedeemResult{Venue: market.VenuePredictFun, TxHash: r.signedHash(), Method: "ctf"}, nil
}

func (r *redeemLive) TransactionStatus(_ context.Context, hash string) (bool, bool, error) {
	r.statusCalls = append(r.statusCalls, hash)
	if r.statusFn != nil {
		return r.statusFn(hash)
	}
	return false, false, errors.New("receipt not found")
}

// TestRedeemPositionBurnsSettledSharesOnce covers the money path: a live position
// settles, one redemption is submitted with the position's own condition id and
// share count, the attempt is recorded as an order, and a second click is refused
// instead of spending gas on a transaction that would revert.
func TestRedeemPositionBurnsSettledSharesOnce(t *testing.T) {
	ctx := context.Background()
	pfMarket := binary("pf", 0.40, 20000, 2)
	pfMarket.FeeRateBPS = 200
	pfMarket.Venue = market.VenuePredictFun
	pfMarket.Currency = market.CurrencyUSDT
	pf := &fakeProvider{venue: market.VenuePredictFun, markets: map[string]market.Market{"pf": pfMarket}}
	pfLive := &redeemLive{fakeLive: &fakeLive{
		balance: 1000, allowance: 1000,
		fill: engine.LiveFill{Shares: 100, Cost: 40, Price: 0.40, Status: "matched"},
	}}
	caps := testCapabilities(market.VenuePredictFun)
	caps.SupportsSettlement = true
	caps.SupportsRedeem = true
	registry := venue.NewRegistry()
	addVenueCaps(t, registry, caps, pf, pfLive)
	instance, _ := newTestEngineWithRegistry(t, registry)
	settings := instance.Settings()
	settings.MinPrice = 0.10
	settings.MaxPrice = 0.99
	if err := instance.UpdateSettings(ctx, settings); err != nil {
		t.Fatal(err)
	}
	enableVenue(t, instance, market.VenuePredictFun, engine.VenueSettings{})
	account, err := createTestAccount(instance, ctx, "PF live", engine.AccountModeLive, market.VenuePredictFun)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := instance.PlaceOrder(ctx, account.ID, engine.OrderRequest{
		MarketID: "pf", Outcome: "Yes", TokenID: "pf-yes", Amount: 40,
	}); err != nil {
		t.Fatal(err)
	}

	pfMarket.Closed = true
	pfMarket.Active = false
	pfMarket.ResolutionStatus = "resolved"
	pfMarket.Outcomes[0].Price = 1
	pfMarket.Outcomes[1].Price = 0
	pf.markets["pf"] = pfMarket
	if err := instance.ScanOnly(ctx); err != nil {
		t.Fatal(err)
	}
	won, err := instance.Positions(ctx, account.ID, "won", "")
	if err != nil || won.Total != 1 {
		t.Fatalf("expected one settled position: %+v err=%v", won.Items, err)
	}
	position := won.Items[0]

	result, err := instance.RedeemPosition(ctx, account.ID, position.ID)
	if err != nil {
		t.Fatal(err)
	}
	if result.TxHash != "0xredeemed" || result.Method != "ctf" {
		t.Fatalf("unexpected redemption result: %+v", result)
	}
	if len(pfLive.redemptions) != 1 {
		t.Fatalf("expected exactly one redemption, got %d", len(pfLive.redemptions))
	}
	sent := pfLive.redemptions[0]
	if sent.ConditionID != position.ConditionID || sent.TokenID != position.TokenID {
		t.Fatalf("redemption used the wrong market: %+v position=%+v", sent, position)
	}
	if math.Abs(sent.Shares-position.Shares) > 1e-9 {
		t.Fatalf("redemption shares = %v, want %v", sent.Shares, position.Shares)
	}
	orders, err := instance.Orders(ctx, account.ID, "all", 20, 0, "")
	if err != nil {
		t.Fatal(err)
	}
	var redemption *engine.Order
	for i := range orders.Items {
		if orders.Items[i].Action == "redeem" {
			redemption = &orders.Items[i]
		}
	}
	if redemption == nil || redemption.Type != "settle" || redemption.Status != "filled" ||
		!strings.Contains(redemption.Reason, "0xredeemed") {
		t.Fatalf("redemption was not recorded: %+v", orders.Items)
	}

	if _, err := instance.RedeemPosition(ctx, account.ID, position.ID); err == nil {
		t.Fatal("a second redemption of the same position must be refused")
	}
	if len(pfLive.redemptions) != 1 {
		t.Fatalf("a refused redemption must not reach the chain: %d attempts", len(pfLive.redemptions))
	}
}

// TestRedeemPositionRejectsOpenAndSimulated covers the two ways a redemption must
// be refused before any transaction is signed.
func TestRedeemPositionRejectsOpenAndSimulated(t *testing.T) {
	ctx := context.Background()
	pfMarket := binary("pf", 0.40, 20000, 2)
	pfMarket.FeeRateBPS = 200
	pfMarket.Venue = market.VenuePredictFun
	pfMarket.Currency = market.CurrencyUSDT
	pf := &fakeProvider{venue: market.VenuePredictFun, markets: map[string]market.Market{"pf": pfMarket}}
	pfLive := &redeemLive{fakeLive: &fakeLive{
		balance: 1000, allowance: 1000,
		fill: engine.LiveFill{Shares: 100, Cost: 40, Price: 0.40, Status: "matched"},
	}}
	caps := testCapabilities(market.VenuePredictFun)
	caps.SupportsSettlement = true
	caps.SupportsRedeem = true
	registry := venue.NewRegistry()
	addVenueCaps(t, registry, caps, pf, pfLive)
	instance, _ := newTestEngineWithRegistry(t, registry)
	settings := instance.Settings()
	settings.MinPrice = 0.10
	settings.MaxPrice = 0.99
	if err := instance.UpdateSettings(ctx, settings); err != nil {
		t.Fatal(err)
	}
	enableVenue(t, instance, market.VenuePredictFun, engine.VenueSettings{})
	live, err := createTestAccount(instance, ctx, "PF live", engine.AccountModeLive, market.VenuePredictFun)
	if err != nil {
		t.Fatal(err)
	}
	open, err := instance.PlaceOrder(ctx, live.ID, engine.OrderRequest{
		MarketID: "pf", Outcome: "Yes", TokenID: "pf-yes", Amount: 40,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := instance.RedeemPosition(ctx, live.ID, open.ID); err == nil {
		t.Fatal("an unsettled position must not be redeemable")
	}
	paper, err := createTestAccount(instance, ctx, "PF paper", engine.AccountModePaper, market.VenuePredictFun)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := instance.RedeemPosition(ctx, paper.ID, open.ID); err == nil {
		t.Fatal("a simulated position must not be redeemable")
	}
	if len(pfLive.redemptions) != 0 {
		t.Fatalf("no refused redemption may reach the chain: %d attempts", len(pfLive.redemptions))
	}
}

// A marketable buy only needs one dollar, but every exit this build submits is a
// limit order the venue floors at five shares. A two-dollar stop-loss
// configuration therefore buys positions it can never sell, so enabling the
// stop-loss is refused instead of silently accumulating unsellable bags.
func TestStopLossRefusesOrderSizeBelowSellFloor(t *testing.T) {
	ctx := context.Background()
	provider := &fakeProvider{markets: map[string]market.Market{"one": binary("one", 0.98, 20000, 2)}}
	live := &fakeLive{
		balance: 10000, allowance: 10000,
		fill:     engine.LiveFill{Shares: 2.0408, Cost: 2, Price: 0.98, Status: "matched"},
		sellFill: engine.LiveFill{Shares: 2.0408, Cost: 1.5, Price: 0.75, Status: "matched"},
	}
	registry := venue.NewRegistry()
	// The real Polymarket fact sheet carries the five-share sell floor; the
	// Polymarket-shaped testCapabilities intentionally does not.
	if err := registry.Register(venue.PolymarketCapabilities(), provider, live); err != nil {
		t.Fatal(err)
	}
	instance, _ := newTestEngineWithRegistry(t, registry)

	// A small order size stays allowed while the stop-loss is off: such a
	// position simply runs to settlement, which is a legitimate strategy.
	small := instance.Settings()
	small.OrderSize, small.MaxPosition, small.MaxExposure = 2, 250, 1000
	if err := instance.UpdateSettings(ctx, small); err != nil {
		t.Fatalf("a two-dollar order size must stay allowed without the stop-loss: %v", err)
	}
	// Turning the stop-loss on with that size would promise an exit that cannot
	// be submitted, so it is refused.
	small.StopLossEnabled = true
	err := instance.UpdateSettings(ctx, small)
	if err == nil || !strings.Contains(err.Error(), "开启自动止损需要 Polymarket 的单笔金额不低于 5 USDC") {
		t.Fatalf("sub-floor order size must refuse the stop-loss: %v", err)
	}
	// The rule reads the effective per-venue size, so a per-venue override that
	// drops Polymarket under the floor is refused even with a large global size.
	override := instance.Settings()
	override.StopLossEnabled = true
	override.Venues = map[market.Venue]engine.VenueSettings{
		market.VenuePolymarket: {Enabled: true, OrderSize: 2},
	}
	err = instance.UpdateSettings(ctx, override)
	if err == nil || !strings.Contains(err.Error(), "自动止损") {
		t.Fatalf("a per-venue override below the floor must refuse the stop-loss: %v", err)
	}
	// Five dollars always buys more than five shares because a share costs less
	// than one dollar, so it clears the floor.
	sized := instance.Settings()
	sized.OrderSize, sized.MaxPosition, sized.MaxExposure = 5, 250, 1000
	sized.StopLossEnabled = true
	sized.StopLossRatio = 0.80
	if err := instance.UpdateSettings(ctx, sized); err != nil {
		t.Fatalf("a five-dollar order size must allow the stop-loss: %v", err)
	}

	// A position bought before the floor was known is still unsellable, so the
	// monitor reports it instead of submitting an order the exchange rejects.
	account := accountByMode(t, instance, engine.AccountModeLive)
	if _, err := instance.PlaceOrder(ctx, account.ID, engine.OrderRequest{
		MarketID: "one", Outcome: "Yes", TokenID: "one-yes", Amount: 2,
	}); err != nil {
		t.Fatal(err)
	}
	drop := provider.markets["one"]
	drop.Outcomes[0].Price = 0.75
	drop.Outcomes[1].Price = 0.25
	provider.markets["one"] = drop
	if err := instance.Scan(ctx); err != nil {
		t.Fatal(err)
	}
	if lastError := instance.Status().LastError; !strings.Contains(lastError, "低于 Polymarket 卖单最小 5 份") {
		t.Fatalf("the monitor must report an unsellable position: %q", lastError)
	}
	open, err := instance.Positions(ctx, account.ID, "open", "")
	if err != nil || open.Total != 1 {
		t.Fatalf("an unsellable position stays open: %+v err=%v", open, err)
	}
	orders, err := instance.Orders(ctx, account.ID, "all", 10, 0, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, order := range orders.Items {
		if order.Action == "stop" {
			t.Fatalf("no stop order may be submitted below the sell floor: %+v", order)
		}
	}
}

func TestAccountSettingsAreIndependentFromGlobalDefaults(t *testing.T) {
	ctx := context.Background()
	instance, repository := newTestEngine(t, &fakeProvider{markets: map[string]market.Market{}}, nil)
	accounts, err := repository.ListAccounts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(accounts) < 2 {
		t.Fatalf("expected at least two seeded accounts, got %+v", accounts)
	}
	first, second := accounts[0], accounts[1]
	global, err := instance.SettingsFor(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	// Both accounts inherit the global block until one saves its own.
	inherited, err := instance.SettingsFor(ctx, first.ID)
	if err != nil {
		t.Fatal(err)
	}
	if inherited.OrderSize != global.OrderSize {
		t.Fatalf("an account without its own settings must inherit the global defaults: %+v", inherited)
	}

	custom := global
	custom.OrderSize = 7
	custom.MaxPosition = 21
	custom.MaxExposure = 42
	custom.Venues = map[market.Venue]engine.VenueSettings{
		market.VenuePolymarket: {Enabled: true, OrderSize: 7, MaxPosition: 21, MaxExposure: 42},
	}
	if err := instance.UpdateAccountSettings(ctx, first.ID, custom); err != nil {
		t.Fatal(err)
	}
	stored, err := instance.SettingsFor(ctx, first.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.OrderSize != 7 || stored.MaxPosition != 21 {
		t.Fatalf("account settings were not saved: %+v", stored)
	}
	other, err := instance.SettingsFor(ctx, second.ID)
	if err != nil {
		t.Fatal(err)
	}
	if other.OrderSize != global.OrderSize {
		t.Fatalf("saving one account changed another account's strategy: %+v", other)
	}

	// Changing the global defaults must not rewrite an account that already has
	// its own block, while an account that never saved one follows the change.
	nextGlobal := instance.Settings()
	nextGlobal.MinPrice = 0.90
	if err := instance.UpdateSettings(ctx, nextGlobal); err != nil {
		t.Fatal(err)
	}
	stored, err = instance.SettingsFor(ctx, first.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.OrderSize != 7 || stored.MinPrice != global.MinPrice {
		t.Fatalf("a global update rewrote the account's own strategy: %+v", stored)
	}
	other, err = instance.SettingsFor(ctx, second.ID)
	if err != nil {
		t.Fatal(err)
	}
	if other.MinPrice != 0.90 {
		t.Fatalf("an inheriting account must follow the global defaults: %+v", other)
	}
}

func TestScanBuildsRadarViewPerAccount(t *testing.T) {
	provider := &fakeProvider{markets: map[string]market.Market{
		"eligible": binary("eligible", 0.98, 20000, 2),
		"higher":   binary("higher", 0.995, 20000, 2),
	}}
	instance, _ := newTestEngine(t, provider, nil)
	paper := accountByMode(t, instance, engine.AccountModePaper)
	live := accountByMode(t, instance, engine.AccountModeLive)

	// The paper account raises its lower price bound, so it accepts the 0.995
	// market while the live account keeps the global 0.95-0.99 range.
	narrow, err := instance.SettingsFor(context.Background(), paper.ID)
	if err != nil {
		t.Fatal(err)
	}
	narrow.MinPrice = 0.99
	narrow.MaxPrice = 0.999
	if err := instance.UpdateAccountSettings(context.Background(), paper.ID, narrow); err != nil {
		t.Fatal(err)
	}

	if err := instance.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}

	paperView := instance.OpportunitiesFor(paper.ID)
	if paperView.Total != 1 || paperView.Items[0].MarketID != "higher" {
		t.Fatalf("paper radar was not filtered by its own strategy: %+v", paperView)
	}
	liveView := instance.OpportunitiesFor(live.ID)
	if liveView.Total != 1 || liveView.Items[0].MarketID != "eligible" {
		t.Fatalf("live radar must keep using the inherited strategy: %+v", liveView)
	}
	// The union view stays the cross-account superset that legacy callers and
	// token lookups rely on.
	union := instance.Opportunities()
	if union.Total != 2 {
		t.Fatalf("union radar must hold both accounts' rows: %+v", union)
	}
	inherited, err := instance.SettingsFor(context.Background(), live.ID)
	if err != nil {
		t.Fatal(err)
	}
	if inherited.MinPrice != 0.95 || inherited.MaxPrice != 0.99 {
		t.Fatalf("the account-scoped update leaked into another account: %+v", inherited)
	}
}

func createPendingBuyOrder(t *testing.T, repository *store.SQLite, account engine.Account, marketID, eventID string, amount float64) engine.Order {
	t.Helper()
	order, err := repository.CreateOrder(context.Background(), engine.Order{
		AccountID: account.ID, Venue: account.EffectiveVenue(), Currency: account.EffectiveCurrency(),
		MarketID: marketID, EventID: eventID, Question: marketID, Outcome: "Yes", TokenID: marketID + "-yes",
		Kind: "manual", Type: "buy", Amount: amount, Price: 0.5, Shares: amount / 0.5,
		Status: "pending", Reason: "test pending order", ExternalID: "pending-" + marketID,
		CreatedAt: time.Now().UTC(),
	})
	if err != nil {
		t.Fatal(err)
	}
	return order
}

type unresolvedReadFailRepository struct {
	engine.Repository
}

func (unresolvedReadFailRepository) ListUnresolvedOrders(context.Context, int64) ([]engine.Order, error) {
	return nil, errors.New("unresolved read failed")
}

func TestUnresolvedBuyReservesExposureAndBlocksMarketAndEvent(t *testing.T) {
	t.Run("reserves exposure", func(t *testing.T) {
		provider := &fakeProvider{markets: map[string]market.Market{
			"target": binary("target", 0.98, 20000, 2),
		}}
		instance, repository := newTestEngine(t, provider, nil)
		paper := accountByMode(t, instance, engine.AccountModePaper)
		createPendingBuyOrder(t, repository, paper, "other", "other-event", 950)

		_, err := instance.PlaceOrder(context.Background(), paper.ID, engine.OrderRequest{MarketID: "target", Outcome: "Yes", TokenID: "target-yes", Amount: 100})
		if !errors.Is(err, engine.ErrInvalidOrder) || !strings.Contains(err.Error(), "超过总敞口上限") {
			t.Fatalf("pending buy exposure was not reserved: %v", err)
		}
	})

	t.Run("blocks same market", func(t *testing.T) {
		provider := &fakeProvider{markets: map[string]market.Market{
			"target": binary("target", 0.98, 20000, 2),
		}}
		instance, repository := newTestEngine(t, provider, nil)
		paper := accountByMode(t, instance, engine.AccountModePaper)
		createPendingBuyOrder(t, repository, paper, "target", "other-event", 10)

		_, err := instance.PlaceOrder(context.Background(), paper.ID, engine.OrderRequest{MarketID: "target", Outcome: "Yes", TokenID: "target-yes", Amount: 100})
		if !errors.Is(err, engine.ErrInvalidOrder) || !strings.Contains(err.Error(), "该市场存在未确认订单") {
			t.Fatalf("same-market unresolved order did not block entry: %v", err)
		}
	})

	t.Run("blocks same event", func(t *testing.T) {
		provider := &fakeProvider{markets: map[string]market.Market{
			"target": binary("target", 0.98, 20000, 2),
		}}
		instance, repository := newTestEngine(t, provider, nil)
		paper := accountByMode(t, instance, engine.AccountModePaper)
		createPendingBuyOrder(t, repository, paper, "sibling", "ev-shared", 10)
		target := provider.markets["target"]
		target.EventID = "ev-shared"
		provider.markets["target"] = target

		_, err := instance.PlaceOrder(context.Background(), paper.ID, engine.OrderRequest{MarketID: "target", Outcome: "Yes", TokenID: "target-yes", Amount: 100})
		if !errors.Is(err, engine.ErrInvalidOrder) || !strings.Contains(err.Error(), "该事件存在未确认订单") {
			t.Fatalf("same-event unresolved order did not block entry: %v", err)
		}
	})
}

func TestUnresolvedOrderLoadErrorFailsClosed(t *testing.T) {
	provider := &fakeProvider{markets: map[string]market.Market{
		"target": binary("target", 0.98, 20000, 2),
	}}
	registry := venue.NewRegistry()
	if err := registry.Register(testCapabilities(provider.Venue()), provider, nil); err != nil {
		t.Fatal(err)
	}
	repository, err := store.Open(context.Background(), ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { repository.Close() })
	instance, err := engine.New(context.Background(), unresolvedReadFailRepository{Repository: repository}, registry, nil)
	if err != nil {
		t.Fatal(err)
	}
	paper := accountByMode(t, instance, engine.AccountModePaper)

	_, err = instance.PlaceOrder(context.Background(), paper.ID, engine.OrderRequest{MarketID: "target", Outcome: "Yes", TokenID: "target-yes", Amount: 100})
	if err == nil || !strings.Contains(err.Error(), "读取未确认订单") {
		t.Fatalf("unresolved load error must fail closed: %v", err)
	}
	if errors.Is(err, engine.ErrInvalidOrder) {
		t.Fatalf("fail-closed read error must abort automatic entry: %v", err)
	}
	orders, err := instance.Orders(context.Background(), paper.ID, "all", 10, 0, "")
	if err != nil {
		t.Fatal(err)
	}
	if orders.Total != 1 || orders.Items[0].Status != "rejected" || !strings.Contains(orders.Items[0].Reason, "读取未确认订单") {
		t.Fatalf("fail-closed rejection was not recorded: %+v", orders.Items)
	}
	positions, err := instance.Positions(context.Background(), paper.ID, "all", "")
	if err != nil {
		t.Fatal(err)
	}
	if positions.Total != 0 {
		t.Fatalf("fail-closed entry opened a position: %+v", positions.Items)
	}
}

func TestLiveEntryEnforcesEventCap(t *testing.T) {
	first := binary("first", 0.98, 20000, 2)
	first.EventID = "ev-live"
	second := binary("second", 0.97, 20000, 2)
	second.EventID = "ev-live"
	live := &fakeLive{
		balance: 1000,
		fill:    engine.LiveFill{Shares: 100, Cost: 100, Price: 0.98, Status: "matched", OrderID: "fill-1"},
	}
	instance, _ := newTestEngine(t, &fakeProvider{markets: map[string]market.Market{
		"first": first, "second": second,
	}}, live)
	account := accountByMode(t, instance, engine.AccountModeLive)
	settings := instance.Settings()
	settings.MaxEventExposure = 150
	if err := instance.UpdateSettings(context.Background(), settings); err != nil {
		t.Fatal(err)
	}

	if _, err := instance.PlaceOrder(context.Background(), account.ID, engine.OrderRequest{MarketID: "first", Outcome: "Yes", TokenID: "first-yes", Amount: 100}); err != nil {
		t.Fatal(err)
	}
	_, err := instance.PlaceOrder(context.Background(), account.ID, engine.OrderRequest{MarketID: "second", Outcome: "Yes", TokenID: "second-yes", Amount: 100})
	if !errors.Is(err, engine.ErrInvalidOrder) || !strings.Contains(err.Error(), "超过单事件敞口上限") {
		t.Fatalf("live event cap was not enforced: %v", err)
	}
	orders, err := instance.Orders(context.Background(), account.ID, "all", 10, 0, "")
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, order := range orders.Items {
		if order.Status == "rejected" && strings.Contains(order.Reason, "超过单事件敞口上限") {
			found = true
		}
	}
	if !found {
		t.Fatalf("event-cap rejection was not recorded: %+v", orders.Items)
	}
}

func TestPendingSellFreezesSettlement(t *testing.T) {
	provider := &fakeProvider{markets: map[string]market.Market{
		"eligible": binary("eligible", 0.98, 20000, 2),
	}}
	instance, repository := newTestEngine(t, provider, nil)
	paper := accountByMode(t, instance, engine.AccountModePaper)
	position, err := instance.PlaceOrder(context.Background(), paper.ID, engine.OrderRequest{MarketID: "eligible", Outcome: "Yes", TokenID: "eligible-yes", Amount: 100})
	if err != nil {
		t.Fatal(err)
	}
	positionID := position.ID
	if _, err := repository.CreateOrder(context.Background(), engine.Order{
		AccountID: paper.ID, Venue: position.Venue, Currency: position.Currency, PositionID: &positionID,
		MarketID: position.MarketID, EventID: position.EventID, Question: position.Question,
		Outcome: position.Outcome, TokenID: position.TokenID, Kind: "auto", Type: "settle",
		Action: "stop", Price: position.CurrentPrice, Shares: position.Shares,
		Status: "pending", Reason: "pending exit", ExternalID: "pending-exit", CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}

	resolved := provider.markets["eligible"]
	resolved.Closed = true
	resolved.Active = false
	resolved.ResolutionStatus = "resolved"
	resolved.Outcomes[0].Price = 1
	resolved.Outcomes[1].Price = 0
	provider.markets["eligible"] = resolved

	summary, err := instance.ManualScan(context.Background(), paper.ID, false, "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(summary.Error, "持仓已结算但存在未确认卖单") || !strings.Contains(summary.Error, "未确认订单 1 笔") {
		t.Fatalf("settlement freeze was not reported: %q", summary.Error)
	}
	open, err := instance.Positions(context.Background(), paper.ID, "open", "")
	if err != nil {
		t.Fatal(err)
	}
	if open.Total != 1 {
		t.Fatalf("frozen position was settled or removed: %+v", open.Items)
	}
	frozen := open.Items[0]
	if frozen.CurrentPrice != 1 || frozen.RealizedPNL != position.RealizedPNL {
		t.Fatalf("frozen position was not marked at settlement without payout: %+v", frozen)
	}
}

func TestLateSellFillStaysUnknown(t *testing.T) {
	provider := &fakeProvider{markets: map[string]market.Market{
		"late": binary("late", 0.75, 20000, 2),
	}}
	live := &fakeLive{lookup: map[string]engine.LiveFill{
		"late-stop": {Shares: 40, Cost: 30, Price: 0.75, Status: "matched"},
	}}
	instance, repository := newTestEngine(t, provider, live)
	account := accountByMode(t, instance, engine.AccountModeLive)
	if _, err := repository.CreateOrder(context.Background(), engine.Order{
		AccountID: account.ID, Venue: account.EffectiveVenue(), Currency: account.EffectiveCurrency(),
		MarketID: "late", Question: "late", Outcome: "Yes", TokenID: "late-yes",
		Kind: "auto", Type: "settle", Action: "stop", Price: 0.75, Shares: 40,
		Status: "pending", Reason: "late exit", ExternalID: "late-stop", CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}

	if err := instance.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	unresolved, err := repository.ListUnresolvedOrders(context.Background(), account.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(unresolved) != 1 {
		t.Fatalf("late fill was removed from the unresolved ledger: %+v", unresolved)
	}
	if unresolved[0].Status != "unknown" || !strings.Contains(unresolved[0].Reason, "迟到成交") ||
		!strings.Contains(unresolved[0].Reason, "未入账") || !strings.Contains(unresolved[0].Reason, "40") {
		t.Fatalf("late sell fill was not recorded as an unbooked discrepancy: %+v", unresolved[0])
	}
	positions, err := instance.Positions(context.Background(), account.ID, "all", "")
	if err != nil {
		t.Fatal(err)
	}
	if positions.Total != 0 {
		t.Fatalf("late fill was booked after close: %+v", positions.Items)
	}
}

func TestDiscoveryFailureStillRefreshesPositions(t *testing.T) {
	provider := &fakeProvider{markets: map[string]market.Market{
		"eligible": binary("eligible", 0.98, 20000, 2),
	}}
	instance, _ := newTestEngine(t, provider, nil)
	paper := accountByMode(t, instance, engine.AccountModePaper)
	if _, err := instance.PlaceOrder(context.Background(), paper.ID, engine.OrderRequest{MarketID: "eligible", Outcome: "Yes", TokenID: "eligible-yes", Amount: 100}); err != nil {
		t.Fatal(err)
	}

	moved := provider.markets["eligible"]
	moved.Outcomes[0].Price = 0.9
	moved.Outcomes[1].Price = 0.1
	provider.markets["eligible"] = moved
	provider.listErr = errors.New("venue down")

	if err := instance.Scan(context.Background()); !errors.Is(err, engine.ErrUpstream) {
		t.Fatalf("all-discovery failure was not returned: %v", err)
	}
	positions, err := instance.Positions(context.Background(), paper.ID, "open", "")
	if err != nil {
		t.Fatal(err)
	}
	if positions.Total != 1 || positions.Items[0].CurrentPrice != 0.9 {
		t.Fatalf("maintenance did not refresh the position without discovery: %+v", positions.Items)
	}
}

func TestBatchMissingMarketIsExplicitError(t *testing.T) {
	provider := &batchProvider{fakeProvider: fakeProvider{markets: map[string]market.Market{
		"eligible": binary("eligible", 0.98, 20000, 2),
	}}, omitIDs: map[string]bool{"eligible": true}}
	instance, _ := newTestEngine(t, provider, nil)
	paper := accountByMode(t, instance, engine.AccountModePaper)
	if _, err := instance.PlaceOrder(context.Background(), paper.ID, engine.OrderRequest{MarketID: "eligible", Outcome: "Yes", TokenID: "eligible-yes", Amount: 100}); err != nil {
		t.Fatal(err)
	}

	resolved := provider.markets["eligible"]
	resolved.Closed = true
	resolved.Active = false
	resolved.ResolutionStatus = "resolved"
	resolved.Outcomes[0].Price = 1
	resolved.Outcomes[1].Price = 0
	provider.markets["eligible"] = resolved

	summary, err := instance.ManualScan(context.Background(), paper.ID, false, "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(summary.Error, "行情未返回该市场") {
		t.Fatalf("missing batch market was silently ignored: %q", summary.Error)
	}
	if provider.batchCalls != 1 {
		t.Fatalf("expected one batch refresh, got %d", provider.batchCalls)
	}
	positions, err := instance.Positions(context.Background(), paper.ID, "open", "")
	if err != nil {
		t.Fatal(err)
	}
	if positions.Total != 1 {
		t.Fatalf("position was settled from a missing batch response: %+v", positions.Items)
	}
}

// A position can leave the radar while still open. Stop-loss must use the fee
// rate from the fresh scan instead of falling back to the account default.
func TestPaperStopLossUsesScannedFeeRateAfterRadarDrop(t *testing.T) {
	ctx := context.Background()
	provider := &fakeProvider{markets: map[string]market.Market{"fee-market": binary("fee-market", 0.96, 20000, 2)}}
	item := provider.markets["fee-market"]
	item.FeeRateBPS = 200
	provider.markets["fee-market"] = item
	instance, _ := newTestEngine(t, provider, nil)
	paper := accountByMode(t, instance, engine.AccountModePaper)
	position, err := instance.PlaceOrder(ctx, paper.ID, engine.OrderRequest{
		MarketID: "fee-market", Outcome: "Yes", TokenID: "fee-market-yes", Amount: 100,
	})
	if err != nil {
		t.Fatal(err)
	}

	settings := instance.Settings()
	settings.StopLossEnabled = true
	settings.StopLossRatio = 0.80
	if err := instance.UpdateSettings(ctx, settings); err != nil {
		t.Fatal(err)
	}
	drop := provider.markets["fee-market"]
	drop.Outcomes[0].Price = 0.70
	drop.Outcomes[1].Price = 0.30
	provider.markets["fee-market"] = drop
	if err := instance.Scan(ctx); err != nil {
		t.Fatal(err)
	}
	sold, err := instance.Positions(ctx, paper.ID, "sold", "")
	if err != nil || sold.Total != 1 {
		t.Fatalf("stop-loss did not close: %+v err=%v", sold, err)
	}
	closed := sold.Items[0]
	wantFee := closed.CurrentPrice * closed.Shares * 200 / 10000
	if math.Abs(closed.Fee-(position.Fee+wantFee)) > 1e-9 {
		t.Fatalf("sell fee = %v, want scanned 200bps fee %.6f (position fee %v)", closed.Fee, wantFee, position.Fee)
	}
}

type twoSidedFakeLive struct {
	*fakeLive
	quotes     map[string]engine.LiveQuote
	sellQuotes map[string]venue.SellQuote
	sellQErr   error
}

func (t *twoSidedFakeLive) Quote(ctx context.Context, tokenID, conditionID string, amount float64) (engine.LiveQuote, error) {
	if q, ok := t.quotes[tokenID]; ok {
		return q, nil
	}
	return t.fakeLive.Quote(ctx, tokenID, conditionID, amount)
}

func (t *twoSidedFakeLive) QuoteSell(_ context.Context, tokenID, _ string, _ float64) (venue.SellQuote, error) {
	if t.sellQErr != nil {
		return venue.SellQuote{}, t.sellQErr
	}
	if q, ok := t.sellQuotes[tokenID]; ok {
		return q, nil
	}
	return venue.SellQuote{}, errors.New("no sell quote")
}

func TestPaperBuyAndStopLossUseRealOrderbookWhenExecutorPresent(t *testing.T) {
	ctx := context.Background()
	provider := &fakeProvider{markets: map[string]market.Market{
		"deep":   nearClose(binary("deep", 0.97, 20000, 2), 10*time.Minute),
		"thin":   nearClose(binary("thin", 0.97, 20000, 2), 10*time.Minute),
		"hollow": nearClose(binary("hollow", 0.97, 20000, 2), 10*time.Minute),
	}}
	bookExec := &twoSidedFakeLive{
		fakeLive: &fakeLive{},
		quotes: map[string]engine.LiveQuote{
			"deep-yes": {
				BestBid: 0.965, BestAsk: 0.972, SpreadBPS: 72.0,
				LimitPrice: 0.974, FillPrice: 0.973, Shares: 102.7749,
				Notional: 100, Fee: 0.34, FeeRate: 0.10, AvailableNotional: 500, FullyFilled: true,
			},
			"thin-yes": {
				BestBid: 0.96, BestAsk: 0.97, SpreadBPS: 103.1,
				LimitPrice: 0.97, FillPrice: 0.97, Shares: 20,
				Notional: 19.4, Fee: 0.05, AvailableNotional: 19.4, FullyFilled: false,
			},
			"hollow-yes": {
				BestBid: 0.60, BestAsk: 0.97, SpreadBPS: 3814.4,
				LimitPrice: 0.97, FillPrice: 0.97, Shares: 103.0928,
				Notional: 100, Fee: 0.10, AvailableNotional: 500, FullyFilled: true,
			},
		},
		sellQuotes: map[string]venue.SellQuote{},
	}
	instance, _ := newTestEngine(t, provider, bookExec)
	paper := accountByMode(t, instance, engine.AccountModePaper)

	summary, err := instance.ManualScan(ctx, paper.ID, true, "")
	if err != nil {
		t.Fatal(err)
	}
	if summary.OrdersPlaced != 1 || summary.SkippedBook != 2 {
		t.Fatalf("expected 1 deep fill and 2 skipped books (thin + hollow spread), got %+v", summary)
	}
	open, err := instance.Positions(ctx, paper.ID, "open", "")
	if err != nil || open.Total != 1 {
		t.Fatalf("expected 1 open paper position, got %+v err=%v", open, err)
	}
	pos := open.Items[0]
	if math.Abs(pos.EntryPrice-0.973) > 1e-6 || math.Abs(pos.Fee-0.34) > 1e-6 || math.Abs(pos.Cost-100.34) > 1e-6 {
		t.Fatalf("paper position must book real CLOB VWAP & FeeSchedule instead of flat 15bps: %+v", pos)
	}

	// Enable stop-loss (ratio 0.80 -> trigger ~0.7784) and simulate a hollow-spread
	// mark drop where BestAsk is still 0.96 (> trigger): must NOT panic-sell.
	settings := instance.Settings()
	settings.StopLossEnabled = true
	settings.StopLossRatio = 0.80
	if err := instance.UpdateSettings(ctx, settings); err != nil {
		t.Fatal(err)
	}
	dropped := provider.markets["deep"]
	dropped.Outcomes[0].Price = 0.70
	dropped.Outcomes[1].Price = 0.30
	provider.markets["deep"] = dropped
	bookExec.sellQuotes["deep-yes"] = venue.SellQuote{
		BestBid: 0.45, BestAsk: 0.96, LimitPrice: 0.45, FillPrice: 0.45,
		Shares: pos.Shares, GrossProceeds: pos.Shares * 0.45, Fee: 0.20,
		NetProceeds: pos.Shares*0.45 - 0.20, AvailableShares: 500, FullyFilled: true,
	}
	if _, err := instance.ManualScan(ctx, paper.ID, true, ""); err != nil {
		t.Fatal(err)
	}
	stillOpen, _ := instance.Positions(ctx, paper.ID, "open", "")
	if stillOpen.Total != 1 {
		t.Fatalf("hollow spread (BestAsk 0.96 > trigger) must not whipsaw stop-loss: %+v", stillOpen)
	}

	// Post-close anti-whipsaw: once EndDate has passed, wait for settlement rather than stopping out.
	expired := provider.markets["deep"]
	expired.EndDate = time.Now().UTC().Add(-1 * time.Minute)
	provider.markets["deep"] = expired
	posCheck, _ := instance.Positions(ctx, paper.ID, "open", "")
	_ = posCheck
	bookExec.sellQuotes["deep-yes"] = venue.SellQuote{
		BestBid: 0.65, BestAsk: 0.68, LimitPrice: 0.62, FillPrice: 0.64,
		Shares: pos.Shares, GrossProceeds: pos.Shares * 0.64, Fee: 0.28,
		NetProceeds: pos.Shares*0.64 - 0.28, AvailableShares: 500, FullyFilled: true,
	}
	// Restore future EndDate to test FOK insufficient bid depth rejection first, then real bid-book fill.
	activeDrop := provider.markets["deep"]
	activeDrop.EndDate = time.Now().UTC().Add(10 * time.Minute)
	provider.markets["deep"] = activeDrop

	bookExec.sellQuotes["deep-yes"] = venue.SellQuote{
		BestBid: 0.65, BestAsk: 0.68, LimitPrice: 0.62, FillPrice: 0.64,
		Shares: 40, GrossProceeds: 25.6, Fee: 0.10, NetProceeds: 25.5,
		AvailableShares: 40, FullyFilled: false,
	}
	_, _ = instance.ManualScan(ctx, paper.ID, true, "")
	stillOpen, _ = instance.Positions(ctx, paper.ID, "open", "")
	if stillOpen.Total != 1 {
		t.Fatalf("FOK paper stop-loss must not fill when bid depth < shares: %+v", stillOpen)
	}

	// Sufficient bid depth and collapsed BestAsk (0.68 <= trigger): closes at real bid VWAP 0.64 and fee 0.28.
	bookExec.sellQuotes["deep-yes"] = venue.SellQuote{
		BestBid: 0.65, BestAsk: 0.68, LimitPrice: 0.62, FillPrice: 0.64,
		Shares: pos.Shares, GrossProceeds: pos.Shares * 0.64, Fee: 0.28,
		NetProceeds: pos.Shares*0.64 - 0.28, AvailableShares: 500, FullyFilled: true,
	}
	if _, err := instance.ManualScan(ctx, paper.ID, true, ""); err != nil {
		t.Fatal(err)
	}
	sold, err := instance.Positions(ctx, paper.ID, "sold", "")
	if err != nil || sold.Total != 1 {
		t.Fatalf("expected paper stop-loss to close via real bid book, got %+v err=%v", sold, err)
	}
	if math.Abs(sold.Items[0].CurrentPrice-0.64) > 1e-6 || math.Abs(sold.Items[0].Fee-(0.34+0.28)) > 1e-6 {
		t.Fatalf("expected real bid VWAP 0.64 and combined fee 0.62, got %+v", sold.Items[0])
	}
}

func TestLiveBuyEnforcesMaxPriceDriftSpreadAndMinNetYield(t *testing.T) {
	ctx := context.Background()
	provider := &fakeProvider{markets: map[string]market.Market{
		"one": binary("one", 0.97, 20000, 2),
	}}
	bookExec := &twoSidedFakeLive{
		fakeLive: &fakeLive{
			balance:   1000,
			allowance: 1000,
			fill:      engine.LiveFill{OrderID: "ok-1", Shares: 102.77, Cost: 100, Price: 0.973, Fee: 0.15, Status: "matched"},
		},
		quotes: map[string]engine.LiveQuote{},
	}
	instance, _ := newTestEngine(t, provider, bookExec)
	liveAcc := accountByMode(t, instance, engine.AccountModeLive)

	// 1) Upward drift > 50 bps (0.9700 -> 0.9780 = 80 bps) is rejected even though 0.9780 < MaxPrice (0.99).
	bookExec.quotes["one-yes"] = engine.LiveQuote{
		BestBid: 0.97, BestAsk: 0.978, SpreadBPS: 81.8, LimitPrice: 0.978, FillPrice: 0.978,
		Shares: 102.249, Notional: 100, Fee: 0.10, AvailableNotional: 1000, FullyFilled: true,
	}
	if _, err := instance.PlaceOrder(ctx, liveAcc.ID, engine.OrderRequest{
		MarketID: "one", Outcome: "Yes", TokenID: "one-yes", Amount: 100,
	}); !errors.Is(err, engine.ErrInvalidOrder) || !strings.Contains(err.Error(), "超过上限") {
		t.Fatalf("expected drift guard rejection, got %v", err)
	}

	// 2) Fee-eroded net yield below MinNetYieldBPS (50 bps) is rejected.
	bookExec.quotes["one-yes"] = engine.LiveQuote{
		BestBid: 0.968, BestAsk: 0.972, SpreadBPS: 41.1, LimitPrice: 0.972, FillPrice: 0.972,
		Shares: 102.8806, Notional: 100, Fee: 2.60, AvailableNotional: 1000, FullyFilled: true,
	}
	if _, err := instance.PlaceOrder(ctx, liveAcc.ID, engine.OrderRequest{
		MarketID: "one", Outcome: "Yes", TokenID: "one-yes", Amount: 100,
	}); !errors.Is(err, engine.ErrInvalidOrder) || !strings.Contains(err.Error(), "净收益率") {
		t.Fatalf("expected min net yield rejection, got %v", err)
	}

	// 3) Valid quote within 50 bps drift passes drift-capped effectiveMaxPrice (0.97 + 0.005 = 0.975) to Buy.
	bookExec.quotes["one-yes"] = engine.LiveQuote{
		BestBid: 0.968, BestAsk: 0.973, SpreadBPS: 51.4, LimitPrice: 0.973, FillPrice: 0.973,
		Shares: 102.7749, Notional: 100, Fee: 0.15, AvailableNotional: 1000, FullyFilled: true,
	}
	if _, err := instance.PlaceOrder(ctx, liveAcc.ID, engine.OrderRequest{
		MarketID: "one", Outcome: "Yes", TokenID: "one-yes", Amount: 100,
	}); err != nil {
		t.Fatalf("valid quote must succeed: %v", err)
	}
	if math.Abs(bookExec.lastMaxPrice-0.975) > 1e-6 {
		t.Fatalf("expected effectiveMaxPrice 0.975 passed to Buy, got %.6f", bookExec.lastMaxPrice)
	}
}

func TestShortTickPolicyAndTagCryptoMinConfidence(t *testing.T) {
	ctx := context.Background()
	btc5m := nearClose(binary("btc-5m", 0.97, 20000, 1), 40*time.Second)
	btc5m.Question = "Bitcoin Up or Down - December 16, 10:05PM-10:10PM ET"
	btc5m.Slug = "btc-updown-5m-1765931100"

	gold5m := nearClose(binary("gold-5m", 0.97, 20000, 1), 5*time.Minute)
	gold5m.Question = "Gold Up or Down - November 26, 5:45PM-5:50PM ET"
	gold5m.Slug = "gc-updown-5m-1764197100"
	gold5m.Tags = []market.Tag{{Slug: "commodities"}}

	btcDaily := nearClose(binary("btc-daily", 0.97, 20000, 1), 40*time.Second)
	btcDaily.Question = "Bitcoin Up or Down on November 27?"
	btcDaily.Slug = "bitcoin-up-or-down-on-november-27"
	btcDaily.Tags = []market.Tag{{Slug: "bitcoin"}}

	lowConfCrypto := nearClose(binary("eth-event", 0.96, 20000, 1), 40*time.Second)
	lowConfCrypto.Question = "Will Ethereum ETF options launch this week?"
	lowConfCrypto.Tags = []market.Tag{{Slug: "ethereum"}}

	provider := &fakeProvider{markets: map[string]market.Market{
		"btc-5m":    btc5m,
		"gold-5m":   gold5m,
		"btc-daily": btcDaily,
		"eth-event": lowConfCrypto,
	}}
	instance, _ := newTestEngine(t, provider, nil)
	paper := accountByMode(t, instance, engine.AccountModePaper)

	// Default policy (exclude_intraday) excludes btc-5m and gold-5m, keeps btc-daily and eth-event.
	if err := instance.ScanOnly(ctx); err != nil {
		t.Fatal(err)
	}
	radar := instance.OpportunitiesFor(paper.ID)
	if radar.Total != 2 {
		t.Fatalf("expected 2 non-intraday opportunities under default exclude_intraday, got %+v", radar.Items)
	}
	// Manual order on btc-5m is also blocked by ShortTickPolicy.
	if _, err := instance.PlaceOrder(ctx, paper.ID, engine.OrderRequest{
		MarketID: "btc-5m", Outcome: "Yes", TokenID: "btc-5m-yes", Amount: 100,
	}); !errors.Is(err, engine.ErrInvalidOrder) {
		t.Fatalf("manual order on excluded short-tick market must fail, got %v", err)
	}

	// Raise CryptoMinConfidence to 0.965 (must work via tags even when Market.Category == "")
	// and switch ShortTickPolicy to exclude_all (must exclude daily Up/Down too).
	settings := instance.Settings()
	settings.CryptoMinConfidence = 0.965
	settings.ShortTickPolicy = engine.ShortTickPolicyExcludeAll
	if err := instance.UpdateSettings(ctx, settings); err != nil {
		t.Fatal(err)
	}
	if err := instance.ScanOnly(ctx); err != nil {
		t.Fatal(err)
	}
	if got := instance.OpportunitiesFor(paper.ID); got.Total != 0 {
		t.Fatalf("expected 0 opportunities after exclude_all + CryptoMinConfidence=0.965, got %+v", got.Items)
	}
}

func TestAutoTradeLossCircuitBreakersAndNetYieldRanking(t *testing.T) {
	ctx := context.Background()
	lowYieldSoon := nearClose(binary("soon-low", 0.985, 15000, 1), 5*time.Minute)
	highYieldLater := nearClose(binary("later-high", 0.96, 50000, 1), 15*time.Minute)
	provider := &fakeProvider{markets: map[string]market.Market{
		"soon-low":   lowYieldSoon,
		"later-high": highYieldLater,
	}}
	instance, repo := newTestEngine(t, provider, nil)
	paper := accountByMode(t, instance, engine.AccountModePaper)

	// Cap total exposure so only ONE market can be entered: autoTrade must pick
	// later-high (higher net yield & deeper liquidity) ahead of soon-low.
	settings := instance.Settings()
	settings.MaxPosition = 120
	settings.MaxExposure = 120
	settings.MaxConsecutiveLosses = 2
	settings.MaxDailyLoss = 50
	if err := instance.UpdateSettings(ctx, settings); err != nil {
		t.Fatal(err)
	}
	summary, err := instance.ManualScan(ctx, paper.ID, true, "")
	if err != nil {
		t.Fatal(err)
	}
	if summary.OrdersPlaced != 1 {
		t.Fatalf("expected 1 order placed, got %+v", summary)
	}
	open, _ := instance.Positions(ctx, paper.ID, "open", "")
	if open.Total != 1 || open.Items[0].MarketID != "later-high" {
		t.Fatalf("expected autoTrade to rank higher net yield market first, got %+v", open.Items)
	}

	// Insert two consecutive settled losses and raise MaxExposure so budget is available:
	// the consecutive-loss circuit breaker must pause auto entries.
	settings.MaxExposure = 500
	if err := instance.UpdateSettings(ctx, settings); err != nil {
		t.Fatal(err)
	}
	closedAt := time.Now().UTC().Add(-10 * time.Minute)
	for i := 0; i < 2; i++ {
		_, err := repo.CreatePosition(ctx, engine.Position{
			AccountID: paper.ID, Venue: market.VenuePolymarket, Currency: market.CurrencyUSDC,
			MarketID: "hist-loss-" + string(rune('a'+i)), ConditionID: "cond", Question: "Loss",
			Outcome: "Yes", TokenID: "tok", Side: "BUY", Kind: "auto",
			EntryPrice: 0.97, CurrentPrice: 0, Shares: 20, Cost: 19.4, Status: "lost",
			OpenedAt: closedAt.Add(-time.Minute), ClosedAt: &closedAt, EndDate: closedAt, RealizedPNL: -19.4,
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	tripped, err := instance.ManualScan(ctx, paper.ID, true, "")
	if err != nil {
		t.Fatal(err)
	}
	if tripped.OrdersPlaced != 0 || !strings.Contains(tripped.CircuitBreaker, "连续亏损熔断") {
		t.Fatalf("expected consecutive loss circuit breaker to trip, got %+v", tripped)
	}
}
