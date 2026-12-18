package api

// The shop sells the event ticket, price locks for it, physical items,
// digital ones (sent by email, so no shipping address) and grants for
// stamps. Buying anything needs an identity verified by
// Hack Club Auth. tickets.go has ticket batches and price locks.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/scherepi/crossroads-backend/auth"
	"github.com/scherepi/crossroads-backend/db"
	"github.com/scherepi/crossroads-backend/hca"
	"github.com/scherepi/crossroads-backend/respond"
)

type shopItemJSON struct {
	ID           int64           `json:"id"`
	Kind         db.ShopItemKind `json:"kind"`
	Name         string          `json:"name"`
	Description  string          `json:"description"`
	ImageURL     *string         `json:"image_url"`
	Price        int32           `json:"price"`
	StipendCents *int32          `json:"stipend_cents"` // stipends only
	Stock        *int32          `json:"stock"`         // how many are left; null is unlimited
	MaxPerUser   *int32          `json:"max_per_user"`  // null is unlimited
	Active       bool            `json:"active"`
	Position     int32           `json:"position"`   // lower shows first in the shop
	BatchSize    *int32          `json:"batch_size"` // tickets sold in batches only
	BatchStep    *int32          `json:"batch_step"` // how much more each batch costs than the one before
	Batches      *batchesJSON    `json:"batches"`    // tickets sold in batches only
	// How many the signed-in person has bought, not counting cancelled
	// orders. Not filled in for admins.
	Bought int64 `json:"bought"`
	// Tickets: the price the signed-in person locked in, if they bought a
	// price lock. Not filled in for admins.
	LockedPrice *int32 `json:"locked_price"`
	// While it's on sale: price is the sale price, and this has the full
	// one. Not filled in for admins, who see and set the full price.
	Sale *saleJSON `json:"sale"`
	// The discount admins put on it, and when it ends by itself, if it does:
	// price is still the full one. Null for none.
	DiscountPercent *int32     `json:"discount_percent"`
	DiscountEndsAt  *time.Time `json:"discount_ends_at"`
	// While that discount is on: price has it taken off, and this has the
	// full one. Not filled in for admins, who see and set the full price.
	Discount *discountJSON `json:"discount"`
	// In the Smugglers' Emporium rather than the shop.
	Emporium bool `json:"emporium"`
	// Grants: what one piece is worth, and the rate per approved hour it's
	// priced at, or null for a set price a piece (the old travel stipends).
	// price is what one piece costs; buy as many as you like.
	GrantCents        *int32 `json:"grant_cents"`
	GrantCentsPerHour *int32 `json:"grant_cents_per_hour"`
	// Where it can go, by home country (regions.go).
	Regions regionsJSON `json:"regions"`
	// What sort of thing it is, for the shop's filters: one of
	// itemCategories, or null.
	Category *string `json:"category"`
	// Whether discount stamps go on it (coupons.go): never on the rail pass
	// or its price lock, and admins untick it for anything else.
	TakesCoupons bool `json:"takes_coupons"`
	// The coupon the signed-in person stuck on it, if they have: price has
	// it taken off. For a grant, both prices are one piece's. Not filled in
	// for admins.
	Coupon *couponJSON `json:"coupon"`
	// Grants: how its HCB card grants are set up (hcbgrants.go). Admins
	// only.
	HCB *hcbGrantSettingsJSON `json:"hcb,omitempty"`
}

// itemCategories are what an item's category can be (migration 48).
var itemCategories = []string{"peripherals", "everyday", "games", "hardware"}

func toShopItemJSON(item db.ShopItem, bought int64) shopItemJSON {
	return shopItemJSON{
		ID:                item.ID,
		Kind:              item.Kind,
		Name:              item.Name,
		Description:       item.Description,
		ImageURL:          item.ImageUrl,
		Price:             item.Price,
		StipendCents:      item.StipendCents,
		Stock:             item.Stock,
		MaxPerUser:        item.MaxPerUser,
		Active:            item.Active,
		DiscountPercent:   item.DiscountPercent,
		DiscountEndsAt:    item.DiscountEndsAt,
		TakesCoupons:      takesCoupons(item),
		Position:          item.Position,
		BatchSize:         item.BatchSize,
		BatchStep:         item.BatchStep,
		Bought:            bought,
		Emporium:          item.Emporium,
		GrantCents:        item.GrantCents,
		GrantCentsPerHour: item.GrantCentsPerHour,
		Regions:           toRegionsJSON(item),
		Category:          item.Category,
	}
}

// grantPrice is what pieces of a grant cost. A grant with a rate costs the
// stamps for the approved hours its pieces are worth, rounded up so the rate
// is never better than stated; one without (the old travel stipends) costs
// its price a piece.
func grantPrice(item db.ShopItem, pieces int32, stampsPerHour int) int32 {
	var price int64
	if item.GrantCentsPerHour == nil {
		price = int64(pieces) * int64(item.Price)
	} else {
		cents := int64(pieces) * int64(*item.GrantCents) * int64(stampsPerHour)
		perHour := int64(*item.GrantCentsPerHour)
		price = (cents + perHour - 1) / perHour
	}
	return int32(min(price, math.MaxInt32))
}

// maxGrantPieces caps one grant order: $1,000 at $5 a piece.
const maxGrantPieces = 200

// soldByItem is how many of each shop item everyone has bought, not counting
// cancelled orders.
func (a *API) soldByItem(ctx context.Context) (map[int64]int64, error) {
	rows, err := a.Queries.CountSoldByItem(ctx)
	if err != nil {
		return nil, err
	}
	sold := map[int64]int64{}
	for _, row := range rows {
		sold[row.ShopItemID] = row.Count
	}
	return sold, nil
}

