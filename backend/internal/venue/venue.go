// Package venue holds the thin structural contracts the trading engine uses to
// talk to more than one exchange.
//
// It is deliberately small: the engine, the Polymarket CLOB executor and the
// Predict.fun executor already share one shape, so this package only names that
// shape and lets the engine look implementations up by venue. Business logic
// (scoring, sizing, risk, settlement) stays in the engine; nothing in this
// package knows how a market is scored or how big an order may be.
//
// The value types (Fill, Quote, CashSnapshot) live here instead of in the
// engine so a venue executor can satisfy the interface without importing the
// engine, which would be an import cycle. The engine re-exports them as type
// aliases (engine.LiveFill = venue.Fill), so existing call sites and tests keep
// compiling unchanged.
package venue

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"pennyharvester/backend/internal/market"
)

// Fill is the real exchange execution returned by a venue executor. Cost is
// always the gross notional (shares × price) with no fee folded in, and Fee is
// reported separately, because different venues book fees differently and the
// engine has exactly one place where the two are combined. Price is the
// execution price excluding the fee.
type Fill struct {
	OrderID string
	Shares  float64
	Cost    float64
	Price   float64
	Fee     float64
	Status  string
}

// CashSnapshot is the venue's spendable collateral balance. Allowance is the
// amount the exchange contract is already approved to pull; a venue that cannot
// report it leaves it zero and sets the executor's ReadyError instead.
type CashSnapshot struct {
	Amount    float64
	Allowance float64
	// Allowances is the per-spender approval map returned by venues that settle
	// through more than one exchange. A scalar Allowance cannot say which
	// exchange a trade will hit, so a stale approval for another exchange must
	// never be mistaken for the target's.
	Allowances map[string]float64
	At         time.Time
	Stale      bool
}

// Polymarket exchange spenders. The CLOB signs the same addresses on mainnet
// and Amoy; the neg-risk exchange only settles neg-risk markets.
const (
	PolymarketExchange        = "0xe111180000d2663c0091e4f400237545b87b996b"
	PolymarketNegRiskExchange = "0xe2222d279d744050d28e00520010520000310f59"
)

// Polymarket Protocol V2 spenders. Trades settle through ExchangeV3, which
// consumes pUSD approved by the maker and position tokens approved to the
// PositionManager; the legacy exchange addresses never see a V2 order.
const (
	PolymarketExchangeV3      = "0xe3333700cA9d93003F00f0F71f8515005F6c00Aa"
	PolymarketPositionManager = "0x006F54F7f9A22e0000CC2AB60031000000ae9fEF"
)

// AllowanceFor returns the approval for the exchange that will settle the
// trade. ok is false when the snapshot has no per-spender evidence, in which
// case callers may fall back to the legacy scalar.
func (c CashSnapshot) AllowanceFor(negRisk bool) (float64, bool) {
	spender := PolymarketExchange
	if negRisk {
		spender = PolymarketNegRiskExchange
	}
	return c.allowanceFor(spender)
}

// AllowanceForProtocol returns the approval the order will actually spend.
// Protocol V2 trades always debit the ExchangeV3 approval, whatever the
// market's neg-risk flag says, because neg-risk routing is part of the V2
// exchange itself.
func (c CashSnapshot) AllowanceForProtocol(version string, negRisk bool) (float64, bool) {
	if IsProtocolV2(version) {
		return c.allowanceFor(PolymarketExchangeV3)
	}
	return c.AllowanceFor(negRisk)
}

func (c CashSnapshot) allowanceFor(spender string) (float64, bool) {
	if len(c.Allowances) == 0 {
		return 0, false
	}
	for address, value := range c.Allowances {
		if strings.EqualFold(address, spender) {
			return value, true
		}
	}
	// The map is authoritative: an unknown target means the wallet has not
	// approved this exchange, not that the trade is free.
	return 0, true
}

// IsProtocolV2 reports whether a market version string denotes Polymarket
// Protocol V2 (ExchangeV3 + position ids).
func IsProtocolV2(version string) bool {
	return strings.EqualFold(strings.TrimSpace(version), "v2")
}

// Quote is a pre-trade estimate for a buy. AvailableNotional is how much the
// venue's book can absorb at LimitPrice; FullyFilled reports whether the
// requested size fits inside it. BestBid and SpreadBPS expose the bid side of
// the same orderbook snapshot so callers can reject hollow books with wide
// bid-ask spreads before entering.
type Quote struct {
	BestBid           float64
	BestAsk           float64
	SpreadBPS         float64
	LimitPrice        float64
	FillPrice         float64
	Shares            float64
	Notional          float64
	Fee               float64
	FeeRate           float64
	AvailableNotional float64
	FullyFilled       bool
}

// SellQuote is a read-only executable estimate for selling shares into the
// venue's live bid book. Both paper stop-loss execution and live anti-whipsaw
// checks use it so exits reflect actual resting bid liquidity rather than an
// indicative mid price.
type SellQuote struct {
	BestBid         float64
	BestAsk         float64
	LimitPrice      float64
	FillPrice       float64
	Shares          float64
	AvailableShares float64
	GrossProceeds   float64
	Fee             float64
	FeeRate         float64
	NetProceeds     float64
	FullyFilled     bool
}

