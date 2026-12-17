package api_test

import (
	"net/http"
	"testing"

	"github.com/scherepi/crossroads-backend/db"
)

// stick sticks a coupon on a shop item, and says what came back.
func (e *env) stick(t *testing.T, user *db.User, stampID, itemID int64) (int, string) {
	t.Helper()
	var out apiError
	status := e.call(t, user, "POST", "/api/special-stamps/"+itoa(stampID)+"/shop-item",
		map[string]any{"shop_item_id": itemID}, &out)
	return status, out.Error
}

type couponed struct {
	Price  int `json:"price"`
	Coupon *struct {
		StampID   int64 `json:"stamp_id"`
		FullPrice int   `json:"full_price"`
		Percent   int   `json:"percent"`
	} `json:"coupon"`
}

// shopAs is the shop as user sees it, by item.
func (e *env) shopAs(t *testing.T, user *db.User) map[int64]couponed {
	t.Helper()
	var items []struct {
		ID int64 `json:"id"`
		couponed
	}
	e.mustCall(t, user, http.StatusOK, "GET", "/api/shop/items", nil, &items)
	byID := map[int64]couponed{}
	for _, i := range items {
		byID[i.ID] = i.couponed
	}
	return byID
}

type ownStamp struct {
	ShopItemID *int64 `json:"shop_item_id"`
	OrderID    *int64 `json:"order_id"`
}

// ownStamp is one of user's special stamps, as GET /special-stamps has it.
func (e *env) ownStamp(t *testing.T, user *db.User, id int64) ownStamp {
	t.Helper()
	var stamps []struct {
		ID int64 `json:"id"`
		ownStamp
	}
	e.mustCall(t, user, http.StatusOK, "GET", "/api/special-stamps", nil, &stamps)
	for _, s := range stamps {
		if s.ID == id {
			return s.ownStamp
		}
	}
	t.Fatalf("stamp %d isn't theirs", id)
	return ownStamp{}
}

func TestCouponsTakeTenPercentOff(t *testing.T) {
	e := newEnv(t)
	admin := e.newAdmin(t)
	user := e.verifiedUser(t, admin, "U1", 1000)
	hoodie := e.newItem(t, admin, map[string]any{"kind": "physical", "name": "Hoodie", "price": 400})
	mug := e.newItem(t, admin, map[string]any{"kind": "physical", "name": "Mug", "price": 155})
	coupon := e.giveStamp(t, admin, user, "shop_discount")
	stampPath := "/api/special-stamps/" + itoa(coupon) + "/shop-item"

	// On the hoodie, it takes 10% off what they'd pay for it.
	if status, problem := e.stick(t, user, coupon, hoodie.ID); status != http.StatusOK {
		t.Fatalf("sticking it on: got %d %q", status, problem)
	}
	shop := e.shopAs(t, user)
	if got := shop[hoodie.ID]; got.Price != 360 || got.Coupon == nil || got.Coupon.StampID != coupon || got.Coupon.FullPrice != 400 || got.Coupon.Percent != 10 {
		t.Errorf("the hoodie with a coupon: %+v %+v", got, got.Coupon)
	}
	if got := shop[mug.ID]; got.Price != 155 || got.Coupon != nil {
		t.Errorf("the mug without one: %+v", got)
	}
	// Moved to the mug, it comes off the hoodie. Rounded down.
	e.stick(t, user, coupon, mug.ID)
	shop = e.shopAs(t, user)
	if shop[hoodie.ID].Price != 400 || shop[hoodie.ID].Coupon != nil || shop[mug.ID].Price != 139 {
		t.Errorf("after moving it: hoodie %+v, mug %+v", shop[hoodie.ID], shop[mug.ID])
	}
	// Peeled off, it's back in the box.
	e.mustCall(t, user, http.StatusOK, "DELETE", stampPath, nil, nil)
	if s := e.ownStamp(t, user, coupon); s.ShopItemID != nil || e.shopAs(t, user)[mug.ID].Price != 155 {
		t.Errorf("after peeling it off: %+v", s)
	}

	// Buying the hoodie uses it up.
	e.stick(t, user, coupon, hoodie.ID)
	status, first := e.buy(t, user, hoodie, address)
	if status != http.StatusCreated || first.Price != 360 || e.stamps(t, user) != 640 {
		t.Fatalf("buying with it: got %d %+v, %d stamps left", status, first, e.stamps(t, user))
	}
	if s := e.ownStamp(t, user, coupon); s.OrderID == nil || *s.OrderID != first.ID || s.ShopItemID == nil || *s.ShopItemID != hoodie.ID {
		t.Errorf("after buying: %+v", s)
	}
	if got := e.shopAs(t, user)[hoodie.ID]; got.Price != 400 || got.Coupon != nil {
		t.Errorf("the hoodie after: %+v", got)
	}
	if status, _ := e.stick(t, user, coupon, mug.ID); status != http.StatusConflict {
		t.Errorf("moving a used coupon: got %d, want 409", status)
	}
	e.mustCall(t, user, http.StatusConflict, "DELETE", stampPath, nil, nil)
	if _, second := e.buy(t, user, hoodie, address); second.Price != 400 {
		t.Errorf("a second hoodie: %+v, want full price", second)
	}
	superadmin := e.newSuperadmin(t)
	used := e.auditLog(t, superadmin, "?kind=special_stamp.used")
	if len(used) != 1 || used[0].Details["item"] != "Hoodie" || used[0].Details["order_id"] != float64(first.ID) {
		t.Errorf("audit log: %+v", used)
	}

	// Cancelling the order refunds what was paid, and the coupon goes back in
	// the box to be used again.
	e.mustCall(t, admin, http.StatusOK, "PATCH", "/api/admin/orders/"+itoa(first.ID), map[string]any{"status": "cancelled"}, nil)
	if s := e.ownStamp(t, user, coupon); s.OrderID != nil || s.ShopItemID != nil || e.stamps(t, user) != 600 {
		t.Errorf("after cancelling: %+v, %d stamps", s, e.stamps(t, user))
	}
	if status, problem := e.stick(t, user, coupon, hoodie.ID); status != http.StatusOK {
		t.Errorf("sticking it on again: got %d %q", status, problem)
	}
}