// cleanAddress trims every field and returns a problem to show them if the
// address is missing something.
func cleanAddress(a *db.Address) string {
	for _, field := range []*string{&a.Name, &a.Line1, &a.Line2, &a.City, &a.State, &a.PostalCode, &a.Country} {
		*field = strings.TrimSpace(*field)
		if len(*field) > 200 {
			return "Keep each part of the address under 200 characters."
		}
	}
	var missing []string
	for _, field := range []struct{ label, value string }{
		{"a name", a.Name}, {"a street address", a.Line1}, {"a city", a.City}, {"a country", a.Country},
	} {
		if field.value == "" {
			missing = append(missing, field.label)
		}
	}
	if len(missing) > 0 {
		return "The shipping address needs " + joinList(missing) + "."
	}
	return ""
}

type orderJSON struct {
	ID              int64           `json:"id"`
	Item            shopItemJSON    `json:"item"`
	Price           int32           `json:"price"` // what was paid
	Status          db.OrderStatus  `json:"status"`
	ShippingAddress json.RawMessage `json:"shipping_address"`
	LockedPrice     *int32          `json:"locked_price"` // price locks: the ticket price locked in
	Quantity        int32           `json:"quantity"`     // pieces of a grant; 1 for anything else
	GrantCents      *int32          `json:"grant_cents"`  // grants: what it's worth in all
	CreatedAt       time.Time       `json:"created_at"`
	UpdatedAt       time.Time       `json:"updated_at"`
}

func toOrderJSON(order db.Order, item db.ShopItem) orderJSON {
	address := json.RawMessage(order.ShippingAddress)
	if address == nil {
		address = json.RawMessage("null")
	}
	return orderJSON{
		ID:              order.ID,
		Item:            toShopItemJSON(item, 0),
		Price:           order.Price,
		Status:          order.Status,
		ShippingAddress: address,
		LockedPrice:     order.LockedPrice,
		Quantity:        order.Quantity,
		GrantCents:      order.GrantCents,
		CreatedAt:       order.CreatedAt,
		UpdatedAt:       order.UpdatedAt,
	}
}

// listShopItems lists what's in the shop. Prices are what the signed-in
// person would pay now: for a ticket, the batch on sale, or the price they
// locked in if that's lower; for anything on sale or discounted, the price
// with that off; and 10% off that for anything they stuck a coupon on.
func (a *API) listShopItems(w http.ResponseWriter, r *http.Request) {
	items, err := a.Queries.ListShopItems(r.Context())
	if err != nil {
		respond.ServerError(w, r, err)
		return
	}
	a.respondItems(w, r, items)
}

// listEmporiumItems lists what's in the Smugglers' Emporium. To anyone not
// let in, it isn't there.
func (a *API) listEmporiumItems(w http.ResponseWriter, r *http.Request) {
	if !auth.User(r.Context()).InEmporium() {
		respond.Error(w, http.StatusNotFound, "There's nothing here.")
		return
	}
	items, err := a.Queries.ListEmporiumItems(r.Context())
	if err != nil {
		respond.ServerError(w, r, err)
		return
	}
	a.respondItems(w, r, items)
}

// respondItems lists items at what the signed-in person would pay now.
func (a *API) respondItems(w http.ResponseWriter, r *http.Request, items []db.ShopItem) {
	user := auth.User(r.Context())
	counts, err := a.Queries.CountOrdersByItem(r.Context(), user.ID)
	if err != nil {
		respond.ServerError(w, r, err)
		return
	}
	bought := map[int64]int64{}
	for _, c := range counts {
		bought[c.ShopItemID] = c.Count
	}
	sold, err := a.soldByItem(r.Context())
	if err != nil {
		respond.ServerError(w, r, err)
		return
	}
	var locked *int32
	if lock, err := a.Queries.GetPriceLock(r.Context(), user.ID); err == nil {
		locked = lock.LockedPrice
	} else if !errors.Is(err, pgx.ErrNoRows) {
		respond.ServerError(w, r, err)
		return
	}
	couponRows, err := a.Queries.ListCoupons(r.Context(), user.ID)
	if err != nil {
		respond.ServerError(w, r, err)
		return
	}
	coupons := map[int64]db.ListCouponsRow{}
	for _, c := range couponRows {
		coupons[*c.SpecialStamp.ShopItemID] = c
	}
	now := time.Now()
	home := homeCountry(user.Address)
	out := []shopItemJSON{}
	for _, item := range items {
		// What can't be sent to their home country isn't there for them.
		if !goesTo(item, home) {
			continue
		}
		j := toShopItemJSON(item, bought[item.ID])
		// The sale or the item's own discount, whichever takes more off.
		if percent := discountPercent(item, now); a.onSale(item, now) && salePercent >= percent {
			j.Sale = &saleJSON{FullPrice: item.Price, Percent: salePercent, EndsAt: a.SaleEnd}
			j.Price = percentOff(item.Price, salePercent)
		} else if percent > 0 {
			j.Discount = &discountJSON{FullPrice: item.Price, Percent: percent, EndsAt: item.DiscountEndsAt}
			j.Price = percentOff(item.Price, percent)
		}
		if item.Kind == db.ShopItemKindGrant {
			j.Price = grantPrice(item, 1, a.StampsPerHour)
		}
		if item.Kind == db.ShopItemKindTicket {
			if j.Batches = toBatchesJSON(item, sold[item.ID]); j.Batches != nil {
				j.Price = j.Batches.Prices[j.Batches.Current]
			}
			j.LockedPrice = locked
			if locked != nil && *locked < j.Price {
				j.Price = *locked
			}
		}
		if c, ok := coupons[item.ID]; ok && takesCoupons(item) {
			j.Coupon = &couponJSON{
				StampID: c.SpecialStamp.ID, Type: toSpecialStampTypeJSON(c.SpecialStampType), Rotation: c.SpecialStamp.Rotation,
				FullPrice: j.Price, Percent: couponPercent,
			}
			j.Price = couponPrice(j.Price)
		}
		out = append(out, j)
	}
	respond.JSON(w, http.StatusOK, out)
}

func (a *API) listOrders(w http.ResponseWriter, r *http.Request) {
	user := auth.User(r.Context())
	rows, err := a.Queries.ListOrders(r.Context(), user.ID)
	if err != nil {
		respond.ServerError(w, r, err)
		return
	}
	out := []orderJSON{}
	for _, row := range rows {
		out = append(out, toOrderJSON(row.Order, row.ShopItem))
	}
	respond.JSON(w, http.StatusOK, out)
}

