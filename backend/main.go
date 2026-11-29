package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	firebase "firebase.google.com/go/v4"
	"firebase.google.com/go/v4/auth"
	"google.golang.org/api/option"
)

var (
	errNotSignedIn = errors.New("sign-in required")
	errNoDatabase  = errors.New("database not configured: start PostgreSQL, set DATABASE_URL and restart the backend")
)

// currentUser returns the signed-in ledger user for a request. main points it
// at firebaseUser; until then (and in tests) every request is anonymous.
var currentUser = func(r *http.Request) (int64, error) { return 0, errNotSignedIn }

// firebaseUser verifies the request's Firebase ID token ("Authorization: Bearer
// TOKEN") and returns the matching ledger user, creating it with the starting
// balance on first sign-in.
func firebaseUser(authClient *auth.Client, db *sql.DB) func(*http.Request) (int64, error) {
	return func(r *http.Request) (int64, error) {
		idToken, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok {
			return 0, errNotSignedIn
		}
		token, err := authClient.VerifyIDToken(r.Context(), idToken)
		if err != nil {
			log.Printf("firebase rejected sign-in token: %v", err) // expired, wrong project, clock skew...
			return 0, errNotSignedIn
		}
		email, _ := token.Claims["email"].(string)

		userID, err := UserForFirebase(r.Context(), db, token.UID, email)
		if err != nil {
			return 0, err
		}

		// Copy the verified Firebase name into an empty database username.
		name, _ := token.Claims["name"].(string)
		name = strings.TrimSpace(name)

		if name != "" {
			_, err = db.ExecContext(r.Context(), `
                UPDATE users
                SET username = $1
                WHERE id = $2
                  AND (username IS NULL OR btrim(username) = '')
            `, name, userID)
			if err != nil {
				return 0, err
			}
		}

		return userID, nil
	}
}

