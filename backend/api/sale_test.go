package api_test

import (
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestLaunchSale(t *testing.T) {
	e := newEnv(t)
	admin := e.newAdmin(t)
	e.api.SaleEnd = time.Now().Add(time.Hour).Truncate(time.Second)
	sticker := e.newItem(t, admin, map[string]any{"kind": "physical", "name": "Sticker", "price": 155})
	poster := e.newItem(t, admin, map[string]any{"kind": "physical", "name": "Poster", "price": 1000})
	pin := e.newItem(t, admin, map[string]any{"kind": "physical", "name": "Pin", "price": 1})
	ticket := e.newItem(t, admin, map[string]any{"kind": "ticket", "name": "Ticket", "price": 600, "stock": 30, "batch_size": 6, "batch_step": 50})
	lock := e.newItem(t, admin, map[string]any{"kind": "price_lock", "name": "Price lock", "price": 50})
	user := e.verifiedUser(t, admin, "U1", 5000)

	type sale struct {
		FullPrice int       `json:"full_price"`
		Percent   int       `json:"percent"`
		EndsAt    time.Time `json:"ends_at"`
	}
	type item struct {
		ID    int64 `json:"id"`
		Price int   `json:"price"`
		Sale  *sale `json:"sale"`
	}
	list := func() map[int64]item {
		var items []item
		e.mustCall(t, user, http.StatusOK, "GET", "/api/shop/items", nil, &items)
		byID := map[int64]item{}
		for _, i := range items {
			byID[i.ID] = i
		}
		return byID
	}

	// 10% off, rounded down, but never free; not the ticket or the lock.
	items := list()
	for _, c := range []struct {
		id         int64
		price      int
		fullPrice  int
		discounted bool
	}{{sticker.ID, 139, 155, true}, {poster.ID, 900, 1000, true}, {pin.ID, 1, 1, true}, {ticket.ID, 600, 0, false}, {lock.ID, 50, 0, false}} {
		got := items[c.id]
		if got.Price != c.price || (got.Sale != nil) != c.discounted {
			t.Errorf("item %d: got price %d, sale %+v", c.id, got.Price, got.Sale)
			continue
		}
		if c.discounted && (got.Sale.FullPrice != c.fullPrice || got.Sale.Percent != 10 || !got.Sale.EndsAt.Equal(e.api.SaleEnd)) {
			t.Errorf("item %d: got sale %+v", c.id, got.Sale)
		}
	}

	// A huge price stays huge on sale, rather than wrapping around to 1.
	huge := e.newItem(t, admin, map[string]any{"kind": "physical", "name": "Yacht", "price": 2_000_000_000})
	if got := list()[huge.ID]; got.Price != 1_800_000_000 {
		t.Errorf("a 2,000,000,000 ticket item on sale costs %d, want 1,800,000,000", got.Price)
	}
	if status, o := e.buy(t, user, huge, address); status != http.StatusUnprocessableEntity || !strings.Contains(o.Error, "you need") {
		t.Errorf("buying it with 5,000 tickets: got %d %q, want 422 for not having enough", status, o.Error)
	}
	var problem apiError
	if status := e.call(t, admin, "PATCH", "/api/admin/shop-items/"+itoa(huge.ID), map[string]any{"price": 7_000_000_000}, &problem); status != http.StatusUnprocessableEntity {
		t.Errorf("a price of 7,000,000,000: got %d %q, want 422", status, problem.Error)
	}

	// Buying charges the sale price; the admin still sees the full one.
	if status, o := e.buy(t, user, poster, address); status != http.StatusCreated || o.Price != 900 {
		t.Fatalf("buying on sale: got %d, price %d", status, o.Price)
	}
	if got := e.stamps(t, user); got != 4100 {
		t.Errorf("after buying on sale: %d stamps, want 4100", got)
	}
	var adminItems []item
	e.mustCall(t, admin, http.StatusOK, "GET", "/api/admin/shop-items", nil, &adminItems)
	for _, i := range adminItems {
		if i.ID == poster.ID && (i.Price != 1000 || i.Sale != nil) {
			t.Errorf("admin sees %+v", i)
		}
	}

	// Once it's over, everything's full price again.
	e.api.SaleEnd = time.Now().Add(-time.Second)
	if got := list()[sticker.ID]; got.Price != 155 || got.Sale != nil {
		t.Errorf("after the sale: got %+v", got)
	}
	if status, o := e.buy(t, user, poster, address); status != http.StatusCreated || o.Price != 1000 {
		t.Errorf("buying after the sale: got %d, price %d", status, o.Price)
	}
}

// An item's own discount takes its percent off without changing its price,
// until it's taken off or its end comes.
func TestItemDiscounts(t *testing.T) {
	e := newEnv(t)
	admin := e.newAdmin(t)
	hoodie := e.newItem(t, admin, map[string]any{"kind": "physical", "name": "Hoodie", "price": 400, "discount_percent": 25})
	crate := e.newItem(t, admin, map[string]any{"kind": "physical", "name": "Crate", "price": 155, "emporium": true})
	plain := e.newItem(t, admin, map[string]any{"kind": "physical", "name": "Pin", "price": 100})
	user := e.verifiedUser(t, admin, "U1", 5000)
	patch := func(id int64, body map[string]any) (int, string) {
		t.Helper()
		var problem apiError
		status := e.call(t, admin, "PATCH", "/api/admin/shop-items/"+itoa(id), body, &problem)
		return status, problem.Error
	}

	type discount struct {
		FullPrice int        `json:"full_price"`
		Percent   int        `json:"percent"`
		EndsAt    *time.Time `json:"ends_at"`
	}
	type item struct {
		ID              int64      `json:"id"`
		Price           int        `json:"price"`
		DiscountPercent *int       `json:"discount_percent"`
		DiscountEndsAt  *time.Time `json:"discount_ends_at"`
		Discount        *discount  `json:"discount"`
		Sale            *struct{}  `json:"sale"`
	}
	list := func(path string) map[int64]item {
		t.Helper()
		who := user
		if strings.HasPrefix(path, "/api/admin/") {
			who = admin
		}
		var items []item
		e.mustCall(t, who, http.StatusOK, "GET", path, nil, &items)
		byID := map[int64]item{}
		for _, i := range items {
			byID[i.ID] = i
		}
		return byID
	}

	// 25% off for whoever's buying; the admin sees the full price and the
	// discount on it.
	shop := list("/api/shop/items")
	if got := shop[hoodie.ID]; got.Price != 300 || got.Discount == nil || got.Discount.FullPrice != 400 || got.Discount.Percent != 25 || got.Discount.EndsAt != nil {
		t.Errorf("a hoodie 25%% off: %+v, discount %+v", got, got.Discount)
	}
	if got := shop[plain.ID]; got.Price != 100 || got.Discount != nil || got.DiscountPercent != nil {
		t.Errorf("an item with no discount: %+v", got)
	}
	if got := list("/api/admin/shop-items")[hoodie.ID]; got.Price != 400 || got.Discount != nil || got.DiscountPercent == nil || *got.DiscountPercent != 25 {
		t.Errorf("admin sees %+v", got)
	}
	if status, o := e.buy(t, user, hoodie, address); status != http.StatusCreated || o.Price != 300 || e.stamps(t, user) != 4700 {
		t.Errorf("buying it: got %d, price %d, %d tickets left; want 300 and 4700", status, o.Price, e.stamps(t, user))
	}

	// It works in the Emporium too, rounded down like the sale.
	e.mustCall(t, admin, http.StatusOK, "PATCH", "/api/admin/users/"+itoa(user.ID), map[string]any{"emporium_access": true}, nil)
	user = e.reload(t, user)
	if status, problem := patch(crate.ID, map[string]any{"discount_percent": 10}); status != http.StatusOK {
		t.Fatalf("discounting the crate: %d %q", status, problem)
	}
	if got := list("/api/emporium/items")[crate.ID]; got.Price != 139 || got.Discount == nil || got.Discount.FullPrice != 155 {
		t.Errorf("the crate 10%% off: %+v, discount %+v", got, got.Discount)
	}

	// With an end, it's on until then. Changing the price keeps the discount.
	ends := time.Now().Add(time.Hour).Truncate(time.Second)
	if status, problem := patch(hoodie.ID, map[string]any{"price": 500, "discount_ends_at": ends}); status != http.StatusOK {
		t.Fatalf("giving it an end: %d %q", status, problem)
	}
	if got := list("/api/shop/items")[hoodie.ID]; got.Price != 375 || got.Discount == nil || got.Discount.EndsAt == nil || !got.Discount.EndsAt.Equal(ends) {
		t.Errorf("before its end: %+v, discount %+v", got, got.Discount)
	}
	if status, problem := patch(hoodie.ID, map[string]any{"discount_ends_at": time.Now().Add(-time.Second)}); status != http.StatusOK {
		t.Fatalf("ending it: %d %q", status, problem)
	}
	if got := list("/api/shop/items")[hoodie.ID]; got.Price != 500 || got.Discount != nil {
		t.Errorf("after its end: %+v, discount %+v", got, got.Discount)
	}
	if status, o := e.buy(t, user, hoodie, address); status != http.StatusCreated || o.Price != 500 {
		t.Errorf("buying after its end: got %d, price %d", status, o.Price)
	}

	// Taking the percent off takes the end with it.
	if status, problem := patch(hoodie.ID, map[string]any{"discount_percent": nil}); status != http.StatusOK {
		t.Fatalf("taking it off: %d %q", status, problem)
	}
	if got := list("/api/admin/shop-items")[hoodie.ID]; got.Price != 500 || got.DiscountPercent != nil || got.DiscountEndsAt != nil {
		t.Errorf("with the discount off: %+v", got)
	}

	// It doesn't stack with the launch sale: whichever takes more off counts.
	e.api.SaleEnd = time.Now().Add(time.Hour)
	patch(hoodie.ID, map[string]any{"discount_percent": 5})
	patch(plain.ID, map[string]any{"discount_percent": 50})
	shop = list("/api/shop/items")
	if got := shop[hoodie.ID]; got.Price != 450 || got.Sale == nil || got.Discount != nil {
		t.Errorf("5%% off in a 10%% sale: %+v", got)
	}
	if got := shop[plain.ID]; got.Price != 50 || got.Sale != nil || got.Discount == nil {
		t.Errorf("50%% off in a 10%% sale: %+v", got)
	}
	if status, o := e.buy(t, user, plain, address); status != http.StatusCreated || o.Price != 50 {
		t.Errorf("buying 50%% off in the sale: got %d, price %d", status, o.Price)
	}
	e.api.SaleEnd = time.Time{}

	// A coupon comes off what's left.
	coupon := e.giveStamp(t, admin, user, "shop_discount")
	if status, problem := e.stick(t, user, coupon, plain.ID); status != http.StatusOK {
		t.Fatalf("sticking a coupon on: got %d %q", status, problem)
	}
	if status, o := e.buy(t, user, plain, address); status != http.StatusCreated || o.Price != 45 {
		t.Errorf("50%% off with a coupon: got %d, price %d, want 45", status, o.Price)
	}

	// Not on rail passes, price locks or grants, and only 1 to 99.
	ticket := e.newItem(t, admin, map[string]any{"kind": "ticket", "name": "Rail pass", "price": 600})
	grant := e.newItem(t, admin, map[string]any{"kind": "grant", "name": "Grant", "price": 1, "grant_cents_per_hour": 650})
	for _, c := range []struct {
		what string
		id   int64
		body map[string]any
	}{
		{"a rail pass", ticket.ID, map[string]any{"discount_percent": 10}},
		{"a grant", grant.ID, map[string]any{"discount_percent": 10}},
		{"0%", plain.ID, map[string]any{"discount_percent": 0}},
		{"100%", plain.ID, map[string]any{"discount_percent": 100}},
		{"an end with nothing to end", hoodie.ID, map[string]any{"discount_percent": nil, "discount_ends_at": ends}},
	} {
		if status, problem := patch(c.id, c.body); status != http.StatusUnprocessableEntity {
			t.Errorf("%s: got %d %q, want 422", c.what, status, problem)
		}
	}
	if status := e.call(t, admin, "POST", "/api/admin/shop-items", map[string]any{"kind": "price_lock", "name": "Lock", "price": 50, "discount_percent": 10}, nil); status != http.StatusUnprocessableEntity {
		t.Errorf("a discounted price lock: got %d, want 422", status)
	}
}