// buy orders a shop item. Physical items ship to {"shipping_address": {...}},
// or to the address they gave Hack Club Auth if that's left out. Tickets
// cost the batch on sale, or the buyer's locked price if that's lower, and
// anything on sale or discounted costs its price with whichever of the two
// takes more off. A coupon the buyer stuck on the
// item takes 10% off that, and the order uses it up. A price lock is done as
// soon as it's bought, so its order starts fulfilled.
func (a *API) buy(w http.ResponseWriter, r *http.Request) {
	user := auth.User(r.Context())
	id, ok := idParam(w, r, "itemID")
	if !ok {
		return
	}
	var body struct {
		ShippingAddress *db.Address `json:"shipping_address"`
		Quantity        *int32      `json:"quantity"` // grants: how many pieces
	}
	if !decode(w, r, &body) {
		return
	}
	if status, problem := a.checkVerified(r, user); problem != "" {
		respond.Error(w, status, problem)
		return
	}

	tx, err := a.Pool.Begin(r.Context())
	if err != nil {
		respond.ServerError(w, r, err)
		return
	}
	defer tx.Rollback(r.Context())
	q := a.Queries.WithTx(tx)

	// Lock the buyer so their purchases go one at a time, then the item so
	// its stock can't change underneath us.
	locked, err := q.LockUser(r.Context(), user.ID)
	if err != nil {
		respond.ServerError(w, r, err)
		return
	}
	item, err := q.LockShopItem(r.Context(), id)
	// The Emporium's items don't exist to anyone not let in.
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && (!item.Active || item.Emporium && !locked.InEmporium())) {
		respond.Error(w, http.StatusNotFound, "That item isn't in the shop.")
		return
	}
	if err != nil {
		respond.ServerError(w, r, err)
		return
	}
	if home := homeCountry(locked.Address); !goesTo(item, home) {
		respond.Error(w, http.StatusUnprocessableEntity, fmt.Sprintf("%s can't be sent to %s, where your Hack Club address is.", item.Name, home))
		return
	}
	quantity := int32(1)
	switch {
	case item.Kind == db.ShopItemKindGrant && body.Quantity != nil:
		quantity = *body.Quantity
		if quantity < 1 || quantity > maxGrantPieces {
			respond.Error(w, http.StatusUnprocessableEntity, fmt.Sprintf("You can get between 1 and %d pieces of a grant at once.", maxGrantPieces))
			return
		}
	case body.Quantity != nil && *body.Quantity != 1:
		respond.Error(w, http.StatusUnprocessableEntity, "Only grants come in more than one piece.")
		return
	}

	if item.Kind == db.ShopItemKindPhysical && body.ShippingAddress == nil && locked.Address != nil {
		body.ShippingAddress = &db.Address{}
		if err := json.Unmarshal(locked.Address, body.ShippingAddress); err != nil {
			respond.ServerError(w, r, err)
			return
		}
	}
	var address []byte
	switch {
	case item.Kind == db.ShopItemKindPhysical && body.ShippingAddress == nil:
		respond.Error(w, http.StatusUnprocessableEntity, "Add a shipping address so we can send it to you.")
		return
	case item.Kind == db.ShopItemKindPhysical:
		if problem := cleanAddress(body.ShippingAddress); problem != "" {
			respond.Error(w, http.StatusUnprocessableEntity, problem)
			return
		}
		if to := countryCode(body.ShippingAddress.Country); !goesTo(item, to) {
			respond.Error(w, http.StatusUnprocessableEntity, fmt.Sprintf("%s can't be sent to %s.", item.Name, to))
			return
		}
		address, _ = json.Marshal(body.ShippingAddress)
	case body.ShippingAddress != nil:
		respond.Error(w, http.StatusUnprocessableEntity, "Only physical items take a shipping address.")
		return
	}

	if item.MaxPerUser != nil {
		bought, err := q.CountOrdersOfItem(r.Context(), db.CountOrdersOfItemParams{UserID: user.ID, ShopItemID: item.ID})
		if err != nil {
			respond.ServerError(w, r, err)
			return
		}
		if bought >= int64(*item.MaxPerUser) {
			switch item.Kind {
			case db.ShopItemKindTicket:
				respond.Error(w, http.StatusConflict, "You've already got your rail pass!")
			case db.ShopItemKindPriceLock:
				respond.Error(w, http.StatusConflict, "You've already locked your rail pass price.")
			default:
				respond.Error(w, http.StatusConflict, fmt.Sprintf("You can only get %d of these.", *item.MaxPerUser))
			}
			return
		}
	}
	if item.Stock != nil && *item.Stock <= 0 {
		respond.Error(w, http.StatusConflict, "That's sold out.")
		return
	}
	if item.Stock != nil && *item.Stock < quantity {
		respond.Error(w, http.StatusConflict, fmt.Sprintf("Only %d pieces of this grant are left.", *item.Stock))
		return
	}

	price, status, lockedPrice, grantCents := item.Price, db.OrderStatusPending, (*int32)(nil), (*int32)(nil)
	now := time.Now()
	if percent := discountPercent(item, now); a.onSale(item, now) && salePercent >= percent {
		price = percentOff(item.Price, salePercent)
	} else if percent > 0 {
		price = percentOff(item.Price, percent)
	}
	switch item.Kind {
	case db.ShopItemKindGrant:
		price = grantPrice(item, quantity, a.StampsPerHour)
		worth := quantity * *item.GrantCents
		grantCents = &worth
	case db.ShopItemKindTicket:
		sold, err := q.CountSold(r.Context(), item.ID)
		if err != nil {
			respond.ServerError(w, r, err)
			return
		}
		price = ticketPrice(item, sold)
		if lock, err := q.GetPriceLock(r.Context(), user.ID); err == nil && *lock.LockedPrice < price {
			price = *lock.LockedPrice
		} else if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			respond.ServerError(w, r, err)
			return
		}
	case db.ShopItemKindPriceLock:
		lockIn, problem, err := lockProblem(r.Context(), q, user.ID)
		if err != nil {
			respond.ServerError(w, r, err)
			return
		}
		if problem != "" {
			respond.Error(w, http.StatusConflict, problem)
			return
		}
		status, lockedPrice = db.OrderStatusFulfilled, &lockIn
	}
	var coupon *db.SpecialStamp
	if takesCoupons(item) {
		c, err := q.CouponOnItem(r.Context(), db.CouponOnItemParams{UserID: user.ID, ShopItemID: &item.ID})
		if err == nil {
			coupon, price = &c, couponPrice(price)
		} else if !errors.Is(err, pgx.ErrNoRows) {
			respond.ServerError(w, r, err)
			return
		}
	}
	if locked.Stamps < price {
		respond.Error(w, http.StatusUnprocessableEntity, fmt.Sprintf(
			"That costs %d tickets and you have %d, so you need %d more.", price, locked.Stamps, price-locked.Stamps))
		return
	}

	order, err := q.CreateOrder(r.Context(), db.CreateOrderParams{
		UserID:          user.ID,
		ShopItemID:      item.ID,
		Price:           price,
		ShippingAddress: address,
		Status:          status,
		LockedPrice:     lockedPrice,
		Quantity:        quantity,
		GrantCents:      grantCents,
	})
	if err != nil {
		respond.ServerError(w, r, err)
		return
	}
	if coupon != nil {
		if err := q.UseCoupon(r.Context(), db.UseCouponParams{ID: coupon.ID, OrderID: &order.ID}); err != nil {
			respond.ServerError(w, r, err)
			return
		}
	}
	// The ledger refuses to go below zero, so this is the real guard; the
	// check above is just for a friendlier message.
	if _, err := q.AddStampEntry(r.Context(), db.AddStampEntryParams{
		UserID:  user.ID,
		Kind:    db.StampEntryKindPurchase,
		Amount:  -price,
		OrderID: &order.ID,
	}); db.IsNotEnoughStamps(err) {
		respond.Error(w, http.StatusUnprocessableEntity, "You don't have enough tickets for that.")
		return
	} else if err != nil {
		respond.ServerError(w, r, err)
		return
	}
	if err := q.TakeShopItemStock(r.Context(), db.TakeShopItemStockParams{ID: item.ID, Quantity: quantity}); err != nil {
		respond.ServerError(w, r, err)
		return
	}
	if err := tx.Commit(r.Context()); err != nil {
		respond.ServerError(w, r, err)
		return
	}
	// That was the last ticket, so price locks nobody used get their stamps
	// back. If this fails, RunPriceLockRefunds tries again.
	if item.Kind == db.ShopItemKindTicket && item.Stock != nil && *item.Stock == 1 {
		if err := a.RefundPriceLocks(context.WithoutCancel(r.Context())); err != nil {
			log.Printf("refunding price locks: %v", err)
		}
	}
	respond.JSON(w, http.StatusCreated, toOrderJSON(order, item))
}

