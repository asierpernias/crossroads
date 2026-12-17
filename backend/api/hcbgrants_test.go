package api_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/scherepi/crossroads-backend/api"
	"github.com/scherepi/crossroads-backend/auth"
	"github.com/scherepi/crossroads-backend/db"
	"github.com/scherepi/crossroads-backend/hcb"
)

// fakeHCB stands in for HCB: nothing in the tests may reach the real one,
// where every grant is real money.
type fakeHCB struct {
	mu        sync.Mutex
	sent      []hcb.NewCardGrant
	tokens    []string // the access token each grant was sent with
	failNext  error    // CreateCardGrant returns this once, without making a grant
	loseNext  error    // CreateCardGrant makes the grant, then returns this once
	refreshes int
	n         int
	revoked   []string
	meRefused bool // Me answers 403, as HCB does for the app's restricted card_grants scopes
}

func (f *fakeHCB) Revoke(ctx context.Context, token string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.revoked = append(f.revoked, token)
	return nil
}

func (f *fakeHCB) AuthorizeURL(state string) string {
	return "https://hcb.test/api/v4/oauth/authorize?state=" + url.QueryEscape(state)
}

func (f *fakeHCB) Exchange(ctx context.Context, code string) (hcb.Token, error) {
	if code != "good-code" {
		return hcb.Token{}, &hcb.Error{Status: 400, Message: "invalid_grant"}
	}
	return hcb.Token{AccessToken: "access-1", RefreshToken: "refresh-1", ExpiresAt: time.Now().Add(time.Hour)}, nil
}

func (f *fakeHCB) Refresh(ctx context.Context, refreshToken string) (hcb.Token, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.refreshes++
	if refreshToken != fmt.Sprintf("refresh-%d", f.refreshes) {
		return hcb.Token{}, &hcb.Error{Status: 400, Message: "invalid_grant"}
	}
	n := f.refreshes + 1
	return hcb.Token{AccessToken: fmt.Sprintf("access-%d", n), RefreshToken: fmt.Sprintf("refresh-%d", n), ExpiresAt: time.Now().Add(time.Hour)}, nil
}

func (f *fakeHCB) Me(ctx context.Context, accessToken string) (hcb.User, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.meRefused {
		return hcb.User{}, &hcb.Error{Status: 403, Message: "not_authorized"}
	}
	return hcb.User{Name: "Org Manager", Email: "manager@example.com"}, nil
}

func (f *fakeHCB) CreateCardGrant(ctx context.Context, accessToken, org string, g hcb.NewCardGrant) (hcb.CardGrant, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if org != "ysws-crossroads" {
		return hcb.CardGrant{}, &hcb.Error{Status: 404, Message: "not_found"}
	}
	if err := f.failNext; err != nil {
		f.failNext = nil
		return hcb.CardGrant{}, err
	}
	f.n++
	f.sent = append(f.sent, g)
	f.tokens = append(f.tokens, accessToken)
	if err := f.loseNext; err != nil {
		f.loseNext = nil
		return hcb.CardGrant{}, err
	}
	return hcb.CardGrant{ID: fmt.Sprintf("cdg_%d", f.n), AmountCents: g.AmountCents, Email: g.Email, Status: "active"}, nil
}

func (f *fakeHCB) ListCardGrants(ctx context.Context, accessToken, org string) ([]hcb.CardGrant, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []hcb.CardGrant
	for i, g := range f.sent {
		out = append(out, hcb.CardGrant{ID: fmt.Sprintf("cdg_%d", i+1), AmountCents: g.AmountCents, Email: g.Email})
	}
	return out, nil
}

func (f *fakeHCB) grants() []hcb.NewCardGrant {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]hcb.NewCardGrant(nil), f.sent...)
}

type hcbOrder struct {
	ID       int64  `json:"id"`
	Status   string `json:"status"`
	Notes    string `json:"notes"`
	HCBGrant *struct {
		ID     int64  `json:"id"`
		Status string `json:"status"`
		HCBID  string `json:"hcb_id"`
	} `json:"hcb_grant"`
}

