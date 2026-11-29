package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestBotResponse(t *testing.T) {
	for _, side := range []string{"yes", "no"} {
		for _, action := range []string{"buy", "sell"} {
			for _, price := range []int64{1, 39, 50, 61, 99} {
				waiting := Order{ID: 42, MarketID: 7, Side: side, Action: action, Price: price, Remaining: 12}
				response := botResponse(5, waiting)
				quoteAction, quotePrice := response.quoteForSide(side)
				wantAction := "buy"
				if action == "buy" {
					wantAction = "sell"
				}
				if quoteAction != wantAction || quotePrice != price || response.Quantity != botMaxFill ||
					response.botTargetID != 42 || !response.countertrade || response.UserID != 5 {
					t.Fatalf("response to %+v = %+v (quote %s %d)", waiting, response, quoteAction, quotePrice)
				}
			}
		}
	}
}

func TestDelayedBotFills(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	bot, user := newUser(t, db), newUser(t, db)
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := Post(ctx, tx, Entry{UserID: bot, Kind: "grant", Amount: 100_000_000}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	age := func(id int64) {
		t.Helper()
		if _, err := db.Exec(`UPDATE orders SET created_at=clock_timestamp()-interval '61 seconds' WHERE id=$1`, id); err != nil {
			t.Fatal(err)
		}
	}
	remaining := func(o Order, want int64) {
		t.Helper()
		var got int64
		if err := db.QueryRow(`SELECT remaining FROM orders WHERE id=$1`, o.ID).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Fatalf("order %d remaining %d, want %d", o.ID, got, want)
		}
	}
	tick := func() {
		t.Helper()
		if err := countertrade(ctx, db, bot); err != nil {
			t.Fatal(err)
		}
	}
	for _, side := range []string{"yes", "no"} {
		market, _, _ := newMarket(t, db, 50, 1, 50)
		bought := mustOrder(t, db, user, market, side, "buy", 40, 12)
		tick()
		remaining(bought, 12) // Fresh orders are not eligible.
		age(bought.ID)
		tick()
		remaining(bought, 7)
		tick()
		remaining(bought, 2)
		tick()
		remaining(bought, 0)
		sold := mustOrder(t, db, user, market, side, "sell", 60, 12)
		tick()
		remaining(sold, 12)
		age(sold.ID)
		tick()
		remaining(sold, 7)
		tick()
		remaining(sold, 2)
		tick()
		remaining(sold, 0)
	}
	checkUser(t, db, user, StartingBalance+480, 480)
	// Repeated cycles must not trade an already-filled order again.
	tick()
	checkUser(t, db, user, StartingBalance+480, 480)

	market, _, _ := newMarket(t, db, 50, 1, 50)
	cancelled := mustOrder(t, db, user, market, "yes", "buy", 50, 2)
	signInAs(t, user)
	res := httptest.NewRecorder()
	routes(db).ServeHTTP(res, httptest.NewRequest(http.MethodPost, fmt.Sprintf("/orders/%d/cancel", cancelled.ID), nil))
	if res.Code != http.StatusOK {
		t.Fatalf("cancel: %d %s", res.Code, res.Body)
	}
	age(cancelled.ID)
	tick()
	remaining(cancelled, 2)

	closed := mustOrder(t, db, user, market, "yes", "buy", 50, 2)
	age(closed.ID)
	if _, err := db.Exec(`UPDATE markets SET closes_at=clock_timestamp()-interval '1 second' WHERE id=$1`, market); err != nil {
		t.Fatal(err)
	}
	tick()
	remaining(closed, 2)
}