// checkVerified returns a problem, and the status to respond with, unless
// user's identity is verified and they're eligible for YSWS programs. What we
// stored at sign-in can be out of date, so if it doesn't say they're
// verified, it asks Hack Club Auth again and saves the answer.
func (a *API) checkVerified(r *http.Request, user *db.User) (int, string) {
	if user.VerificationStatus == "verified" && user.YswsEligible {
		return 0, ""
	}
	result, err := a.HCA.CheckVerification(r.Context(), user.HcaID)
	if err != nil {
		log.Printf("checking verification for user %d: %v", user.ID, err)
		return http.StatusBadGateway, "Couldn't check your verification with Hack Club Auth. Please try again in a bit."
	}
	status, eligible := "", false
	switch result {
	case hca.VerifiedEligible:
		status, eligible = "verified", true
	case hca.VerifiedButOver18:
		status = "verified"
	case hca.VerificationPending:
		status = "pending"
	case hca.NeedsSubmission:
		status = "needs_submission"
	case hca.Rejected:
		status = "ineligible"
	}
	if status != "" {
		if _, err := a.Queries.SetUserVerification(r.Context(), db.SetUserVerificationParams{
			ID: user.ID, VerificationStatus: status, YswsEligible: eligible,
		}); err != nil {
			log.Printf("saving verification for user %d: %v", user.ID, err)
		}
	}

	switch result {
	case hca.VerifiedEligible:
		return 0, ""
	case hca.VerificationPending:
		return http.StatusForbidden, "Your identity verification is still being reviewed. You can buy things once it's approved."
	case hca.VerifiedButOver18, hca.Rejected:
		return http.StatusForbidden, "Hack Club Auth says you're not eligible for YSWS programs, so you can't buy from the shop."
	default:
		return http.StatusForbidden, "Verify your identity at auth.hackclub.com before buying anything."
	}
}

// sentToSomeone says if a kind is a thing someone gets: physical, shipped
// to them, or digital, emailed to them.
func sentToSomeone(kind db.ShopItemKind) bool {
	return kind == db.ShopItemKindPhysical || kind == db.ShopItemKindDigital
}