type hcbGrant struct {
	ID            int64  `json:"id"`
	Status        string `json:"status"`
	HCBID         string `json:"hcb_id"`
	Error         string `json:"error"`
	AmountCents   int    `json:"amount_cents"`
	Email         string `json:"email"`
	NeedsChecking bool   `json:"needs_checking"`
}

// withHCB gives the env a fake HCB and connects it, as superadmin, the way
// a superadmin would in the browser.
func (e *env) withHCB(t *testing.T, superadmin *db.User) *fakeHCB {
	t.Helper()
	fake := &fakeHCB{}
	e.api.HCB, e.api.HCBOrg, e.api.HCBTokenKey = fake, "ysws-crossroads", api.HCBTokenKey("test secret")
	e.withHCBAgain(t, superadmin, fake)
	return fake
}

// withHCBAgain connects HCB as superadmin, the way they would in the
// browser.
func (e *env) withHCBAgain(t *testing.T, superadmin *db.User, fake *fakeHCB) {
	t.Helper()
	req := httptest.NewRequest("GET", "/api/admin/hcb/connect", nil).WithContext(auth.WithUser(context.Background(), superadmin))
	rec := httptest.NewRecorder()
	e.router.ServeHTTP(rec, req)
	if rec.Code != http.StatusFound {
		t.Fatalf("connect: %d %s", rec.Code, rec.Body)
	}
	loc, _ := url.Parse(rec.Header().Get("Location"))
	state := loc.Query().Get("state")
	cookies := rec.Result().Cookies()

	callback := func(state, code string) string {
		req := httptest.NewRequest("GET", "/api/admin/hcb/callback?code="+code+"&state="+url.QueryEscape(state), nil).
			WithContext(auth.WithUser(context.Background(), superadmin))
		for _, c := range cookies {
			req.AddCookie(c)
		}
		rec := httptest.NewRecorder()
		e.router.ServeHTTP(rec, req)
		if rec.Code != http.StatusFound {
			t.Fatalf("callback: %d %s", rec.Code, rec.Body)
		}
		return rec.Header().Get("Location")
	}
	if got := callback("someone-elses-state", "good-code"); strings.Contains(got, "hcb=connected") {
		t.Fatal("connected with the wrong state")
	}
	if got := callback(state, "good-code"); got != "/admin?tab=orders&view=grants&hcb=connected" {
		t.Fatalf("callback went to %q", got)
	}
}

func ptr[T any](v T) *T { return &v }

// grantSetup makes a grant item with HCB settings, a second grant item, and
// someone who bought 3 pieces of the first in two orders and 1 of the
// second.
func (e *env) grantSetup(t *testing.T, admin *db.User) (item, other shopItem, buyer *db.User, orders []int64, otherOrder int64) {
	t.Helper()
	item = e.newItem(t, admin, map[string]any{"kind": "grant", "name": "Project grant", "price": 1, "grant_cents_per_hour": 650, "hcb": map[string]any{
		"purpose": "  Crossroads project  ", "merchant_lock": " m1 , m2,", "expiry_days": 90, "one_time_use": true,
		"invite_message": "Here's your grant!",
	}})
	other = e.newItem(t, admin, map[string]any{"kind": "grant", "name": "Other grant", "price": 1, "grant_cents_per_hour": 650})
	buyer = e.verifiedUser(t, admin, "UBUYER", 500)
	if _, err := e.pool.Exec(context.Background(), "update users set email = 'Buyer@Example.com ' where id = $1", buyer.ID); err != nil {
		t.Fatal(err)
	}
	for _, q := range []int{2, 1} {
		status, o := e.buy(t, buyer, item, map[string]any{"quantity": q})
		if status != http.StatusCreated {
			t.Fatalf("buying: %d %+v", status, o)
		}
		orders = append(orders, o.ID)
	}
	status, o := e.buy(t, buyer, other, map[string]any{"quantity": 1})
	if status != http.StatusCreated {
		t.Fatalf("buying: %d %+v", status, o)
	}
	return item, other, buyer, orders, o.ID
}

func (e *env) adminOrders(t *testing.T, admin *db.User) map[int64]hcbOrder {
	t.Helper()
	var list []hcbOrder
	e.mustCall(t, admin, http.StatusOK, "GET", "/api/admin/orders", nil, &list)
	out := map[int64]hcbOrder{}
	for _, o := range list {
		out[o.ID] = o
	}
	return out
}