// SellQuoter is an optional extension of Executor for venues that can quote the
// bid book without signing an order.
type SellQuoter interface {
	QuoteSell(ctx context.Context, tokenID, conditionID string, shares float64) (SellQuote, error)
}

// Capabilities is the per-venue fact sheet the API and UI render. It is
// registered once per venue at startup so no caller has to guess a currency,
// a tick size or whether cancellation exists.
type Capabilities struct {
	Venue    market.Venue    `json:"venue"`
	Label    string          `json:"label"`
	Currency market.Currency `json:"currency"`
	// QuoteDecimals is how many decimals the venue's collateral token uses. A
	// 6 means "amounts are USDC-sized", an 18 means every amount crossing the
	// API boundary must be scaled by 1e18 before signing.
	QuoteDecimals int `json:"quote_decimals"`
	// MinNotional is the smallest order value, in Currency units, the venue
	// accepts. Zero means "not enforced by this build".
	MinNotional float64 `json:"min_notional"`
	// MinSellShares is the smallest sell this build can submit, in shares. A
	// buy may be sized in money, but an exit is a limit order the venue floors
	// by shares, so a position below this count cannot be sold at all. Zero
	// means "not enforced by this build".
	MinSellShares float64 `json:"min_sell_shares"`
	// OrderTypes lists what can be submitted, in the venue's own vocabulary.
	OrderTypes []string `json:"order_types"`
	// MaxSlippageBPS is the largest deviation from the quoted price this build
	// will accept. Zero means the executor uses the settings default.
	MaxSlippageBPS float64 `json:"max_slippage_bps"`
	SupportsCancel bool    `json:"supports_cancel"`
	// SupportsSettlement reports whether the engine can settle positions from
	// reference data. Predict.fun publishes the winning outcome, so its
	// positions close automatically; Polymarket resolves through its own API.
	SupportsSettlement bool `json:"supports_settlement"`
	// SupportsRedeem reports whether the venue can burn settled shares back into
	// collateral on chain (the venue.Redeemer capability). False for Polymarket,
	// whose claims go through a relayer this build does not speak to.
	SupportsRedeem bool `json:"supports_redeem"`
	// Testnet is true when the executor is pointed at a test network.
	Testnet bool `json:"testnet,omitempty"`
	// ReadOnly is derived from the registration: a venue with market data but no
	// executor can be watched, never traded.
	ReadOnly bool `json:"read_only,omitempty"`
}

// MarketData is a provider plus the venue it serves. market.GammaClient and the
// Predict.fun provider both satisfy it; market.Provider alone does not, which
// is what forces the registry to be explicit about which venue a provider is.
type MarketData interface {
	Venue() market.Venue
	ListOpen(ctx context.Context, maxDays int) ([]market.Market, error)
	Get(ctx context.Context, id string) (market.Market, error)
	Name() string
}

// Executor is one venue's trading surface. The identifiers it takes are
// interpreted by that venue, which is why the same strings mean a CTF token id
// on Polymarket and a CTF onChainId on Predict.fun: the executor that receives
// them is always the one that owns them.
type Executor interface {
	// Configured reports whether credentials were supplied at all.
	Configured() bool
	// Signer is the address that signs orders; Maker is the address that holds
	// the funds. They differ for proxy and smart-wallet accounts.
	Signer() string
	Maker() string
	// ReadyError explains why live trading cannot run. Empty means ready.
	ReadyError() string

	// Buy spends amount units of collateral. onSigned is called with the venue
	// order id as soon as the order is submitted, so a crash between submit and
	// fill still leaves a reconcilable record.
	Buy(ctx context.Context, tokenID, conditionID string, amount, maxPrice float64, onSigned func(orderID string) error) (Fill, error)
	Sell(ctx context.Context, tokenID, conditionID string, shares float64, onSigned func(orderID string) error) (Fill, error)
	LookupOrder(ctx context.Context, orderID, conditionID string) (Fill, bool, error)
	EstimateBuyFee(ctx context.Context, conditionID string, amount, price float64) (float64, error)
	Quote(ctx context.Context, tokenID, conditionID string, amount float64) (Quote, error)
	Collateral(ctx context.Context) (CashSnapshot, error)
}

// ProtocolOrder carries the market identity a versioned order needs. The
// version is the market's Gamma version ("v1" or "v2"); an empty version means
// the legacy CTF exchange.
type ProtocolOrder struct {
	TokenID     string
	ConditionID string
	Version     string
	NegRisk     bool
}

// ProtocolExecutor is an optional extension of Executor for venues with more
// than one signing protocol. The engine only type-asserts it for markets whose
// version the plain Buy/Sell path cannot sign, so venues that never need it
// (Predict.fun) stay untouched.
type ProtocolExecutor interface {
	// SupportsProtocol reports whether the executor can sign this market
	// version end to end, including the required approvals.
	SupportsProtocol(version string) bool
	BuyProtocol(ctx context.Context, order ProtocolOrder, amount, maxPrice float64, onSigned func(orderID string) error) (Fill, error)
	SellProtocol(ctx context.Context, order ProtocolOrder, shares float64, onSigned func(orderID string) error) (Fill, error)
}