func TestWhereCouponsGo(t *testing.T) {
	e := newEnv(t)
	admin := e.newAdmin(t)
	user := e.verifiedUser(t, admin, "U1", 0)
	other := e.newUser(t, "U2")
	coupon := e.giveStamp(t, admin, user, "shop_discount")
	second := e.giveStamp(t, admin, user, "shop_discount")
	express := e.giveStamp(t, admin, user, "priority_review")
	hoodie := e.newItem(t, admin, map[string]any{"kind": "physical", "name": "Hoodie", "price": 400})
	ticket := e.newItem(t, admin, map[string]any{"kind": "ticket", "name": "Rail pass", "price": 600})
	lock := e.newItem(t, admin, map[string]any{"kind": "price_lock", "name": "Price lock", "price": 50})
	travel := e.newItem(t, admin, map[string]any{"kind": "physical", "name": "Travel pillow", "price": 300, "takes_coupons": false})
	crate := e.newItem(t, admin, map[string]any{"kind": "physical", "name": "Crate", "price": 50, "emporium": true})
	project := e.createProject(t, user, map[string]any{"name": "mine"})

	for _, c := range []struct {
		name   string
		who    *db.User
		stamp  int64
		itemID int64
		want   int
	}{
		{"a stamp that isn't a coupon", user, express, hoodie.ID, http.StatusUnprocessableEntity},
		{"the rail pass", user, coupon, ticket.ID, http.StatusUnprocessableEntity},
		{"its price lock", user, coupon, lock.ID, http.StatusUnprocessableEntity},
		{"an item admins said no to", user, coupon, travel.ID, http.StatusUnprocessableEntity},
		{"the Emporium, not let in", user, coupon, crate.ID, http.StatusNotFound},
		{"no such item", user, coupon, 999999, http.StatusNotFound},
		{"someone else's stamp", other, coupon, hoodie.ID, http.StatusNotFound},
	} {
		if status, _ := e.stick(t, c.who, c.stamp, c.itemID); status != c.want {
			t.Errorf("%s: got %d, want %d", c.name, status, c.want)
		}
	}
	if status, _ := e.place(t, user, coupon, project.ID, 0.5, 0.5); status != http.StatusUnprocessableEntity {
		t.Errorf("a coupon on a project: got %d, want 422", status)
	}

	// One per item.
	e.stick(t, user, coupon, hoodie.ID)
	if status, problem := e.stick(t, user, second, hoodie.ID); status != http.StatusConflict || problem == "" {
		t.Errorf("a second coupon on the hoodie: got %d %q, want 409", status, problem)
	}
	// Changing the price leaves it on; moving the hoodie to the Emporium, or
	// taking it out of the shop, puts it back in the box.
	itemPath := "/api/admin/shop-items/" + itoa(hoodie.ID)
	e.mustCall(t, admin, http.StatusOK, "PATCH", itemPath, map[string]any{"price": 500}, nil)
	if s := e.ownStamp(t, user, coupon); s.ShopItemID == nil {
		t.Errorf("a new price took it off: %+v", s)
	}
	for _, change := range []map[string]any{{"emporium": true}, {"active": false}, {"takes_coupons": false}} {
		e.stick(t, user, coupon, hoodie.ID)
		e.mustCall(t, admin, http.StatusOK, "PATCH", itemPath, change, nil)
		if s := e.ownStamp(t, user, coupon); s.ShopItemID != nil {
			t.Errorf("after %v: %+v", change, s)
		}
		e.mustCall(t, admin, http.StatusOK, "PATCH", itemPath, map[string]any{"emporium": false, "active": true, "takes_coupons": true}, nil)
	}
}

// On a grant, a coupon takes 10% off the whole order, however many pieces.
func TestCouponsOnGrants(t *testing.T) {
	e := newEnv(t)
	admin := e.newAdmin(t)
	user := e.verifiedUser(t, admin, "U1", 5000)
	grant := e.newItem(t, admin, map[string]any{"kind": "grant", "name": "Grant", "price": 1, "grant_cents_per_hour": 650})
	coupon := e.giveStamp(t, admin, user, "shop_discount")
	ten := map[string]any{"quantity": 10}

	_, full := e.buy(t, user, grant, ten)
	if status, problem := e.stick(t, user, coupon, grant.ID); status != http.StatusOK {
		t.Fatalf("sticking it on a grant: got %d %q", status, problem)
	}
	piece := e.shopAs(t, user)[grant.ID]
	if piece.Coupon == nil || piece.Price != piece.Coupon.FullPrice*9/10 {
		t.Errorf("a piece with the coupon: %+v %+v", piece, piece.Coupon)
	}
	if status, o := e.buy(t, user, grant, ten); status != http.StatusCreated || o.Price != full.Price*9/10 {
		t.Errorf("ten pieces with it: got %d %+v, want %d", status, o, full.Price*9/10)
	}
}