// shopItemFields is the body of POST and PATCH /admin/shop-items. Fields left
// out aren't changed.
type shopItemFields struct {
	Kind         *db.ShopItemKind `json:"kind"`
	Name         *string          `json:"name"`
	Description  *string          `json:"description"`
	ImageURL     optional[string] `json:"image_url"`
	Price        *int64           `json:"price"` // checked to fit an int32 in apply
	StipendCents optional[int32]  `json:"stipend_cents"`
	Stock        optional[int32]  `json:"stock"`
	MaxPerUser   optional[int32]  `json:"max_per_user"`
	Active       *bool            `json:"active"`
	Position     *int32           `json:"position"`
	BatchSize    optional[int32]  `json:"batch_size"`
	BatchStep    optional[int32]  `json:"batch_step"`
	Emporium     *bool            `json:"emporium"`
	// Grants: what a piece is worth and the rate per approved hour, in
	// cents. With a rate, the price follows from them and price is ignored;
	// with grant_cents_per_hour null, price is what a piece costs.
	GrantCents        optional[int32] `json:"grant_cents"`
	GrantCentsPerHour optional[int32] `json:"grant_cents_per_hour"`
	// Where it can go: {"rule": "only", "countries": ["US"]} or
	// {"rule": "except", "countries": ["IN"]}, or everywhere.
	Regions  *regionsJSON     `json:"regions"`
	Category optional[string] `json:"category"`
	// Whether discount stamps go on it; true unless set.
	TakesCoupons *bool `json:"takes_coupons"`
	// Its own discount (sale.go): a percent from 1 to 99, or null for none,
	// and when it ends by itself, or null for until it's taken off. Taking
	// the percent off takes the end with it.
	DiscountPercent optional[int32]     `json:"discount_percent"`
	DiscountEndsAt  optional[time.Time] `json:"discount_ends_at"`
	// Grants: how its HCB card grants are set up, all of it at once.
	HCB *hcbGrantSettingsJSON `json:"hcb"`
}

func (f shopItemFields) apply(item *db.ShopItem, stampsPerHour int) string {
	if f.Kind != nil {
		item.Kind = *f.Kind
	}
	if f.Name != nil {
		item.Name = strings.TrimSpace(*f.Name)
	}
	if f.Description != nil {
		item.Description = strings.TrimSpace(*f.Description)
	}
	if f.ImageURL.Set {
		item.ImageUrl = f.ImageURL.Value
	}
	if f.Price != nil {
		if *f.Price > math.MaxInt32 {
			return fmt.Sprintf("price can be at most %d.", math.MaxInt32)
		}
		item.Price = int32(max(*f.Price, 0))
	}
	if f.StipendCents.Set {
		item.StipendCents = f.StipendCents.Value
	}
	if f.Stock.Set {
		item.Stock = f.Stock.Value
	}
	if f.MaxPerUser.Set {
		item.MaxPerUser = f.MaxPerUser.Value
	}
	if f.Active != nil {
		item.Active = *f.Active
	}
	if f.TakesCoupons != nil {
		item.TakesCoupons = *f.TakesCoupons
	}
	if f.Position != nil {
		item.Position = *f.Position
	}
	if f.BatchSize.Set {
		item.BatchSize = f.BatchSize.Value
	}
	if f.BatchStep.Set {
		item.BatchStep = f.BatchStep.Value
	}
	if f.Emporium != nil {
		item.Emporium = *f.Emporium
	}
	if f.GrantCents.Set {
		item.GrantCents = f.GrantCents.Value
	}
	if f.GrantCentsPerHour.Set {
		item.GrantCentsPerHour = f.GrantCentsPerHour.Value
	}
	if f.Category.Set {
		item.Category = f.Category.Value
	}
	if f.DiscountPercent.Set {
		item.DiscountPercent = f.DiscountPercent.Value
		if item.DiscountPercent == nil && !f.DiscountEndsAt.Set {
			item.DiscountEndsAt = nil
		}
	}
	if f.DiscountEndsAt.Set {
		item.DiscountEndsAt = f.DiscountEndsAt.Value
	}
	if item.RegionRule == "" {
		item.RegionRule = regionsEverywhere
	}
	if f.Regions != nil {
		if problem := applyRegions(item, *f.Regions); problem != "" {
			return problem
		}
	}
	isGrant := item.Kind == db.ShopItemKindGrant
	if isGrant && item.GrantCents != nil && item.GrantCentsPerHour != nil && *item.GrantCents > 0 && *item.GrantCentsPerHour > 0 {
		item.Price = grantPrice(*item, 1, stampsPerHour)
	}
	switch {
	case item.Kind == db.ShopItemKindStipend:
		return "Stipends are grants now: make it a grant, with grant_cents what it's worth and no grant_cents_per_hour to keep its price."
	case isGrant != (item.GrantCents != nil):
		return "Grants need grant_cents, and nothing else can have it."
	case !isGrant && item.GrantCentsPerHour != nil:
		return "Only grants have grant_cents_per_hour."
	case isGrant && (*item.GrantCents <= 0 || (item.GrantCentsPerHour != nil && *item.GrantCentsPerHour <= 0)):
		return "grant_cents and grant_cents_per_hour have to be above 0."
	case !isGrant && f.HCB != nil:
		return "Only grants have HCB settings."
	case isGrant && item.MaxPerUser != nil:
		return "Grants are sold in pieces, so they can't have max_per_user. Use stock, in pieces, to cap the budget."
	case item.Emporium && (item.Kind == db.ShopItemKindTicket || item.Kind == db.ShopItemKindPriceLock):
		return "Rail passes and price locks belong in the shop, not the Emporium."
	case item.Category != nil && !slices.Contains(itemCategories, *item.Category):
		return fmt.Sprintf("category has to be one of %v, or null.", itemCategories)
	case item.Category != nil && (item.Kind == db.ShopItemKindTicket || item.Kind == db.ShopItemKindPriceLock):
		return "Rail passes and price locks have their own place in the shop, so they can't have a category."
	case item.DiscountPercent != nil && !takesDiscounts(*item):
		return "Rail passes, price locks and grants can't be discounted."
	case item.DiscountPercent != nil && (*item.DiscountPercent < 1 || *item.DiscountPercent > 99):
		return "discount_percent has to be between 1 and 99, or null for no discount."
	case item.DiscountEndsAt != nil && item.DiscountPercent == nil:
		return "discount_ends_at needs a discount_percent to end."
	case !item.Kind.Valid():
		return fmt.Sprintf("kind has to be one of %v.", db.AllShopItemKindValues())
	case item.Name == "" || len(item.Name) > 100:
		return "Give it a name under 100 characters."
	case item.ImageUrl != nil && !isWebURL(*item.ImageUrl):
		return "image_url has to start with http:// or https://."
	case item.Price <= 0:
		return "price has to be above 0."
	case (item.Kind == db.ShopItemKindStipend) != (item.StipendCents != nil):
		return "Stipends need stipend_cents, and nothing else can have it."
	case item.StipendCents != nil && *item.StipendCents <= 0:
		return "stipend_cents has to be above 0."
	case item.Stock != nil && *item.Stock < 0:
		return "stock can't be negative."
	case item.MaxPerUser != nil && *item.MaxPerUser <= 0:
		return "max_per_user has to be above 0."
	case item.Kind == db.ShopItemKindTicket && (item.MaxPerUser == nil || *item.MaxPerUser != 1):
		return "Rail passes are one per person, so max_per_user has to be 1."
	case item.Kind == db.ShopItemKindPriceLock && (item.MaxPerUser == nil || *item.MaxPerUser != 1):
		return "Price locks are one per person, so max_per_user has to be 1."
	case (item.BatchSize == nil) != (item.BatchStep == nil):
		return "Set batch_size and batch_step together, or neither."
	case item.BatchSize != nil && item.Kind != db.ShopItemKindTicket:
		return "Only rail passes sell in batches."
	case item.BatchSize != nil && (*item.BatchSize <= 0 || *item.BatchStep <= 0):
		return "batch_size and batch_step have to be above 0."
	case item.BatchSize != nil && item.Stock == nil:
		return "Rail passes sold in batches need a stock: how many there are across every batch."
	}
	return ""
}