func TestBotTargetsOnlyEligibleOrder(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	bot, user := newUser(t, db), newUser(t, db)
	market, _, _ := newMarket(t, db, 50, 1, 50)
	old := mustOrder(t, db, user, market, "yes", "buy", 50, 2)
	fresh := mustOrder(t, db, user, market, "yes", "buy", 60, 2) // Better price, but too young.
	if _, err := db.Exec(`UPDATE orders SET created_at=clock_timestamp()-interval '61 seconds' WHERE id=$1`, old.ID); err != nil {
		t.Fatal(err)
	}
	// Simulate cancellation between bot selection and PlaceOrder acquiring its lock.
	if _, err := db.Exec(`UPDATE orders SET cancelled=true WHERE id=$1`, old.ID); err != nil {
		t.Fatal(err)
	}
	old.Remaining = 2
	response, err := PlaceOrder(ctx, db, botResponse(bot, old))
	if err != nil {
		t.Fatal(err)
	}
	if !response.Cancelled || response.Remaining != 2 {
		t.Fatalf("unexpected bot remainder: %+v", response)
	}
	var remaining int64
	if err := db.QueryRow(`SELECT remaining FROM orders WHERE id=$1`, fresh.ID).Scan(&remaining); err != nil {
		t.Fatal(err)
	}
	if remaining != 2 {
		t.Fatal("bot filled a fresh order instead of its cancelled target")
	}
	// Even an explicitly selected fresh target must be checked inside the matching transaction.
	fresh.Remaining = 2
	response, err = PlaceOrder(ctx, db, botResponse(bot, fresh))
	if err != nil {
		t.Fatal(err)
	}
	if !response.Cancelled || response.Remaining != 2 {
		t.Fatal("matching bypassed the one-minute delay")
	}
}

func TestRetireStandingBotQuotes(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	bot, user := newUser(t, db), newUser(t, db)
	market, _, _ := newMarket(t, db, 50, 1, 50)
	quote := mustOrder(t, db, bot, market, "yes", "buy", 48, 20)
	if err := retireBotQuotes(ctx, db, bot); err != nil {
		t.Fatal(err)
	}
	var cancelled bool
	if err := db.QueryRow(`SELECT cancelled FROM orders WHERE id=$1`, quote.ID).Scan(&cancelled); err != nil {
		t.Fatal(err)
	}
	if !cancelled {
		t.Fatal("old standing quote was not retired")
	}
	order := mustOrder(t, db, user, market, "no", "buy", 52, 3)
	if order.Remaining != 3 {
		t.Fatal("old bot quote filled a user order immediately")
	}
}

func TestBotRejectsOutOfRangePrices(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	bot := newUser(t, db)
	for _, side := range []string{"yes", "no"} {
		for _, action := range []string{"buy", "sell"} {
			for _, price := range []int64{39, 61} {
				user := newUser(t, db)
				market, _, _ := newMarket(t, db, 50, 1, 50)
				if action == "sell" {
					if _, err := buyForTest(t, ctx, db, user, market, side, 2); err != nil {
						t.Fatal(err)
					}
				}
				waiting := mustOrder(t, db, user, market, side, action, price, 2)
				if _, err := db.Exec(`UPDATE orders SET created_at=clock_timestamp()-interval '61 seconds' WHERE id=$1`, waiting.ID); err != nil {
					t.Fatal(err)
				}
				if err := countertrade(ctx, db, bot); err != nil {
					t.Fatal(err)
				}
				var responses int
				if err := db.QueryRow(`SELECT count(*) FROM orders WHERE user_id=$1 AND market_id=$2`, bot, market).Scan(&responses); err != nil {
					t.Fatal(err)
				}
				if responses != 0 {
					t.Fatalf("bot responded to %s %s at %d", action, side, price)
				}
				// Matching must also enforce the bounds if a response is submitted directly.
				waiting.Remaining = 2
				response, err := PlaceOrder(ctx, db, botResponse(bot, waiting))
				if err != nil {
					t.Fatal(err)
				}
				if !response.Cancelled || response.Remaining != 2 {
					t.Fatalf("matched out-of-range %s %s at %d: %+v", action, side, price, response)
				}
			}
		}
	}
}
