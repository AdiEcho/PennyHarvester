package engine

import (
	"fmt"
	"math"
	"sort"
	"time"

	"pennyharvester/backend/internal/market"
)

// requireConfiguration refuses money-moving operations while the engine knows
// the runtime configuration diverged from what is stored (a failed apply or a
// failed rollback). Restarting or a successful configuration save clears it.
func (e *Engine) requireConfiguration() error {
	e.mu.RLock()
	defer e.mu.RUnlock()
	if e.systemError == "" {
		return nil
	}
	return fmt.Errorf("%w: 运行时配置状态未确认，已阻止交易：%s", ErrInvalidOrder, e.systemError)
}

// unresolvedOrderExposure is the risk already promised to the venue but not yet
// confirmed in the local ledger. Conflict flags are side-agnostic: even a
// pending sell means the position's shares are in motion and a new entry in the
// same market or event must wait for reconciliation.
type unresolvedOrderExposure struct {
	market, event, total float64
	marketConflict       bool
	eventConflict        bool
}

func unresolvedOrderRisk(orders []Order, venue market.Venue, marketID, eventID string) unresolvedOrderExposure {
	key := marketKey(venue, marketID)
	event := eventKey(venue, eventID)
	var risk unresolvedOrderExposure
	for _, order := range orders {
		orderVenue := order.EffectiveVenue()
		if marketKey(orderVenue, order.MarketID) == key {
			risk.marketConflict = true
		}
		orderEvent := eventKey(orderVenue, order.EventID)
		if event != "" && orderEvent == event {
			risk.eventConflict = true
		}
		if order.Type != "buy" {
			continue
		}
		amount := order.Amount + order.Fee
		risk.total += amount
		if marketKey(orderVenue, order.MarketID) == key {
			risk.market += amount
		}
		if event != "" && orderEvent == event {
			risk.event += amount
		}
	}
	return risk
}

// validateBuyQuote checks a real-time CLOB buy quote against every depth,
// price, drift, spread, and fee-inclusive net-yield guard. It returns the
// effective max limit price (bounded by both MaxPrice and MaxPriceDriftBPS)
// that live order submission must enforce.
func validateBuyQuote(quote LiveQuote, opportunity Opportunity, settings Settings, hasTwoSidedBook bool) (float64, string) {
	if quote.Shares <= 0 || quote.Notional <= 0 ||
		quote.FillPrice <= 0 || quote.FillPrice >= 1 ||
		quote.LimitPrice <= 0 || quote.LimitPrice >= 1 ||
		math.IsNaN(quote.Fee) || math.IsInf(quote.Fee, 0) || quote.Fee < 0 {
		return 0, "实时盘口报价无效"
	}
	if !quote.FullyFilled {
		return 0, fmt.Sprintf("实时卖盘深度不足（可用 %.2f %s），拒绝部分成交或高滑点开仓",
			quote.AvailableNotional, opportunity.EffectiveCurrency())
	}
	if quote.LimitPrice > settings.MaxPrice+1e-9 || quote.FillPrice > settings.MaxPrice+1e-9 {
		return 0, fmt.Sprintf("实时限价 %.4f 超过最高价 %.4f，拒绝下单", quote.LimitPrice, settings.MaxPrice)
	}
	minPrice := settings.MinPrice
	if settings.CryptoMinConfidence > minPrice &&
		(opportunity.Category == string(market.CategoryCrypto) || opportunity.ShortTick) {
		minPrice = settings.CryptoMinConfidence
	}
	if quote.LimitPrice < minPrice-1e-9 || quote.FillPrice < minPrice-1e-9 {
		return 0, fmt.Sprintf("实时限价 %.4f 低于最低买入价 %.4f，价格已大幅下移，拒绝下单",
			quote.LimitPrice, minPrice)
	}
	effectiveMaxPrice := settings.MaxPrice
	if settings.MaxPriceDriftBPS > 0 && opportunity.Price > 0 {
		drift := quote.LimitPrice - opportunity.Price
		if drift > settings.MaxPriceDriftBPS/10000+1e-9 {
			return 0, fmt.Sprintf("实时限价 %.4f 较参考价 %.4f 偏移 %.1f BPS，超过上限 %.0f BPS，拒绝下单",
				quote.LimitPrice, opportunity.Price, drift*10000, settings.MaxPriceDriftBPS)
		}
		effectiveMaxPrice = math.Min(settings.MaxPrice, opportunity.Price+settings.MaxPriceDriftBPS/10000)
	}
	if settings.MaxSpreadBPS > 0 {
		if hasTwoSidedBook && quote.BestBid <= 0 {
			return 0, "实时买盘为空（无有效买一价），拒绝在空心盘口开仓"
		}
		if quote.SpreadBPS > settings.MaxSpreadBPS+1e-9 {
			return 0, fmt.Sprintf("实时买卖价差 %.1f BPS 超过上限 %.0f BPS，拒绝在空心盘口开仓",
				quote.SpreadBPS, settings.MaxSpreadBPS)
		}
	}
	totalCost := quote.Notional + quote.Fee
	netProfit := quote.Shares - totalCost
	if totalCost <= 0 || netProfit <= 1e-9 {
		return 0, fmt.Sprintf("计入滑点与手续费后预期净收益为负（份额 %.4f ≤ 成本 %.4f），拒绝负期望交易",
			quote.Shares, totalCost)
	}
	netYieldBPS := netProfit / totalCost * 10000
	if settings.MinNetYieldBPS > 0 && netYieldBPS+1e-9 < settings.MinNetYieldBPS {
		return 0, fmt.Sprintf("实时净收益率 %.1f BPS 低于最低门槛 %.0f BPS，拒绝下单",
			netYieldBPS, settings.MinNetYieldBPS)
	}
	return effectiveMaxPrice, ""
}