func (a *API) adminListShopItems(w http.ResponseWriter, r *http.Request) {
	items, err := a.Queries.ListAllShopItems(r.Context())
	if err != nil {
		respond.ServerError(w, r, err)
		return
	}
	sold, err := a.soldByItem(r.Context())
	if err != nil {
		respond.ServerError(w, r, err)
		return
	}
	hcbSettings, err := a.Queries.ListHCBGrantSettings(r.Context())
	if err != nil {
		respond.ServerError(w, r, err)
		return
	}
	hcbByItem := map[int64]db.HcbGrantSetting{}
	for _, gs := range hcbSettings {
		hcbByItem[gs.ShopItemID] = gs
	}
	out := []shopItemJSON{}
	for _, item := range items {
		j := toShopItemJSON(item, 0)
		if item.Kind == db.ShopItemKindTicket {
			j.Batches = toBatchesJSON(item, sold[item.ID])
		}
		if item.Kind == db.ShopItemKindGrant {
			j.HCB = toHCBGrantSettingsJSON(hcbByItem[item.ID])
		}
		out = append(out, j)
	}
	respond.JSON(w, http.StatusOK, out)
}

// adminCreateShopItem adds an item. Tickets and price locks default to one
// per person.
func (a *API) adminCreateShopItem(w http.ResponseWriter, r *http.Request) {
	var fields shopItemFields
	if !decode(w, r, &fields) {
		return
	}
	item := db.ShopItem{Active: true, TakesCoupons: true}
	if fields.Kind != nil && (*fields.Kind == db.ShopItemKindTicket || *fields.Kind == db.ShopItemKindPriceLock) && !fields.MaxPerUser.Set {
		one := int32(1)
		item.MaxPerUser = &one
	}
	// A grant defaults to $5 pieces at its price a piece; grant_cents_per_hour
	// prices it by the hour instead. Like anything else, it's in the shop
	// unless emporium says the Emporium.
	if fields.Kind != nil && *fields.Kind == db.ShopItemKindGrant {
		piece := int32(500)
		item.GrantCents = &piece
	}
	if problem := fields.apply(&item, a.StampsPerHour); problem != "" {
		respond.Error(w, http.StatusUnprocessableEntity, problem)
		return
	}
	var hcbSettings hcbGrantSettingsJSON
	if fields.HCB != nil {
		hcbSettings = *fields.HCB
	}
	if _, problem := hcbSettings.params(0); problem != "" {
		respond.Error(w, http.StatusUnprocessableEntity, problem)
		return
	}
	tx, err := a.Pool.Begin(r.Context())
	if err != nil {
		respond.ServerError(w, r, err)
		return
	}
	defer tx.Rollback(r.Context())
	q := a.Queries.WithTx(tx)
	item, err = q.CreateShopItem(r.Context(), db.CreateShopItemParams{
		Kind: item.Kind, Name: item.Name, Description: item.Description, ImageUrl: item.ImageUrl, Price: item.Price,
		StipendCents: item.StipendCents, Stock: item.Stock, MaxPerUser: item.MaxPerUser, Active: item.Active,
		Position: item.Position, BatchSize: item.BatchSize, BatchStep: item.BatchStep,
		Emporium: item.Emporium, GrantCents: item.GrantCents, GrantCentsPerHour: item.GrantCentsPerHour,
		RegionRule: item.RegionRule, RegionCountries: toRegionsJSON(item).Countries, Category: item.Category,
		TakesCoupons: item.TakesCoupons, DiscountPercent: item.DiscountPercent, DiscountEndsAt: item.DiscountEndsAt,
	})
	if err != nil {
		respond.ServerError(w, r, err)
		return
	}
	j := toShopItemJSON(item, 0)
	if item.Kind == db.ShopItemKindGrant {
		params, _ := hcbSettings.params(item.ID)
		gs, err := q.UpsertHCBGrantSettings(r.Context(), params)
		if err != nil {
			respond.ServerError(w, r, err)
			return
		}
		j.HCB = toHCBGrantSettingsJSON(gs)
	}
	if err := tx.Commit(r.Context()); err != nil {
		respond.ServerError(w, r, err)
		return
	}
	respond.JSON(w, http.StatusCreated, j)
}