func TestHCBGrantSettingsPerItem(t *testing.T) {
	e := newEnv(t)
	admin := e.newAdmin(t)
	item, _, _, _, _ := e.grantSetup(t, admin)

	var items []struct {
		ID  int64 `json:"id"`
		HCB *struct {
			Purpose      *string `json:"purpose"`
			MerchantLock *string `json:"merchant_lock"`
			ExpiryDays   *int    `json:"expiry_days"`
			OneTimeUse   bool    `json:"one_time_use"`
		} `json:"hcb"`
	}
	e.mustCall(t, admin, http.StatusOK, "GET", "/api/admin/shop-items", nil, &items)
	for _, i := range items {
		if i.ID != item.ID {
			continue
		}
		if i.HCB == nil || *i.HCB.Purpose != "Crossroads project" || *i.HCB.MerchantLock != "m1,m2" || *i.HCB.ExpiryDays != 90 || !i.HCB.OneTimeUse {
			t.Errorf("settings: %+v", i.HCB)
		}
	}

	for _, body := range []map[string]any{
		{"hcb": map[string]any{"purpose": strings.Repeat("x", 31)}},
		{"hcb": map[string]any{"expiry_days": 731}},
		{"hcb": map[string]any{"expiry_days": 0}},
	} {
		e.mustCall(t, admin, http.StatusUnprocessableEntity, "PATCH", "/api/admin/shop-items/"+itoa(item.ID), body, nil)
	}
	e.mustCall(t, admin, http.StatusUnprocessableEntity, "POST", "/api/admin/shop-items",
		map[string]any{"kind": "physical", "name": "Sticker", "price": 5, "hcb": map[string]any{"purpose": "no"}}, nil)

	// Clearing the purpose falls back to the default.
	e.mustCall(t, admin, http.StatusOK, "PATCH", "/api/admin/shop-items/"+itoa(item.ID), map[string]any{"hcb": map[string]any{"purpose": ""}}, nil)
	gs, err := e.queries.GetHCBGrantSettings(context.Background(), item.ID)
	if err != nil || gs.Purpose != nil || gs.MerchantLock != nil {
		t.Errorf("after clearing: %+v %v", gs, err)
	}
}

