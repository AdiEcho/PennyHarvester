package market

import (
	"testing"
	"time"
)

func TestClassifySportsGame(t *testing.T) {
	start := time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC)
	item := Market{
		Question:      "Will the Mavericks beat the Grizzlies by more than 5.5 points in their December 4 matchup?",
		EventTitle:    "Mavericks vs. Grizzlies",
		GameStartTime: &start,
	}
	got := Classify(item, []Tag{{Slug: "sports"}, {Slug: "nba"}})
	if got.Category != CategorySports || !got.Sports || !got.SportsGame || !got.OvertimeRisk {
		t.Fatalf("expected a sports game with overtime risk, got %+v", got)
	}
}

func TestClassifySportsFuturesIsNotGame(t *testing.T) {
	item := Market{
		Question: "Will Lando Norris be the 2026 F1 Drivers' Champion?",
		Slug:     "will-lando-norris-be-the-2026-f1-drivers-champion",
	}
	got := Classify(item, []Tag{{Slug: "sports"}, {Slug: "formula1"}})
	if got.Category != CategorySports || !got.Sports {
		t.Fatalf("expected a sports futures market, got %+v", got)
	}
	if got.SportsGame || got.OvertimeRisk {
		t.Fatalf("season futures must not be treated as a game, got %+v", got)
	}
}

func TestClassifyPoliticsAndCryptoPriority(t *testing.T) {
	politics := Classify(Market{Question: "Will the candidate win the election?"}, []Tag{{Slug: "politics"}, {Slug: "elections"}})
	if politics.Category != CategoryPolitics || politics.SportsGame {
		t.Fatalf("unexpected politics classification: %+v", politics)
	}

	crypto := Classify(Market{Question: "Will Trump eliminate capital gains tax on crypto?"}, []Tag{{Slug: "politics"}, {Slug: "crypto"}})
	if crypto.Category != CategoryCrypto {
		t.Fatalf("crypto is more specific than politics, got %+v", crypto)
	}
}

func TestClassifyFallsBackToGameStartTime(t *testing.T) {
	start := time.Date(2026, 10, 30, 20, 0, 0, 0, time.UTC)
	got := Classify(Market{Question: "Will the home team win?", GameStartTime: &start}, nil)
	if got.Category != CategorySports || !got.SportsGame || !got.OvertimeRisk {
		t.Fatalf("a game start time must identify a sports game, got %+v", got)
	}
}

func TestClassifyDetectsGameTitleWithoutStartTime(t *testing.T) {
	got := Classify(Market{Question: "Spread: CA San Isidro (-8.5)", Slug: "spread-ca-san-isidro-8pt5"}, []Tag{{Slug: "sports"}})
	if !got.SportsGame || !got.OvertimeRisk {
		t.Fatalf("spread markets must be treated as games, got %+v", got)
	}
}

func TestClassifyShortTickAndUpOrDownMarkets(t *testing.T) {
	btc5m := Classify(Market{
		Question: "Bitcoin Up or Down - December 16, 10:05PM-10:10PM ET",
		Slug:     "btc-updown-5m-1765931100",
	}, nil)
	if btc5m.Category != CategoryCrypto || !btc5m.UpOrDown || !btc5m.ShortTick {
		t.Fatalf("expected crypto intraday short-tick market, got %+v", btc5m)
	}

	gold5m := Classify(Market{
		Question: "Gold Up or Down - November 26, 5:45PM-5:50PM ET",
		Slug:     "gc-updown-5m-1764197100",
	}, []Tag{{Slug: "commodities"}})
	if gold5m.Category != CategoryFinance || !gold5m.UpOrDown || !gold5m.ShortTick {
		t.Fatalf("expected finance/commodities 5m up-or-down to set ShortTick=true, got %+v", gold5m)
	}

	btcHourly := Classify(Market{
		Question: "Ethereum Up or Down - November 27, 3PM ET",
		Slug:     "ethereum-up-or-down-november-27-3pm-et",
	}, []Tag{{Slug: "ethereum"}})
	if btcHourly.Category != CategoryCrypto || !btcHourly.UpOrDown || !btcHourly.ShortTick {
		t.Fatalf("expected hourly up-or-down to set ShortTick=true, got %+v", btcHourly)
	}

	btcDaily := Classify(Market{
		Question: "Bitcoin Up or Down on November 27?",
		Slug:     "bitcoin-up-or-down-on-november-27",
	}, []Tag{{Slug: "bitcoin"}})
	if btcDaily.Category != CategoryCrypto || !btcDaily.UpOrDown || btcDaily.ShortTick {
		t.Fatalf("daily up-or-down must keep UpOrDown=true and ShortTick=false, got %+v", btcDaily)
	}

	for _, asset := range []Market{
		{Question: "Will XRP reach $3 in 2026?", Tags: []Tag{{Slug: "xrp"}}},
		{Question: "Will BNB close above $700?", Slug: "bnb-above-700"},
		{Question: "Dogecoin above $0.50 by year end?"},
	} {
		got := Classify(asset, asset.Tags)
		if got.Category != CategoryCrypto {
			t.Fatalf("expected %q to classify as crypto, got %+v", asset.Question, got)
		}
	}
}