// signedIn returns the request's user, or writes 401/500 and returns false.
func signedIn(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := currentUser(r)
	switch {
	case errors.Is(err, errNoDatabase):
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
		return 0, false
	case errors.Is(err, errNotSignedIn):
		http.Error(w, "sign-in required", http.StatusUnauthorized)
		return 0, false
	case err != nil:
		log.Printf("sign-in: %v", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return 0, false
	}
	return id, true
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

// serveLeaderboard answers ?period=week|month|all (default week) with the top 100.
func serveLeaderboard(w http.ResponseWriter, r *http.Request, db *sql.DB, groupID *int64) {
	if db == nil {
		http.Error(w, errNoDatabase.Error(), http.StatusServiceUnavailable)
		return
	}
	period := r.URL.Query().Get("period")
	if period == "" {
		period = "week"
	}
	board, err := Leaderboard(r.Context(), db, period, groupID)
	switch {
	case errors.Is(err, ErrInvalidPeriod):
		http.Error(w, err.Error(), http.StatusBadRequest)
	case err != nil:
		log.Printf("leaderboard: %v", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
	default:
		writeJSON(w, board[:min(len(board), 100)])
	}
}

func routes(db *sql.DB) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /leaderboard/profiles", func(w http.ResponseWriter, r *http.Request) {
		if db == nil {
			http.Error(w, errNoDatabase.Error(), http.StatusServiceUnavailable)
			return
		}
		board, err := ProfileLeaderboard(r.Context(), db)
		if err != nil {
			log.Printf("profile leaderboard: %v", err)
			http.Error(w, "Could not load leaderboard.", http.StatusInternalServerError)
			return
		}
		writeJSON(w, board)
	})

	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"status":"ok"}`))
	})

	// Markets the bots opened that still accept trades, by chart date then current rank.
	// Public: browsing needs no sign-in.
	mux.HandleFunc("GET /markets", func(w http.ResponseWriter, r *http.Request) {
		if db == nil {
			http.Error(w, errNoDatabase.Error(), http.StatusServiceUnavailable)
			return
		}
		type market struct {
			ID           int64     `json:"id"`
			Title        string    `json:"title"`
			Artist       string    `json:"artist"`
			ChartDate    string    `json:"chart_date"`
			BaselineRank int       `json:"baseline_rank"`
			Shift        int       `json:"shift"`
			YesPrice     int       `json:"yes_price"`
			NoPrice      int       `json:"no_price"`
			ClosesAt     time.Time `json:"closes_at"`
			// Contracts bought so far, and the song's last 10 Hot 100 ranks
			// (oldest first) up to the chart the market starts from.
			Volume  int64           `json:"volume"`
			History json.RawMessage `json:"history"`
			// Billboard genre charts the song has appeared on, e.g. "rock-songs".
			Genres json.RawMessage `json:"genres"`
		}
		rows, err := db.QueryContext(r.Context(), `
			SELECT m.id, s.title, s.artist, m.chart_date::text, m.baseline_rank, m.shift,
			       m.yes_price, $1 - m.yes_price, m.closes_at,
			       coalesce((SELECT sum(t.quantity) FROM trades t
			                 JOIN orders o ON o.id = t.taker_id WHERE o.market_id = m.id), 0),
			       coalesce((SELECT json_agg(json_build_object('chart_date', h.chart_date::text, 'rank', h.rank)
			                                 ORDER BY h.chart_date)
			                 FROM (SELECT chart_date, rank FROM chart_snapshots c
			                       WHERE c.chart = 'hot-100' AND c.song_id = m.song_id AND c.chart_date < m.chart_date
			                       ORDER BY c.chart_date DESC LIMIT 10) h), '[]'),
			       coalesce((SELECT json_agg(DISTINCT c.chart) FROM chart_snapshots c
			                 WHERE c.song_id = m.song_id AND c.chart <> 'hot-100'), '[]')
			FROM markets m JOIN songs s ON s.id = m.song_id
			WHERE m.status = 'open' AND now() < m.closes_at
			ORDER BY m.chart_date, m.baseline_rank`, ContractPayout)
		if err != nil {
			log.Printf("markets: %v", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		defer rows.Close()
		markets := []market{}
		for rows.Next() {
			var m market
			if err := rows.Scan(&m.ID, &m.Title, &m.Artist, &m.ChartDate, &m.BaselineRank, &m.Shift,
				&m.YesPrice, &m.NoPrice, &m.ClosesAt, &m.Volume, &m.History, &m.Genres); err != nil {
				log.Printf("markets: %v", err)
				http.Error(w, "internal error", http.StatusInternalServerError)
				return
			}
			markets = append(markets, m)
		}
		if err := rows.Err(); err != nil {
			log.Printf("markets: %v", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		writeJSON(w, markets)
	})

	mux.HandleFunc("GET /markets/{id}/orderbook", func(w http.ResponseWriter, r *http.Request) {
		orderBookHandler(w, r, db)
	})

	// Returns the signed-in user's ledger account and open contracts. The first
	// call creates the account with the starting balance.
	mux.HandleFunc("GET /auth/me", func(w http.ResponseWriter, r *http.Request) {
		userID, ok := signedIn(w, r)
		if !ok {
			return
		}
		if db == nil {
			http.Error(w, errNoDatabase.Error(), http.StatusServiceUnavailable)
			return
		}

		type position struct {
			MarketID  int64  `json:"market_id"`
			Side      string `json:"side"`
			Quantity  int64  `json:"quantity"`
			CostBasis int64  `json:"cost_basis"`
		}
		var body struct {
			UserID      int64      `json:"user_id"`
			UID         string     `json:"uid"`
			Email       string     `json:"email"`
			Balance     int64      `json:"balance"`
			RealizedPnL int64      `json:"realized_pnl"`
			Positions   []position `json:"positions"`
		}
		err := db.QueryRowContext(r.Context(),
			`SELECT u.id, u.firebase_uid, coalesce(u.email, ''), b.balance, p.realized_pnl
			 FROM users u
			 JOIN balances b ON b.user_id = u.id
			 JOIN user_pnl p ON p.user_id = u.id
			 WHERE u.id = $1`, userID).Scan(&body.UserID, &body.UID, &body.Email, &body.Balance, &body.RealizedPnL)
		if err == nil {
			var rows *sql.Rows
			rows, err = db.QueryContext(r.Context(),
				`SELECT market_id, side, quantity, cost_basis FROM positions
				 WHERE user_id = $1 ORDER BY market_id, side`, userID)
			if err == nil {
				body.Positions = []position{}
				for rows.Next() && err == nil {
					var p position
					err = rows.Scan(&p.MarketID, &p.Side, &p.Quantity, &p.CostBasis)
					body.Positions = append(body.Positions, p)
				}
				if err == nil {
					err = rows.Err()
				}
				rows.Close()
			}
		}
		if err != nil {
			log.Printf("auth/me %d: %v", userID, err)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		writeJSON(w, body)
	})

	// The signed-in user's ledger, newest first: every grant, buy, sell and
	// payout, with the contracts it moved and how its market turned out.
	mux.HandleFunc("GET /me/ledger", func(w http.ResponseWriter, r *http.Request) {
		userID, ok := signedIn(w, r)
		if !ok {
			return
		}
		if db == nil {
			http.Error(w, errNoDatabase.Error(), http.StatusServiceUnavailable)
			return
		}
		type entry struct {
			ID           int64     `json:"id"`
			CreatedAt    time.Time `json:"created_at"`
			Kind         string    `json:"kind"`
			Amount       int64     `json:"amount"`
			BalanceAfter int64     `json:"balance_after"`
			Side         *string   `json:"side"`
			Quantity     *int64    `json:"quantity"`
			Price        *int64    `json:"price"`
			MarketID     *int64    `json:"market_id"`
			Title        *string   `json:"title"`
			Artist       *string   `json:"artist"`
			ChartDate    *string   `json:"chart_date"`
			BaselineRank *int      `json:"baseline_rank"`
			Shift        *int      `json:"shift"`
			Status       *string   `json:"market_status"`
			Outcome      *string   `json:"outcome"`
		}
		rows, err := db.QueryContext(r.Context(), `
			SELECT l.id, l.created_at, l.kind, l.amount, l.balance_after, l.side, l.quantity, l.price,
			       m.id, s.title, s.artist, m.chart_date::text, m.baseline_rank, m.shift, m.status, m.outcome
			FROM ledger_entries l
			LEFT JOIN markets m ON m.id = l.market_id
			LEFT JOIN songs s ON s.id = m.song_id
			WHERE l.user_id = $1
			ORDER BY l.id DESC
			LIMIT 500`, userID)
		if err != nil {
			log.Printf("me/ledger %d: %v", userID, err)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		defer rows.Close()
		entries := []entry{}
		for rows.Next() {
			var e entry
			if err := rows.Scan(&e.ID, &e.CreatedAt, &e.Kind, &e.Amount, &e.BalanceAfter, &e.Side, &e.Quantity, &e.Price,
				&e.MarketID, &e.Title, &e.Artist, &e.ChartDate, &e.BaselineRank, &e.Shift, &e.Status, &e.Outcome); err != nil {
				log.Printf("me/ledger %d: %v", userID, err)
				http.Error(w, "internal error", http.StatusInternalServerError)
				return
			}
			entries = append(entries, e)
		}
		if err := rows.Err(); err != nil {
			log.Printf("me/ledger %d: %v", userID, err)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		writeJSON(w, entries)
	})

	mux.HandleFunc("GET /me/profile", func(w http.ResponseWriter, r *http.Request) {
		serveProfile(w, r, db)
	})

	mux.HandleFunc("POST /markets/{id}/orders", func(w http.ResponseWriter, r *http.Request) {
		orderHandler(w, r, db)
	})
	mux.HandleFunc("GET /me/orders", func(w http.ResponseWriter, r *http.Request) {
		listOrders(w, r, db)
	})
	mux.HandleFunc("POST /orders/{id}/cancel", func(w http.ResponseWriter, r *http.Request) {
		cancelOrder(w, r, db)
	})

	// Credits the weekly grant to the signed-in user. Returns {"balance": n}.
	mux.HandleFunc("POST /me/weekly-grant", func(w http.ResponseWriter, r *http.Request) {
		userID, ok := signedIn(w, r)
		if !ok {
			return
		}
		if db == nil {
			http.Error(w, errNoDatabase.Error(), http.StatusServiceUnavailable)
			return
		}
		balance, err := ClaimWeeklyGrant(r.Context(), db, userID)
		switch {
		case errors.Is(err, ErrGrantNotReady):
			http.Error(w, err.Error(), http.StatusConflict)
		case err != nil:
			log.Printf("weekly grant user %d: %v", userID, err)
			http.Error(w, "internal error", http.StatusInternalServerError)
		default:
			writeJSON(w, map[string]int64{"balance": balance})
		}
	})

	// ?period=week|month|all (default week). Public.
	mux.HandleFunc("GET /leaderboard", func(w http.ResponseWriter, r *http.Request) {
		serveLeaderboard(w, r, db, nil)
	})
	mux.HandleFunc("GET /groups/{id}/leaderboard", func(w http.ResponseWriter, r *http.Request) {
		userID, ok := signedIn(w, r)
		if !ok {
			return
		}

		if db == nil {
			http.Error(w, errNoDatabase.Error(), http.StatusServiceUnavailable)
			return
		}

		groupID, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil || groupID <= 0 {
			http.Error(w, "invalid group id", http.StatusBadRequest)
			return
		}

		// Reuse the member-list access check.
		_, err = GetGroupMembers(r.Context(), db, userID, groupID)

		switch {
		case errors.Is(err, ErrNoSuchGroup):
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		case errors.Is(err, ErrPrivateGroupAccess):
			http.Error(w, err.Error(), http.StatusForbidden)
			return
		case err != nil:
			log.Printf("group %d leaderboard access: %v", groupID, err)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}

		serveLeaderboard(w, r, db, &groupID)
	})
	// Adds the signed-in user to a group. 204 on success.
	mux.HandleFunc("POST /groups/{id}/join", func(w http.ResponseWriter, r *http.Request) {
		userID, ok := signedIn(w, r)
		if !ok {
			return
		}

		if db == nil {
			http.Error(w, errNoDatabase.Error(), http.StatusServiceUnavailable)
			return
		}

		groupID, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil || groupID <= 0 {
			http.Error(w, "invalid group id", http.StatusBadRequest)
			return
		}

		var body struct {
			Code string `json:"code"`
		}

		// Public groups can be joined without a request body.
		if r.Body != nil {
			err = json.NewDecoder(r.Body).Decode(&body)
			if err != nil && !errors.Is(err, io.EOF) {
				http.Error(w, "invalid request body", http.StatusBadRequest)
				return
			}
		}

		err = JoinGroup(r.Context(), db, userID, groupID, strings.TrimSpace(body.Code))

		switch {
		case errors.Is(err, ErrNoSuchGroup):
			http.Error(w, err.Error(), http.StatusNotFound)
		case errors.Is(err, ErrInviteRequired), errors.Is(err, ErrInvalidInvite):
			http.Error(w, err.Error(), http.StatusForbidden)
		case errors.Is(err, ErrAlreadyMember):
			http.Error(w, err.Error(), http.StatusConflict)
		case err != nil:
			log.Printf("join group %d user %d: %v", groupID, userID, err)
			http.Error(w, "internal error", http.StatusInternalServerError)
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	})
	mux.HandleFunc("POST /groups", func(w http.ResponseWriter, r *http.Request) {
		userID, ok := signedIn(w, r)
		if !ok {
			return
		}
		if db == nil {
			http.Error(w, errNoDatabase.Error(), http.StatusServiceUnavailable)
			return
		}
		var body struct {
			Name      string `json:"name"`
			IsPrivate bool   `json:"is_private"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || strings.TrimSpace(body.Name) == "" {
			http.Error(w, "group name required", http.StatusBadRequest)
			return
		}

		id, code, err := CreateGroup(r.Context(), db, userID, strings.TrimSpace(body.Name), body.IsPrivate)
		switch {
		case errors.Is(err, ErrGroupNameTaken):
			http.Error(w, err.Error(), http.StatusConflict)
		case err != nil:
			log.Printf("create group: %v", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
		default:
			writeJSON(w, map[string]any{"id": id, "is_private": body.IsPrivate, "invite_code": code})
		}
	})
	// The signed-in user's groups with member counts.
	mux.HandleFunc("GET /me/groups", func(w http.ResponseWriter, r *http.Request) {
		userID, ok := signedIn(w, r)
		if !ok {
			return
		}
		if db == nil {
			http.Error(w, errNoDatabase.Error(), http.StatusServiceUnavailable)
			return
		}
		groups, err := MyGroups(r.Context(), db, userID)
		if err != nil {
			log.Printf("my groups:%v", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		writeJSON(w, groups)
	})

	mux.HandleFunc("POST /groups/{id}/leave", func(w http.ResponseWriter, r *http.Request) {
		userID, ok := signedIn(w, r)
		if !ok {
			return
		}

		if db == nil {
			http.Error(w, errNoDatabase.Error(), http.StatusServiceUnavailable)
			return
		}

		groupID, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil || groupID <= 0 {
			http.Error(w, "invalid group id", http.StatusBadRequest)
			return
		}

		err = LeaveGroup(r.Context(), db, userID, groupID)

		switch {
		case errors.Is(err, ErrNotGroupMember):
			http.Error(w, err.Error(), http.StatusForbidden)
		case errors.Is(err, ErrNoSuchGroup):
			http.Error(w, err.Error(), http.StatusNotFound)
		case errors.Is(err, ErrGroupOwnerCannotLeave):
			http.Error(w, err.Error(), http.StatusConflict)
		case err != nil:
			log.Printf("leave group %d user %d: %v", groupID, userID, err)
			http.Error(w, "internal error", http.StatusInternalServerError)
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	})

	mux.HandleFunc("POST /groups/{id}/members/{memberID}/remove", func(w http.ResponseWriter, r *http.Request) {
		userID, ok := signedIn(w, r)
		if !ok {
			return
		}

		if db == nil {
			http.Error(w, errNoDatabase.Error(), http.StatusServiceUnavailable)
			return
		}

		groupID, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil || groupID <= 0 {
			http.Error(w, "invalid group id", http.StatusBadRequest)
			return
		}

		memberID, err := strconv.ParseInt(r.PathValue("memberID"), 10, 64)
		if err != nil || memberID <= 0 {
			http.Error(w, "invalid member id", http.StatusBadRequest)
			return
		}

		err = RemoveGroupMember(r.Context(), db, userID, groupID, memberID)

		switch {
		case errors.Is(err, ErrNoSuchGroup):
			http.Error(w, err.Error(), http.StatusNotFound)
		case errors.Is(err, ErrNotGroupOwner):
			http.Error(w, err.Error(), http.StatusForbidden)
		case errors.Is(err, ErrCannotRemoveOwner):
			http.Error(w, err.Error(), http.StatusConflict)
		case errors.Is(err, ErrNotGroupMember):
			http.Error(w, "user is not a member of this group", http.StatusNotFound)
		case err != nil:
			log.Printf("remove member %d from group %d by user %d: %v", memberID, groupID, userID, err)
			http.Error(w, "internal error", http.StatusInternalServerError)
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	})

	mux.HandleFunc("GET /groups/{id}/members", func(w http.ResponseWriter, r *http.Request) {
		userID, ok := signedIn(w, r)
		if !ok {
			return
		}

		if db == nil {
			http.Error(w, errNoDatabase.Error(), http.StatusServiceUnavailable)
			return
		}

		groupID, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil || groupID <= 0 {
			http.Error(w, "invalid group id", http.StatusBadRequest)
			return
		}

		members, err := GetGroupMembers(r.Context(), db, userID, groupID)

		switch {
		case errors.Is(err, ErrNoSuchGroup):
			http.Error(w, err.Error(), http.StatusNotFound)
		case errors.Is(err, ErrPrivateGroupAccess):
			http.Error(w, err.Error(), http.StatusForbidden)
		case err != nil:
			log.Printf("group %d members requested by user %d: %v", groupID, userID, err)
			http.Error(w, "internal error", http.StatusInternalServerError)
		default:
			writeJSON(w, members)
		}
	})

	mux.HandleFunc("POST /groups/{id}/owner", func(w http.ResponseWriter, r *http.Request) {
		userID, ok := signedIn(w, r)
		if !ok {
			return
		}

		if db == nil {
			http.Error(w, errNoDatabase.Error(), http.StatusServiceUnavailable)
			return
		}

		groupID, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil || groupID <= 0 {
			http.Error(w, "invalid group id", http.StatusBadRequest)
			return
		}

		var body struct {
			UserID int64 `json:"user_id"`
		}

		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.UserID <= 0 {
			http.Error(w, "valid new owner user id required", http.StatusBadRequest)
			return
		}

		err = TransferGroupOwnership(r.Context(), db, userID, groupID, body.UserID)

		switch {
		case errors.Is(err, ErrNoSuchGroup):
			http.Error(w, err.Error(), http.StatusNotFound)
		case errors.Is(err, ErrNotGroupOwner):
			http.Error(w, err.Error(), http.StatusForbidden)
		case errors.Is(err, ErrAlreadyGroupOwner):
			http.Error(w, err.Error(), http.StatusConflict)
		case errors.Is(err, ErrNotGroupMember):
			http.Error(w, "new owner must already be a group member", http.StatusBadRequest)
		case err != nil:
			log.Printf("transfer group %d ownership by user %d: %v", groupID, userID, err)
			http.Error(w, "internal error", http.StatusInternalServerError)
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	})

	mux.HandleFunc("DELETE /groups/{id}", func(w http.ResponseWriter, r *http.Request) {
		userID, ok := signedIn(w, r)
		if !ok {
			return
		}

		if db == nil {
			http.Error(w, errNoDatabase.Error(), http.StatusServiceUnavailable)
			return
		}

		groupID, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil || groupID <= 0 {
			http.Error(w, "invalid group id", http.StatusBadRequest)
			return
		}

		err = DeleteGroup(r.Context(), db, userID, groupID)

		switch {
		case errors.Is(err, ErrNoSuchGroup):
			http.Error(w, err.Error(), http.StatusNotFound)
		case errors.Is(err, ErrNotGroupOwner):
			http.Error(w, err.Error(), http.StatusForbidden)
		case err != nil:
			log.Printf("delete group %d by user %d: %v", groupID, userID, err)
			http.Error(w, "internal error", http.StatusInternalServerError)
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	})

	mux.HandleFunc("GET /groups", func(w http.ResponseWriter, r *http.Request) {
		_, ok := signedIn(w, r)
		if !ok {
			return
		}

		if db == nil {
			http.Error(w, errNoDatabase.Error(), http.StatusServiceUnavailable)
			return
		}

		search := strings.TrimSpace(r.URL.Query().Get("search"))
		groups, err := GetPublicGroups(r.Context(), db, search)
		if err != nil {
			log.Printf("public groups: %v", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}

		writeJSON(w, groups)
	})

	return mux
}

func main() {
	ctx := context.Background()

	// Verifying ID tokens only needs the project ID and Google's public signing
	// keys, so no service-account credentials are required to run the backend.
	app, err := firebase.NewApp(ctx, &firebase.Config{
		ProjectID: "swe-project-auth",
	}, option.WithoutAuthentication())
	if err != nil {
		log.Fatalf("Firebase setup failed: %v", err)
	}

	authClient, err := app.Auth(ctx)
	if err != nil {
		log.Fatalf("Firebase authentication setup failed: %v", err)
	}

	var db *sql.DB
	if url := os.Getenv("DATABASE_URL"); url != "" {
		if db, err = sql.Open("pgx", url); err != nil {
			log.Fatal(err)
		}
		if err := Migrate(ctx, db); err != nil {
			log.Fatalf("migrate: %v", err)
		}
		log.Println("Database migrated")
		currentUser = firebaseUser(authClient, db)
		var botUserID int64
		if raw := strings.TrimSpace(os.Getenv("LIQUIDITY_BOT_USER_ID")); raw != "" {
			botUserID, err = strconv.ParseInt(raw, 10, 64)
			if err != nil || botUserID <= 0 {
				log.Fatal("invalid LIQUIDITY_BOT_USER_ID")
			}
		} else {
			if err := db.QueryRowContext(ctx, `SELECT id FROM users WHERE firebase_uid = 'octave-system-liquidity' AND is_bot`).Scan(&botUserID); err != nil {
				log.Fatalf("liquidity bot setup: %v", err)
			}
		}
		liquidityBotUserID = botUserID
		if err := retireBotQuotes(ctx, db, botUserID); err != nil {
			log.Fatalf("retire standing bot quotes: %v", err)
		}
		go RunBots(ctx, db, botUserID)
	} else {
		log.Println("DATABASE_URL not set: sign-in and trading return 503 until it is set")
		currentUser = func(*http.Request) (int64, error) { return 0, errNoDatabase }
	}

	server := &http.Server{
		Addr:              ":8080",
		Handler:           withFailureLogging(routes(db)),
		ReadHeaderTimeout: 5 * time.Second,
	}

	log.Println("Backend listening on http://localhost:8080")
	log.Fatal(server.ListenAndServe())
}