func TestSendHCBGrantByHand(t *testing.T) {
	e := newEnv(t)
	super := e.newSuperadmin(t)
	admin := e.newAdmin(t)
	_, _, buyer, orders, otherOrder := e.grantSetup(t, admin)

	// Before HCB is connected there's nothing to send with.
	e.mustCall(t, admin, http.StatusConflict, "POST", "/api/admin/hcb/grants", map[string]any{"order_ids": orders}, nil)
	fake := e.withHCB(t, super)

	// One grant is one item's orders.
	e.mustCall(t, admin, http.StatusUnprocessableEntity, "POST", "/api/admin/hcb/grants", map[string]any{"order_ids": append(orders, otherOrder)}, nil)
	if len(fake.grants()) != 0 {
		t.Fatal("sent a grant mixing items")
	}

	var g hcbGrant
	e.mustCall(t, admin, http.StatusOK, "POST", "/api/admin/hcb/grants", map[string]any{"order_ids": orders}, &g)
	if g.Status != "sent" || g.HCBID != "cdg_1" || g.AmountCents != 1500 || g.Email != "buyer@example.com" {
		t.Fatalf("grant: %+v", g)
	}
	sent := fake.grants()
	if len(sent) != 1 {
		t.Fatalf("sent %d grants", len(sent))
	}
	want := time.Now().UTC().AddDate(0, 0, 90).Format(time.DateOnly)
	if s := sent[0]; s.AmountCents != 1500 || s.Email != "buyer@example.com" || s.Purpose != "Crossroads project" ||
		s.MerchantLock != "m1,m2" || !s.OneTimeUse || s.ExpirationAt != want || s.InviteMessage != "Here's your grant!" || s.Instructions != "Only use this to buy the item(s) it's for, and make sure you add your receipt!" {
		t.Errorf("HCB got %+v", s)
	}
	list := e.adminOrders(t, admin)
	for _, id := range orders {
		o := list[id]
		if o.Status != "fulfilled" || o.HCBGrant == nil || o.HCBGrant.HCBID != "cdg_1" || !strings.Contains(o.Notes, "cdg_1") {
			t.Errorf("order %d: %+v", id, o)
		}
	}
	// Sending them again does nothing.
	e.mustCall(t, admin, http.StatusConflict, "POST", "/api/admin/hcb/grants", map[string]any{"order_ids": orders}, nil)

	// The other item's settings are HCB's defaults, with its name as the
	// purpose and Crossroads' own invite message and instructions.
	e.mustCall(t, admin, http.StatusOK, "POST", "/api/admin/hcb/grants", map[string]any{"order_ids": []int64{otherOrder}}, &g)
	if s := fake.grants()[1]; s.Purpose != "Other grant" || s.ExpirationAt != "" || s.MerchantLock != "" || s.AmountCents != 500 ||
		s.InviteMessage != "Thank you for participating in Crossroads!" || s.Instructions != "Only use this to buy the item(s) it's for, and make sure you add your receipt!" {
		t.Errorf("HCB got %+v", s)
	}

	// Nobody sends a grant to themselves.
	if _, err := e.pool.Exec(context.Background(), "update users set role = 'admin' where id = $1", buyer.ID); err != nil {
		t.Fatal(err)
	}
	buyer.Role = db.UserRoleAdmin
	item2 := e.newItem(t, admin, map[string]any{"kind": "grant", "name": "Third", "price": 1, "grant_cents_per_hour": 650})
	_, o := e.buy(t, buyer, item2, map[string]any{"quantity": 1})
	e.mustCall(t, buyer, http.StatusUnprocessableEntity, "POST", "/api/admin/hcb/grants", map[string]any{"order_ids": []int64{o.ID}}, nil)
}