func validateSyntheticBuy(shares, cost float64, settings Settings) string {
	netProfit := shares - cost
	if cost <= 0 || netProfit <= 1e-9 {
		return fmt.Sprintf("计入滑点与手续费后预期净收益为负（份额 %.4f ≤ 成本 %.4f），拒绝负期望交易",
			shares, cost)
	}
	netYieldBPS := netProfit / cost * 10000
	if settings.MinNetYieldBPS > 0 && netYieldBPS+1e-9 < settings.MinNetYieldBPS {
		return fmt.Sprintf("预期净收益率 %.1f BPS 低于最低门槛 %.0f BPS，拒绝下单",
			netYieldBPS, settings.MinNetYieldBPS)
	}
	return ""
}

// checkAutoTradeCircuitBreaker evaluates account-level loss circuit breakers
// from settled positions before opening new automatic entries. It checks both
// consecutive losing trades (ignoring open positions and split refunds) and
// trailing 24-hour net realized losses.
func checkAutoTradeCircuitBreaker(summaries []PositionSummary, settings Settings, now time.Time) string {
	if settings.MaxConsecutiveLosses <= 0 && settings.MaxDailyLoss <= 0 {
		return ""
	}
	closed := make([]PositionSummary, 0, len(summaries))
	for _, item := range summaries {
		if item.Status == "open" {
			continue
		}
		closed = append(closed, item)
	}
	// ListPositionSummaries already orders by id DESC; sort stably by ClosedAt
	// DESC when timestamps are present so out-of-order settlements reflect true
	// chronological close order.
	sort.SliceStable(closed, func(i, j int) bool {
		ci, cj := closed[i].ClosedAt, closed[j].ClosedAt
		if ci == nil && cj == nil {
			return false
		}
		if ci == nil {
			return false
		}
		if cj == nil {
			return true
		}
		return ci.After(*cj)
	})

	if settings.MaxConsecutiveLosses > 0 {
		streak := 0
		for _, item := range closed {
			if item.Status == "split" {
				continue
			}
			if item.RealizedPNL < -1e-9 || item.Status == "lost" {
				streak++
				if streak >= settings.MaxConsecutiveLosses {
					return fmt.Sprintf("触发连续亏损熔断：最近连续亏损 %d 笔（阈值 %d 笔），已暂停自动开仓",
						streak, settings.MaxConsecutiveLosses)
				}
				continue
			}
			break
		}
	}

	if settings.MaxDailyLoss > 0 {
		cutoff := now.Add(-24 * time.Hour)
		dailyPNL := 0.0
		for _, item := range closed {
			if item.ClosedAt == nil || item.ClosedAt.Before(cutoff) {
				continue
			}
			dailyPNL += item.RealizedPNL
		}
		if -dailyPNL >= settings.MaxDailyLoss-1e-9 {
			return fmt.Sprintf("触发 24 小时亏损熔断：近 24 小时净亏损 %.2f（阈值 %.2f），已暂停自动开仓",
				-dailyPNL, settings.MaxDailyLoss)
		}
	}
	return ""
}
