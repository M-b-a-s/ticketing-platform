//go:build integration

package integration

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/M-b-a-s/ticketing-platform/internal/auth"
	"github.com/M-b-a-s/ticketing-platform/internal/orders"
	"github.com/M-b-a-s/ticketing-platform/internal/platform/uuidx"
)

func decode(rec *httptest.ResponseRecorder) map[string]any {
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return out
}

// THE PHASE 4 EXIT TEST, THROUGH THE REAL ROUTER: 10 tickets, 100 buyers, and every
// buyer's request sent twice at the same moment (a retry storm), run with -race.
func TestTenTicketsHundredBuyersThroughTheAPI(t *testing.T) {
	e := newEnv(t)
	event, types := onSale(t, e.pool, e.q, "http100", 10, "General")
	buyers := makeBuyers(t, e.q, 100)
	path := "/v1/events/" + uuidx.String(event) + "/orders"
	body := orderBody(types[0].ID, 1)

	type result struct {
		status   int
		orderID  string
		code     string
		replayed bool
	}
	results := make([]result, 200)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < 200; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			buyer := buyers[i%100] // requests i and i+100 are two copies of one buyer's purchase
			token, _, _ := e.tm.Issue(uuidx.String(buyer), uuidx.String(buyer), auth.RoleCustomer)
			<-start
			rec := e.send(token, http.MethodPost, path, body,
				map[string]string{"Idempotency-Key": fmt.Sprintf("buyer-%03d-purchase", i%100)})
			out := decode(rec)
			id, _ := out["id"].(string)
			results[i] = result{rec.Code, id, errCode(out), rec.Header().Get("Idempotent-Replayed") == "true"}
		}(i)
	}
	close(start)
	wg.Wait()

	created, soldOut, replays := 0, 0, 0
	orderIDs := map[string]bool{}
	for _, r := range results {
		switch {
		case r.status == http.StatusCreated:
			created++
			orderIDs[r.orderID] = true
			if r.replayed {
				replays++
			}
		case r.status == http.StatusConflict && r.code == "sold_out":
			soldOut++
		default:
			t.Errorf("unexpected response: %+v", r)
		}
	}

	// 10 buyers win. Each gets two 201s (the original and its replay); 90 buyers get two 409s.
	if len(orderIDs) != 10 || created != 20 || replays != 10 || soldOut != 180 {
		t.Fatalf("want 10 orders, 20 created responses (10 of them replays) and 180 sold_out; got %d orders, %d created, %d replays, %d sold_out",
			len(orderIDs), created, replays, soldOut)
	}
	if n := countRows(t, e.pool, `SELECT count(*) FROM orders`); n != 10 {
		t.Fatalf("a retry storm must not create extra orders, found %d", n)
	}
	if got := stockLeft(t, e.q, event, types[0].ID); got != 0 {
		t.Fatalf("all 10 tickets should be held, %d left", got)
	}
	assertLiveStock(t, e.pool, e.q, event, types[0].ID, 10)
}