func TestHCBGrantRefusedAndUnknown(t *testing.T) {
	e := newEnv(t)
	super := e.newSuperadmin(t)
	admin := e.newAdmin(t)
	_, _, _, orders, otherOrder := e.grantSetup(t, admin)
	fake := e.withHCB(t, super)

	// HCB turning it down means nothing was sent: the orders go back.
	fake.failNext = &hcb.Error{Status: 422, Message: "invalid_operation: insufficient funds"}
	var g hcbGrant
	e.mustCall(t, admin, http.StatusOK, "POST", "/api/admin/hcb/grants", map[string]any{"order_ids": orders}, &g)
	if g.Status != "failed" || !strings.Contains(g.Error, "insufficient funds") {
		t.Fatalf("grant: %+v", g)
	}
	list := e.adminOrders(t, admin)
	for _, id := range orders {
		if o := list[id]; o.Status != "pending" || o.HCBGrant != nil {
			t.Errorf("order %d after a refusal: %+v", id, o)
		}
	}

	// A timeout doesn't say whether HCB made it, so the orders are held.
	fake.failNext = errors.New("context deadline exceeded")
	e.mustCall(t, admin, http.StatusOK, "POST", "/api/admin/hcb/grants", map[string]any{"order_ids": orders}, &g)
	if g.Status != "unknown" || !g.NeedsChecking {
		t.Fatalf("grant: %+v", g)
	}
	e.mustCall(t, admin, http.StatusConflict, "PATCH", "/api/admin/orders/"+itoa(orders[0]), map[string]any{"status": "cancelled"}, nil)
	e.mustCall(t, admin, http.StatusConflict, "PATCH", "/api/admin/orders/"+itoa(orders[0]), map[string]any{"status": "fulfilled"}, nil)
	e.mustCall(t, admin, http.StatusConflict, "POST", "/api/admin/hcb/grants", map[string]any{"order_ids": orders}, nil)

	// An admin checks HCB: matches are the same email and amount.
	e.mustCall(t, admin, http.StatusOK, "POST", "/api/admin/hcb/grants", map[string]any{"order_ids": []int64{otherOrder}}, nil) // cdg_1, $5
	var matches []hcb.CardGrant
	e.mustCall(t, admin, http.StatusOK, "GET", "/api/admin/hcb/grants/"+itoa(g.ID)+"/matches", nil, &matches)
	if len(matches) != 0 {
		t.Errorf("matches for a $15 grant: %+v", matches)
	}

	// It wasn't made: the orders go back in the queue, and it's settled.
	e.mustCall(t, admin, http.StatusUnprocessableEntity, "POST", "/api/admin/hcb/grants/"+itoa(g.ID)+"/resolve", map[string]any{"status": "sent", "hcb_id": "nope"}, nil)
	e.mustCall(t, admin, http.StatusOK, "POST", "/api/admin/hcb/grants/"+itoa(g.ID)+"/resolve", map[string]any{"status": "failed"}, &g)
	if g.Status != "failed" {
		t.Fatalf("grant: %+v", g)
	}
	e.mustCall(t, admin, http.StatusConflict, "POST", "/api/admin/hcb/grants/"+itoa(g.ID)+"/resolve", map[string]any{"status": "failed"}, nil)

	// Another unknown one that HCB did make (cdg_2).
	fake.loseNext = errors.New("connection reset")
	e.mustCall(t, admin, http.StatusOK, "POST", "/api/admin/hcb/grants", map[string]any{"order_ids": orders}, &g)
	if g.Status != "unknown" {
		t.Fatalf("grant: %+v", g)
	}
	// HCB has it, so it can't be marked never made, and a made-up ID or one
	// that's already another grant can't be marked sent.
	e.mustCall(t, admin, http.StatusConflict, "POST", "/api/admin/hcb/grants/"+itoa(g.ID)+"/resolve", map[string]any{"status": "failed"}, nil)
	e.mustCall(t, admin, http.StatusConflict, "POST", "/api/admin/hcb/grants/"+itoa(g.ID)+"/resolve", map[string]any{"status": "sent", "hcb_id": "cdg_77"}, nil)
	e.mustCall(t, admin, http.StatusConflict, "POST", "/api/admin/hcb/grants/"+itoa(g.ID)+"/resolve", map[string]any{"status": "sent", "hcb_id": "cdg_1"}, nil)
	// Only a superadmin can override HCB's list.
	e.mustCall(t, admin, http.StatusForbidden, "POST", "/api/admin/hcb/grants/"+itoa(g.ID)+"/resolve", map[string]any{"status": "failed", "force": true}, nil)
	e.mustCall(t, admin, http.StatusOK, "GET", "/api/admin/hcb/grants/"+itoa(g.ID)+"/matches", nil, &matches)
	if len(matches) != 1 || matches[0].ID != "cdg_2" {
		t.Fatalf("matches: %+v", matches)
	}
	// Settled with a pasted link.
	e.mustCall(t, admin, http.StatusOK, "POST", "/api/admin/hcb/grants/"+itoa(g.ID)+"/resolve",
		map[string]any{"status": "sent", "hcb_id": "https://hcb.hackclub.com/grants/cdg_2"}, &g)
	if g.Status != "sent" || g.HCBID != "cdg_2" || !strings.Contains(g.Error, "connection reset") {
		t.Fatalf("grant: %+v", g)
	}
	list = e.adminOrders(t, admin)
	for _, id := range orders {
		if o := list[id]; o.Status != "fulfilled" || !strings.Contains(o.Notes, "cdg_2") {
			t.Errorf("order %d: %+v", id, o)
		}
	}
	// A grant order that went out is only refunded once a superadmin says
	// the money is back.
	e.mustCall(t, admin, http.StatusConflict, "PATCH", "/api/admin/orders/"+itoa(orders[0]), map[string]any{"status": "cancelled"}, nil)
	e.mustCall(t, admin, http.StatusConflict, "PATCH", "/api/admin/orders/"+itoa(orders[0]), map[string]any{"status": "cancelled", "hcb_recovered": true}, nil)
	e.mustCall(t, super, http.StatusOK, "PATCH", "/api/admin/orders/"+itoa(orders[0]), map[string]any{"status": "cancelled", "hcb_recovered": true}, nil)
	if refunded := e.adminOrders(t, admin)[orders[0]]; refunded.Status != "cancelled" || !strings.Contains(refunded.Notes, "cdg_2 was recovered") {
		t.Errorf("refunded: %+v", refunded)
	}
}