// adminUpdateShopItem edits an item. Price and discount changes don't affect
// existing orders, which keep what was paid. Coupons on an item go back in their
// owners' boxes if it's taken out of the shop, made something coupons don't
// go on, or moved in or out of the Emporium or given different regions,
// which can take it out of someone's shop with their coupon on it.
func (a *API) adminUpdateShopItem(w http.ResponseWriter, r *http.Request) {
	id, ok := idParam(w, r, "itemID")
	if !ok {
		return
	}
	var fields shopItemFields
	if !decode(w, r, &fields) {
		return
	}
	tx, err := a.Pool.Begin(r.Context())
	if err != nil {
		respond.ServerError(w, r, err)
		return
	}
	defer tx.Rollback(r.Context())
	q := a.Queries.WithTx(tx)

	item, err := q.LockShopItem(r.Context(), id)
	if errors.Is(err, pgx.ErrNoRows) {
		respond.Error(w, http.StatusNotFound, "That item doesn't exist.")
		return
	}
	if err != nil {
		respond.ServerError(w, r, err)
		return
	}
	before := item
	if problem := fields.apply(&item, a.StampsPerHour); problem != "" {
		respond.Error(w, http.StatusUnprocessableEntity, problem)
		return
	}
	// Physical and digital items are sold the same way but for the address,
	// so one can become the other. Nothing else changes kind: its orders and
	// rules depend on it.
	if item.Kind != before.Kind && !(sentToSomeone(before.Kind) && sentToSomeone(item.Kind)) {
		respond.Error(w, http.StatusUnprocessableEntity, "Only physical and digital items can switch kinds.")
		return
	}
	item, err = q.UpdateShopItem(r.Context(), db.UpdateShopItemParams{
		ID: item.ID, Kind: item.Kind, Name: item.Name, Description: item.Description, ImageUrl: item.ImageUrl, Price: item.Price,
		StipendCents: item.StipendCents, Stock: item.Stock, MaxPerUser: item.MaxPerUser, Active: item.Active,
		Position: item.Position, BatchSize: item.BatchSize, BatchStep: item.BatchStep,
		Emporium: item.Emporium, GrantCents: item.GrantCents, GrantCentsPerHour: item.GrantCentsPerHour,
		RegionRule: item.RegionRule, RegionCountries: toRegionsJSON(item).Countries, Category: item.Category,
		TakesCoupons: item.TakesCoupons, DiscountPercent: item.DiscountPercent, DiscountEndsAt: item.DiscountEndsAt,
	})
	if err != nil {
		respond.ServerError(w, r, err)
		return
	}
	var hcbSettings *db.HcbGrantSetting
	if fields.HCB != nil {
		params, problem := fields.HCB.params(item.ID)
		if problem != "" {
			respond.Error(w, http.StatusUnprocessableEntity, problem)
			return
		}
		gs, err := q.UpsertHCBGrantSettings(r.Context(), params)
		if err != nil {
			respond.ServerError(w, r, err)
			return
		}
		hcbSettings = &gs
	} else if item.Kind == db.ShopItemKindGrant {
		gs, err := q.GetHCBGrantSettings(r.Context(), item.ID)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			respond.ServerError(w, r, err)
			return
		}
		hcbSettings = &gs
	}
	if !item.Active || !takesCoupons(item) || item.Emporium != before.Emporium ||
		item.RegionRule != before.RegionRule || !slices.Equal(item.RegionCountries, before.RegionCountries) {
		if err := q.ReturnItemCoupons(r.Context(), &item.ID); err != nil {
			respond.ServerError(w, r, err)
			return
		}
	}
	if err := tx.Commit(r.Context()); err != nil {
		respond.ServerError(w, r, err)
		return
	}
	j := toShopItemJSON(item, 0)
	if hcbSettings != nil {
		j.HCB = toHCBGrantSettingsJSON(*hcbSettings)
	}
	respond.JSON(w, http.StatusOK, j)
}

type adminOrderJSON struct {
	orderJSON
	User  adminUserJSON `json:"user"`
	Notes *string       `json:"notes"`
	// The HCB card grant it went out on, or is going out on (hcbgrants.go).
	HCBGrant *hcbGrantJSON `json:"hcb_grant"`
}

// adminListOrders lists every order, oldest first: ?status=pending for the
// ones still to fulfill.
func (a *API) adminListOrders(w http.ResponseWriter, r *http.Request) {
	var status *db.OrderStatus
	if s := db.OrderStatus(r.URL.Query().Get("status")); s != "" {
		if !s.Valid() {
			respond.Error(w, http.StatusUnprocessableEntity, fmt.Sprintf("status has to be one of %v.", db.AllOrderStatusValues()))
			return
		}
		status = &s
	}
	rows, err := a.Queries.AdminListOrders(r.Context(), status)
	if err != nil {
		respond.ServerError(w, r, err)
		return
	}
	grants, err := a.Queries.ListOrderHCBGrants(r.Context())
	if err != nil {
		respond.ServerError(w, r, err)
		return
	}
	now := time.Now()
	grantOf := map[int64]hcbGrantJSON{}
	for _, g := range grants {
		grantOf[g.OrderID] = toHCBGrantJSON(g.HcbGrant, now)
	}
	out := []adminOrderJSON{}
	for _, row := range rows {
		j := adminOrderJSON{
			orderJSON: toOrderJSON(row.Order, row.ShopItem),
			User:      toAdminUserJSON(row.User),
			Notes:     row.Order.Notes,
		}
		if g, ok := grantOf[row.Order.ID]; ok {
			j.HCBGrant = &g
		}
		out = append(out, j)
	}
	respond.JSON(w, http.StatusOK, out)
}