// One event, four people and the worker, start to finish.
func TestTheWholeBuyerJourney(t *testing.T) {
	e := newEnv(t)
	organizer := e.signup("organizer@example.com", auth.RoleOrganizer)
	alice := e.signup("alice@example.com", auth.RoleCustomer)
	bob := e.signup("bob@example.com", auth.RoleCustomer)
	carol := e.signup("carol@example.com", auth.RoleCustomer)
	sweeper := newSweeper(e.pool, 100)
	now := time.Now().UTC()

	// ---- the organizer builds and publishes an event ----
	out := e.want("create the event", 201, organizer.token, "POST", "/v1/manage/events", map[string]any{
		"title": "Lagos Jazz Night", "venue_name": "Eko Hotel",
		"starts_at": now.Add(48 * time.Hour).Format(time.RFC3339),
		"ends_at":   now.Add(52 * time.Hour).Format(time.RFC3339),
	})
	eventID := e.str(out, "id")
	eventUUID, _ := uuidx.Parse(eventID)
	manage := "/v1/manage/events/" + eventID

	addType := func(name string, price, stock int) pgtype.UUID {
		out := e.want("add "+name, 201, organizer.token, "POST", manage+"/ticket-types", map[string]any{
			"name": name, "price_kobo": price, "total_quantity": stock, "max_per_order": 5,
			"sales_start": now.Add(-time.Hour).Format(time.RFC3339),
			"sales_end":   now.Add(24 * time.Hour).Format(time.RFC3339),
		})
		id, _ := uuidx.Parse(e.str(out, "id"))
		return id
	}
	general := addType("General", 500000, 10)
	vip := addType("VIP", 2000000, 2)
	e.want("publish", 200, organizer.token, "POST", manage+"/publish", nil)

	// ---- helpers for the buyers' side ----
	left := func(id pgtype.UUID) int32 { return stockLeft(t, e.q, eventUUID, id) }
	salesStatus := func(id pgtype.UUID) string { // what a browsing stranger sees
		out := e.want("public ticket types", 200, "", "GET", "/v1/events/"+eventID+"/ticket-types", nil)
		items, _ := out["items"].([]any)
		for _, it := range items {
			if m, _ := it.(map[string]any); m["id"] == uuidx.String(id) {
				return m["sales_status"].(string)
			}
		}
		t.Fatalf("ticket type %s is missing from the public list", uuidx.String(id))
		return ""
	}
	buy := func(label string, want int, who account, key string, lines ...orders.Line) *httptest.ResponseRecorder {
		t.Helper()
		items := make([]map[string]any, 0, len(lines))
		for _, l := range lines {
			items = append(items, map[string]any{"ticket_type_id": uuidx.String(l.TicketTypeID), "quantity": l.Quantity})
		}
		rec := e.send(who.token, http.MethodPost, "/v1/events/"+eventID+"/orders",
			map[string]any{"items": items}, map[string]string{"Idempotency-Key": key})
		if rec.Code != want {
			t.Fatalf("%s: want %d, got %d (%s)", label, want, rec.Code, rec.Body)
		}
		return rec
	}
	line := func(id pgtype.UUID, qty int) orders.Line { return orders.Line{TicketTypeID: id, Quantity: qty} }

	// ---- a stranger browses ----
	e.want("the public event page", 200, "", "GET", "/v1/events/"+eventID, nil)
	if salesStatus(general) != "on_sale" || salesStatus(vip) != "on_sale" {
		t.Fatal("both ticket types should be on sale")
	}

	// ---- Alice buys 2 General and 1 VIP in one order, then her app retries ----
	rec := buy("alice buys", 201, alice, "alice-purchase-1", line(general, 2), line(vip, 1))
	aliceOrder := decode(rec)
	if aliceOrder["total_kobo"] != float64(2*500000+2000000) || len(aliceOrder["items"].([]any)) != 2 {
		t.Fatalf("unexpected order: %v", aliceOrder)
	}
	if left(general) != 8 || left(vip) != 1 {
		t.Fatalf("her tickets should be held: %d General and %d VIP left", left(general), left(vip))
	}
	rec = buy("alice's app retries", 201, alice, "alice-purchase-1", line(general, 2), line(vip, 1))
	if rec.Header().Get("Idempotent-Replayed") != "true" || decode(rec)["id"] != aliceOrder["id"] || left(general) != 8 {
		t.Fatal("the retry must return the same order and take nothing more")
	}

	// ---- Bob asks for more VIP than exists: the whole order fails, even its General line ----
	rec = buy("bob over-asks", 409, bob, "bob-purchase-1", line(general, 1), line(vip, 2))
	if errCode(decode(rec)) != "sold_out" || left(general) != 8 || left(vip) != 1 {
		t.Fatalf("a failed order must take nothing: %d General and %d VIP left", left(general), left(vip))
	}

	// ---- Bob takes the last VIP; the public sees it sell out ----
	bobOrder := decode(buy("bob buys the last VIP", 201, bob, "bob-purchase-2", line(vip, 1)))
	if salesStatus(vip) != "sold_out" || salesStatus(general) != "on_sale" {
		t.Fatal("VIP should now show as sold out, General still on sale")
	}
	buy("nobody can buy sold-out VIP", 409, carol, "carol-purchase-0", line(vip, 1))

	// ---- Alice changes her mind: cancelling returns her tickets, and VIP is on sale again ----
	aliceID := e.str(aliceOrder, "id")
	out = e.want("alice cancels", 200, alice.token, "POST", "/v1/orders/"+aliceID+"/cancel", nil)
	if out["status"] != "cancelled" || left(general) != 10 || left(vip) != 1 {
		t.Fatalf("her stock must come back: %v, %d General, %d VIP", out["status"], left(general), left(vip))
	}
	if salesStatus(vip) != "on_sale" {
		t.Fatal("the released VIP ticket should be on sale again")
	}

	// ---- Carol gets it ----
	carolOrder := decode(buy("carol buys the released VIP", 201, carol, "carol-purchase-1", line(vip, 1)))
	if salesStatus(vip) != "sold_out" {
		t.Fatal("VIP should be sold out again")
	}

	// ---- Bob never pays; the worker expires his order and the ticket returns ----
	bobID := e.str(bobOrder, "id")
	if _, err := e.pool.Exec(ctx, `UPDATE orders SET expires_at = now() - interval '1 minute' WHERE id = $1`, bobID); err != nil {
		t.Fatal(err)
	}
	if n, err := sweeper.SweepOnce(ctx); err != nil || n != 1 {
		t.Fatalf("the sweep should expire exactly Bob's order, got %d (%v)", n, err)
	}
	if got := e.want("bob reads his order", 200, bob.token, "GET", "/v1/orders/"+bobID, nil)["status"]; got != "expired" {
		t.Fatalf("want expired, got %v", got)
	}
	if left(vip) != 1 || salesStatus(vip) != "on_sale" {
		t.Fatal("his VIP ticket must be back on sale")
	}
	out = e.want("bob cannot cancel an expired order", 409, bob.token, "POST", "/v1/orders/"+bobID+"/cancel", nil)
	if errCode(out) != "order_expired" {
		t.Fatalf("want order_expired, got %v", out)
	}

	// ---- Carol pays (simulated; real payments are Stage 5). Paid orders are final ----
	carolID := e.str(carolOrder, "id")
	if _, err := e.pool.Exec(ctx, `UPDATE orders SET status = 'paid', paid_at = now(), expires_at = now() - interval '1 hour' WHERE id = $1`, carolID); err != nil {
		t.Fatal(err)
	}
	if n, err := sweeper.SweepOnce(ctx); err != nil || n != 0 {
		t.Fatalf("the sweeper must never touch a paid order, expired %d (%v)", n, err)
	}
	out = e.want("a paid order cannot be cancelled", 409, carol.token, "POST", "/v1/orders/"+carolID+"/cancel", nil)
	if errCode(out) != "order_not_cancellable" {
		t.Fatalf("want order_not_cancellable, got %v", out)
	}

	// ---- everyone sees only their own orders ----
	e.want("alice cannot read carol's order", 404, alice.token, "GET", "/v1/orders/"+carolID, nil)
	if hasID(e.want("carol's list", 200, carol.token, "GET", "/v1/orders", nil), aliceID) {
		t.Fatal("Carol can see Alice's order")
	}

	// ---- the organizer cancels the event: nothing is on sale, and Carol's paid order is untouched ----
	e.want("organizer cancels the event", 200, organizer.token, "POST", manage+"/cancel", nil)
	if got := e.want("public event page", 200, "", "GET", "/v1/events/"+eventID, nil)["status"]; got != "cancelled" {
		t.Fatalf("want cancelled, got %v", got)
	}
	items, _ := e.want("public ticket types", 200, "", "GET", "/v1/events/"+eventID+"/ticket-types", nil)["items"].([]any)
	if len(items) != 0 {
		t.Fatalf("a cancelled event has nothing on sale, got %v", items)
	}
	buy("nobody can buy a cancelled event", 409, alice, "alice-purchase-2", line(general, 1))
	if got := e.want("carol's order", 200, carol.token, "GET", "/v1/orders/"+carolID, nil)["status"]; got != "paid" {
		t.Fatalf("cancelling the event must not rewrite Carol's paid order (refunds are Stage 5), got %v", got)
	}

	// ---- and the books balance for every ticket type ----
	assertLiveStock(t, e.pool, e.q, eventUUID, general, 10) // nothing live: Alice cancelled
	assertLiveStock(t, e.pool, e.q, eventUUID, vip, 2)      // Carol's paid ticket is the one live line
}