// Registry is the read-mostly map from venue to its data source and executor.
// It is built once during startup and only read afterwards, so the lock exists
// for the HTTP handlers that enumerate it, not for concurrent registration.
type Registry struct {
	mu    sync.RWMutex
	caps  map[market.Venue]Capabilities
	data  map[market.Venue]MarketData
	execs map[market.Venue]Executor
	order []market.Venue
}

func NewRegistry() *Registry {
	return &Registry{
		caps:  map[market.Venue]Capabilities{},
		data:  map[market.Venue]MarketData{},
		execs: map[market.Venue]Executor{},
	}
}

// Register adds one venue. data is required; exec may be nil for a venue this
// build can only read from. A mismatch between caps.Venue and data.Venue() is
// an error rather than a silent route to the wrong exchange.
func (r *Registry) Register(caps Capabilities, data MarketData, exec Executor) error {
	if !caps.Venue.Valid() {
		return fmt.Errorf("venue: unknown venue %q", caps.Venue)
	}
	if data == nil {
		return fmt.Errorf("venue: %s has no market data source", caps.Venue)
	}
	if got := data.Venue(); got != caps.Venue {
		return fmt.Errorf("venue: %s registered with a %s data source", caps.Venue, got)
	}
	if caps.Currency == "" {
		caps.Currency = defaultCurrency(caps.Venue)
	}
	if caps.Label == "" {
		caps.Label = caps.Venue.Label()
	}
	// A venue registered without an executor can only read markets. Deriving the
	// flag from the registration keeps it honest: every consumer that renders or
	// checks ReadOnly sees the same answer as ExecutorFor does.
	caps.ReadOnly = exec == nil
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.data[caps.Venue]; exists {
		return fmt.Errorf("venue: %s is already registered", caps.Venue)
	}
	r.caps[caps.Venue] = cloneCapabilities(caps)
	r.data[caps.Venue] = data
	if exec != nil {
		r.execs[caps.Venue] = exec
	}
	r.order = append(r.order, caps.Venue)
	sort.SliceStable(r.order, func(i, j int) bool {
		return venueRank(r.order[i]) < venueRank(r.order[j])
	})
	return nil
}

// Venues lists the registered venues in presentation order.
func (r *Registry) Venues() []market.Venue {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]market.Venue, len(r.order))
	copy(out, r.order)
	return out
}

func (r *Registry) Data(v market.Venue) MarketData {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.data[v]
}

func (r *Registry) Executor(v market.Venue) Executor {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.execs[v]
}

// Capabilities returns the registered fact sheet for one venue. An unknown
// venue yields the zero value plus false so callers can 404 instead of
// inventing a currency. The returned value is a deep copy: a caller may edit
// OrderTypes without changing the registry's copy or another caller's result.
func (r *Registry) Capabilities(v market.Venue) (Capabilities, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	caps, ok := r.caps[v]
	return cloneCapabilities(caps), ok
}

// All returns every registered fact sheet in presentation order. Each
// Capabilities is deep-copied for the same reason as Capabilities.
func (r *Registry) All() []Capabilities {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]Capabilities, 0, len(r.order))
	for _, v := range r.order {
		out = append(out, cloneCapabilities(r.caps[v]))
	}
	return out
}

// cloneCapabilities copies the slices a caller could otherwise mutate through
// a shared backing array. Capabilities currently owns only OrderTypes, but the
// helper keeps the invariant explicit if another slice is added.
func cloneCapabilities(caps Capabilities) Capabilities {
	if caps.OrderTypes != nil {
		orderTypes := make([]string, len(caps.OrderTypes))
		copy(orderTypes, caps.OrderTypes)
		caps.OrderTypes = orderTypes
	}
	return caps
}

// ErrNoExecutor is returned when a venue is registered read-only but a caller
// tries to trade on it.
var ErrNoExecutor = errors.New("venue: trading is not available for this venue")

// ExecutorFor is Executor plus the error a trading call needs. Handlers use it
// so a read-only venue fails with a clear message instead of a nil panic.
func (r *Registry) ExecutorFor(v market.Venue) (Executor, error) {
	if exec := r.Executor(v); exec != nil {
		return exec, nil
	}
	if _, ok := r.Capabilities(v); !ok {
		return nil, fmt.Errorf("venue: unknown venue %q", v)
	}
	return nil, fmt.Errorf("%w: %s", ErrNoExecutor, v)
}

func venueRank(v market.Venue) int {
	for i, known := range market.VenueOrder {
		if known == v {
			return i
		}
	}
	return len(market.VenueOrder)
}

func defaultCurrency(v market.Venue) market.Currency {
	if v == market.VenuePredictFun {
		return market.CurrencyUSDT
	}
	return market.CurrencyUSDC
}