// adminUpdateOrder marks a pending order fulfilled or cancelled: {"status":
// "fulfilled", "notes": "..."}. A fulfilled order can still be cancelled, to
// refund it. Cancelling refunds the stamps, puts the item back in stock, and
// puts a coupon the order used back in its owner's box.
func (a *API) adminUpdateOrder(w http.ResponseWriter, r *http.Request) {
	id, ok := idParam(w, r, "orderID")
	if !ok {
		return
	}
	var body struct {
		Status db.OrderStatus `json:"status"`
		Notes  *string        `json:"notes"`
		// Refunding an order that went out on an HCB grant: a superadmin
		// saying the money is back (the card grant was cancelled on HCB).
		HCBRecovered bool `json:"hcb_recovered"`
	}
	if !decode(w, r, &body) {
		return
	}
	if body.Status != db.OrderStatusFulfilled && body.Status != db.OrderStatusCancelled {
		respond.Error(w, http.StatusUnprocessableEntity, `status has to be "fulfilled" or "cancelled".`)
		return
	}

	tx, err := a.Pool.Begin(r.Context())
	if err != nil {
		respond.ServerError(w, r, err)
		return
	}
	defer tx.Rollback(r.Context())
	q := a.Queries.WithTx(tx)

	order, err := q.LockOrder(r.Context(), id)
	if errors.Is(err, pgx.ErrNoRows) {
		respond.Error(w, http.StatusNotFound, "That order doesn't exist.")
		return
	}
	if err != nil {
		respond.ServerError(w, r, err)
		return
	}
	refund := order.Status == db.OrderStatusFulfilled && body.Status == db.OrderStatusCancelled
	if order.Status != db.OrderStatusPending && !refund {
		respond.Error(w, http.StatusConflict, fmt.Sprintf("This order is already %s.", order.Status))
		return
	}
	// An order going out on an HCB grant waits until it's known whether HCB
	// made it: it's fulfilled if so, and back in the queue if not. One that
	// went out is only refunded once a superadmin says the money is back,
	// or the person would have the grant and their tickets.
	if order.HcbGrantID != nil {
		grant, err := q.GetHCBGrant(r.Context(), *order.HcbGrantID)
		if err != nil {
			respond.ServerError(w, r, err)
			return
		}
		switch {
		case grant.Status == db.HcbGrantStatusSending || grant.Status == db.HcbGrantStatusUnknown:
			respond.Error(w, http.StatusConflict, fmt.Sprintf("This order is on HCB grant #%d, which is %s. Settle it under To check, in Orders → Grants, first.", grant.ID, grant.Status))
			return
		case grant.Status == db.HcbGrantStatusSent && refund && (!body.HCBRecovered || auth.User(r.Context()).Role != db.UserRoleSuperadmin):
			respond.Error(w, http.StatusConflict, fmt.Sprintf("This order went out as HCB card grant %s (%s, for all its orders). Cancel or withdraw it on HCB first; then a superadmin can refund the order, saying the money is back.", deref(grant.HcbID), money(int64(grant.AmountCents))))
			return
		case grant.Status == db.HcbGrantStatusSent && refund:
			note := fmt.Sprintf("Refunded after HCB card grant %s was recovered.", deref(grant.HcbID))
			if body.Notes == nil || strings.TrimSpace(*body.Notes) == "" {
				body.Notes = &note
			} else {
				body.Notes = ptr(strings.TrimSpace(*body.Notes) + " " + note)
			}
		}
	}
	notes := order.Notes
	if body.Notes != nil {
		notes = nonEmpty(strings.TrimSpace(*body.Notes))
	}
	order, err = q.SetOrderStatus(r.Context(), db.SetOrderStatusParams{ID: order.ID, Status: body.Status, Notes: notes})
	if err != nil {
		respond.ServerError(w, r, err)
		return
	}
	if body.Status == db.OrderStatusCancelled {
		if _, err := q.AddStampEntry(r.Context(), db.AddStampEntryParams{
			UserID:  order.UserID,
			Kind:    db.StampEntryKindRefund,
			Amount:  order.Price,
			OrderID: &order.ID,
		}); err != nil {
			respond.ServerError(w, r, err)
			return
		}
		if err := q.ReturnShopItemStock(r.Context(), db.ReturnShopItemStockParams{ID: order.ShopItemID, Quantity: order.Quantity}); err != nil {
			respond.ServerError(w, r, err)
			return
		}
		if err := q.ReturnOrderCoupon(r.Context(), &order.ID); err != nil {
			respond.ServerError(w, r, err)
			return
		}
	}
	item, err := q.GetShopItem(r.Context(), order.ShopItemID)
	if err != nil {
		respond.ServerError(w, r, err)
		return
	}
	if err := tx.Commit(r.Context()); err != nil {
		respond.ServerError(w, r, err)
		return
	}
	respond.JSON(w, http.StatusOK, toOrderJSON(order, item))
}

// adminAdjustStamps adds or takes away stamps by hand, with a note saying
// why: {"amount": -300, "note": "clawback: copied project"}. It can take
// someone below zero.
func (a *API) adminAdjustStamps(w http.ResponseWriter, r *http.Request) {
	admin := auth.User(r.Context())
	userID, ok := idParam(w, r, "userID")
	if !ok {
		return
	}
	var body struct {
		Amount int32  `json:"amount"`
		Note   string `json:"note"`
	}
	if !decode(w, r, &body) {
		return
	}
	body.Note = strings.TrimSpace(body.Note)
	switch {
	case body.Amount == 0:
		respond.Error(w, http.StatusUnprocessableEntity, "amount can't be 0.")
		return
	case body.Note == "" || len(body.Note) > 1000:
		respond.Error(w, http.StatusUnprocessableEntity, "Add a note under 1,000 characters saying why.")
		return
	}
	tx, err := a.Pool.Begin(r.Context())
	if err != nil {
		respond.ServerError(w, r, err)
		return
	}
	defer tx.Rollback(r.Context())
	q := a.Queries.WithTx(tx)

	if _, err := q.LockUser(r.Context(), userID); errors.Is(err, pgx.ErrNoRows) {
		respond.Error(w, http.StatusNotFound, "That user doesn't exist.")
		return
	} else if err != nil {
		respond.ServerError(w, r, err)
		return
	}
	if _, err := q.AddStampEntry(r.Context(), db.AddStampEntryParams{
		UserID:    userID,
		Kind:      db.StampEntryKindAdjustment,
		Amount:    body.Amount,
		CreatedBy: &admin.ID,
		Note:      &body.Note,
	}); err != nil {
		respond.ServerError(w, r, err)
		return
	}
	user, err := q.GetUser(r.Context(), userID)
	if err != nil {
		respond.ServerError(w, r, err)
		return
	}
	if err := tx.Commit(r.Context()); err != nil {
		respond.ServerError(w, r, err)
		return
	}
	respond.JSON(w, http.StatusCreated, toAdminUserJSON(user))
}