func TestHCBGrantSafeguards(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	super := e.newSuperadmin(t)
	admin := e.newAdmin(t)
	_, _, buyer, orders, otherOrder := e.grantSetup(t, admin)
	fake := e.withHCB(t, super)

	// Nobody settles their own grant.
	fake.failNext = errors.New("timeout")
	var g hcbGrant
	e.mustCall(t, admin, http.StatusOK, "POST", "/api/admin/hcb/grants", map[string]any{"order_ids": orders}, &g)
	if _, err := e.pool.Exec(ctx, "update users set role = 'admin' where id = $1", buyer.ID); err != nil {
		t.Fatal(err)
	}
	buyer.Role = db.UserRoleAdmin
	e.mustCall(t, buyer, http.StatusForbidden, "POST", "/api/admin/hcb/grants/"+itoa(g.ID)+"/resolve", map[string]any{"status": "failed"}, nil)

	// The Airtable sync doesn't fulfil an order on an HCB grant.
	if _, err := e.pool.Exec(ctx, "update orders set airtable_record_id = 'rec' || id where id = any($1)", append(orders, otherOrder)); err != nil {
		t.Fatal(err)
	}
	if n, err := e.queries.FulfillOrderFromAirtable(ctx, ptr("rec"+itoa(orders[0]))); err != nil || n != 0 {
		t.Errorf("Airtable fulfilled an order on an unknown grant: %d %v", n, err)
	}

	// Orders a grant let go of only go out by hand after that.
	e.mustCall(t, admin, http.StatusOK, "POST", "/api/admin/hcb/grants/"+itoa(g.ID)+"/resolve", map[string]any{"status": "failed"}, nil)
	if _, err := e.pool.Exec(ctx, "update orders set created_at = now() - interval '2 days' where id = any($1)", append(orders, otherOrder)); err != nil {
		t.Fatal(err)
	}
	e.mustCall(t, super, http.StatusOK, "PATCH", "/api/admin/hcb/settings", map[string]any{"auto_send": true}, nil)
	if err := e.api.SendHCBGrantsNow(ctx, time.Now()); err != nil {
		t.Fatal(err)
	}
	if sent := fake.grants(); len(sent) != 1 || sent[0].AmountCents != 500 {
		t.Fatalf("automatic sending sent %+v; want only the $5 order that never failed", sent)
	}
	e.mustCall(t, admin, http.StatusOK, "POST", "/api/admin/hcb/grants", map[string]any{"order_ids": orders}, &g)
	if g.Status != "sent" {
		t.Fatalf("sending them by hand: %+v", g)
	}

	// Automatic sending stops when whoever switched it on isn't a superadmin.
	item := e.newItem(t, admin, map[string]any{"kind": "grant", "name": "Later", "price": 1, "grant_cents_per_hour": 650})
	_, o := e.buy(t, buyer, item, map[string]any{"quantity": 1})
	if _, err := e.pool.Exec(ctx, "update orders set created_at = now() - interval '2 days' where id = $1", o.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.pool.Exec(ctx, "update users set role = 'admin' where id = $1", super.ID); err != nil {
		t.Fatal(err)
	}
	if err := e.api.SendHCBGrantsNow(ctx, time.Now()); err == nil {
		t.Error("sent as someone who isn't a superadmin")
	}
	s, err := e.queries.GetHCBSettings(ctx)
	if err != nil || s.AutoSend || s.AutoSendStopped == nil {
		t.Errorf("settings: %+v %v", s, err)
	}
	if n := len(fake.grants()); n != 2 {
		t.Errorf("%d grants sent", n)
	}
}

func TestHCBConnectionState(t *testing.T) {
	e := newEnv(t)
	super := e.newSuperadmin(t)
	fake := e.withHCB(t, super)

	// A state made for one superadmin doesn't work in another's browser,
	// even with the cookie planted.
	other := e.newUser(t, "USUPER2")
	if _, err := e.pool.Exec(context.Background(), "update users set role = 'superadmin' where id = $1", other.ID); err != nil {
		t.Fatal(err)
	}
	other.Role = db.UserRoleSuperadmin
	req := httptest.NewRequest("GET", "/api/admin/hcb/connect", nil).WithContext(auth.WithUser(context.Background(), super))
	rec := httptest.NewRecorder()
	e.router.ServeHTTP(rec, req)
	loc, _ := url.Parse(rec.Header().Get("Location"))
	state := loc.Query().Get("state")
	req = httptest.NewRequest("GET", "/api/admin/hcb/callback?code=good-code&state="+url.QueryEscape(state), nil).
		WithContext(auth.WithUser(context.Background(), other))
	req.AddCookie(&http.Cookie{Name: "crossroads_hcb_state", Value: state})
	rec = httptest.NewRecorder()
	e.router.ServeHTTP(rec, req)
	if got := rec.Header().Get("Location"); got != "/admin?tab=orders&view=grants&hcb=expired" {
		t.Errorf("someone else's state went to %q", got)
	}

	// Reconnecting and disconnecting revoke the tokens they replace. HCB
	// refuses to say who the user is with the app's scopes, which doesn't
	// stop the connection.
	fake.mu.Lock()
	fake.meRefused = true
	fake.mu.Unlock()
	e.withHCBAgain(t, super, fake)
	var status struct {
		Connected   bool    `json:"connected"`
		HCBUserName *string `json:"hcb_user_name"`
	}
	e.mustCall(t, super, http.StatusOK, "GET", "/api/admin/hcb", nil, &status)
	if !status.Connected || status.HCBUserName != nil {
		t.Errorf("connected without a name: %+v", status)
	}
	e.mustCall(t, super, http.StatusNoContent, "DELETE", "/api/admin/hcb/connection", nil, nil)
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if len(fake.revoked) != 4 {
		t.Errorf("revoked %v", fake.revoked)
	}
	var kinds []string
	if err := e.pool.QueryRow(context.Background(), "select array_agg(kind) from audit_log where kind = 'hcb.connected'").Scan(&kinds); err != nil || len(kinds) != 2 {
		t.Errorf("audit log: %v %v", kinds, err)
	}
}

func TestHCBAutomaticSending(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	super := e.newSuperadmin(t)
	admin := e.newAdmin(t)
	_, _, _, orders, otherOrder := e.grantSetup(t, admin)
	fake := e.withHCB(t, super)

	// Only superadmins switch it on.
	e.mustCall(t, admin, http.StatusForbidden, "PATCH", "/api/admin/hcb/settings", map[string]any{"auto_send": true}, nil)
	e.mustCall(t, super, http.StatusOK, "PATCH", "/api/admin/hcb/settings", map[string]any{"auto_send": true}, nil)

	// Nothing is a day old yet.
	if err := e.api.SendHCBGrantsNow(ctx, time.Now()); err != nil {
		t.Fatal(err)
	}
	if n := len(fake.grants()); n != 0 {
		t.Fatalf("sent %d grants within the day's hold", n)
	}

	// A day later both batches go, one grant each.
	age := func(ids []int64, ago time.Duration) {
		if _, err := e.pool.Exec(ctx, "update orders set created_at = $2 where id = any($1)", ids, time.Now().Add(-ago)); err != nil {
			t.Fatal(err)
		}
	}
	age(append(append([]int64{}, orders...), otherOrder), 25*time.Hour)
	// Over the per-grant cap waits for an admin: $15 is over $10, $5 isn't.
	e.mustCall(t, super, http.StatusOK, "PATCH", "/api/admin/hcb/settings", map[string]any{"max_auto_grant_cents": 1000}, nil)
	if err := e.api.SendHCBGrantsNow(ctx, time.Now()); err != nil {
		t.Fatal(err)
	}
	if sent := fake.grants(); len(sent) != 1 || sent[0].AmountCents != 500 {
		t.Fatalf("sent %+v", sent)
	}
	list := e.adminOrders(t, admin)
	if list[otherOrder].Status != "fulfilled" || list[orders[0]].Status != "pending" {
		t.Errorf("orders: %+v", list)
	}

	// The daily cap counts what's gone out in the last day: $5 + $15 > $15.
	e.mustCall(t, super, http.StatusOK, "PATCH", "/api/admin/hcb/settings", map[string]any{"max_auto_grant_cents": 5000, "max_auto_day_cents": 1500}, nil)
	if err := e.api.SendHCBGrantsNow(ctx, time.Now()); err != nil {
		t.Fatal(err)
	}
	if n := len(fake.grants()); n != 1 {
		t.Fatalf("went over the daily cap: %d grants", n)
	}

	// Anything going wrong switches it off.
	e.mustCall(t, super, http.StatusOK, "PATCH", "/api/admin/hcb/settings", map[string]any{"max_auto_day_cents": 100000}, nil)
	fake.failNext = errors.New("connection reset")
	if err := e.api.SendHCBGrantsNow(ctx, time.Now()); err != nil {
		t.Fatal(err)
	}
	var state struct {
		AutoSend        bool    `json:"auto_send"`
		AutoSendStopped *string `json:"auto_send_stopped"`
		Grants          []struct {
			Status        string `json:"status"`
			NeedsChecking bool   `json:"needs_checking"`
		} `json:"grants"`
	}
	e.mustCall(t, admin, http.StatusOK, "GET", "/api/admin/hcb", nil, &state)
	if state.AutoSend || state.AutoSendStopped == nil || !strings.Contains(*state.AutoSendStopped, "unknown") {
		t.Errorf("after an unknown grant: %+v", state)
	}
	if len(state.Grants) == 0 || state.Grants[0].Status != "unknown" || !state.Grants[0].NeedsChecking {
		t.Errorf("grants: %+v", state.Grants)
	}
	if err := e.api.SendHCBGrantsNow(ctx, time.Now()); err != nil {
		t.Fatal(err)
	}
	if n := len(fake.grants()); n != 1 {
		t.Errorf("kept sending after switching off: %d grants", n)
	}

	// Disconnecting switches it off too, and forgets the tokens.
	e.mustCall(t, super, http.StatusOK, "PATCH", "/api/admin/hcb/settings", map[string]any{"auto_send": true}, nil)
	e.mustCall(t, admin, http.StatusForbidden, "DELETE", "/api/admin/hcb/connection", nil, nil)
	e.mustCall(t, super, http.StatusNoContent, "DELETE", "/api/admin/hcb/connection", nil, nil)
	s, err := e.queries.GetHCBSettings(ctx)
	if err != nil || s.AutoSend || s.AccessToken != nil || s.RefreshToken != nil {
		t.Errorf("after disconnecting: %+v %v", s, err)
	}
	e.mustCall(t, super, http.StatusConflict, "PATCH", "/api/admin/hcb/settings", map[string]any{"auto_send": true}, nil)
}

func TestHCBTokenRefreshAndEncryption(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	super := e.newSuperadmin(t)
	admin := e.newAdmin(t)
	_, _, _, orders, otherOrder := e.grantSetup(t, admin)
	fake := e.withHCB(t, super)

	// The database never holds the tokens in the clear.
	var access, refresh []byte
	if err := e.pool.QueryRow(ctx, "select access_token, refresh_token from hcb_settings").Scan(&access, &refresh); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(access), "access-1") || strings.Contains(string(refresh), "refresh-1") {
		t.Fatal("tokens are stored in the clear")
	}

	// An access token that's run out is renewed, and the new refresh token kept.
	expire := func() {
		if _, err := e.pool.Exec(ctx, "update hcb_settings set token_expires_at = now() - interval '1 minute'"); err != nil {
			t.Fatal(err)
		}
	}
	expire()
	e.mustCall(t, admin, http.StatusOK, "POST", "/api/admin/hcb/grants", map[string]any{"order_ids": orders}, nil)
	expire()
	e.mustCall(t, admin, http.StatusOK, "POST", "/api/admin/hcb/grants", map[string]any{"order_ids": []int64{otherOrder}}, nil)
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if fake.refreshes != 2 || len(fake.tokens) != 2 || fake.tokens[0] != "access-2" || fake.tokens[1] != "access-3" {
		t.Errorf("refreshes %d, tokens %v", fake.refreshes, fake.tokens)
	}
}
