package api

// Grants go out as HCB card grants from the Crossroads org (package hcb).
// Travel stipends are grants too (migration 74).
//
// A grant order waits on the Orders page until it's sent. An admin sends a
// person's pending orders of one grant item as one card grant, or, with
// automatic sending on, Crossroads sends them once they're a day old
// (RunHCBGrants), as the superadmin who switched it on, while they're under
// the per-grant and per-day caps.
//
// HCB has no idempotency keys, so a grant is written down as sending before
// HCB is asked, and anything that doesn't say for sure whether HCB made it
// leaves it unknown: an admin checks HCB and says which. Nothing is ever
// tried again by itself, and anything going wrong switches automatic sending
// off.
//
// HCB has no sandbox either. Only the real site gets an HCB client
// (main.go); tests use a fake one.

import (
	"cmp"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/scherepi/crossroads-backend/auth"
	"github.com/scherepi/crossroads-backend/db"
	"github.com/scherepi/crossroads-backend/hcb"
	"github.com/scherepi/crossroads-backend/respond"
)

// HCBClient is what Crossroads uses of HCB: *hcb.Client, or a fake in tests.
type HCBClient interface {
	AuthorizeURL(state string) string
	Exchange(ctx context.Context, code string) (hcb.Token, error)
	Refresh(ctx context.Context, refreshToken string) (hcb.Token, error)
	Me(ctx context.Context, accessToken string) (hcb.User, error)
	CreateCardGrant(ctx context.Context, accessToken, org string, g hcb.NewCardGrant) (hcb.CardGrant, error)
	ListCardGrants(ctx context.Context, accessToken, org string) ([]hcb.CardGrant, error)
	Revoke(ctx context.Context, token string) error
}

const (
	// How long a grant order waits before automatic sending sends it, so
	// there's a day to cancel it.
	hcbAutoHold = 24 * time.Hour
	// What a card grant's email and card say when its item doesn't set them.
	// ShopItems.svelte shows the same text.
	hcbDefaultInviteMessage = "Thank you for participating in Crossroads!"
	hcbDefaultInstructions  = "Only use this to buy the item(s) it's for, and make sure you add your receipt!"
	// A grant still sending after this is taken to be stuck: the server
	// stopped partway. An admin can settle it like an unknown one.
	hcbStuckAfter  = 5 * time.Minute
	hcbStateCookie = "crossroads_hcb_state"
)

var (
	errHCBOff          = errors.New("HCB isn't set up on this server")
	errHCBNotConnected = errors.New("HCB isn't connected: a superadmin connects it under Orders → Grants on the admin page")
	errOrdersChanged   = errors.New("those orders can't be sent any more: one was cancelled, fulfilled or already sent")
	// Automatic sending leaves this batch for an admin: over a cap, or the
	// person isn't eligible any more.
	errNotAutomatic = errors.New("that's left for an admin to send")
)

// hcbMaxGrantCents is the most one grant can be, by hand or not: it has to
// fit the database's integer, and nothing Crossroads sells comes close.
const hcbMaxGrantCents = 1_000_000 // $10,000

// HCBTokenKey turns a secret into the key the tokens are encrypted with in
// the database: HCB_TOKEN_KEY if it's set, so a copy of the database plus
// the client secret isn't enough, or else the client secret.
func HCBTokenKey(secret string) []byte {
	sum := sha256.Sum256([]byte("crossroads hcb tokens\x00" + secret))
	return sum[:]
}

func (a *API) sealHCB(plain string) ([]byte, error) {
	gcm, err := a.hcbCipher()
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, gcm.NonceSize())
	rand.Read(nonce)
	return gcm.Seal(nonce, nonce, []byte(plain), nil), nil
}

func (a *API) openHCB(sealed []byte) (string, error) {
	gcm, err := a.hcbCipher()
	if err != nil {
		return "", err
	}
	if len(sealed) < gcm.NonceSize() {
		return "", errors.New("hcb token is too short")
	}
	plain, err := gcm.Open(nil, sealed[:gcm.NonceSize()], sealed[gcm.NonceSize():], nil)
	if err != nil {
		return "", errors.New("can't decrypt the HCB token: HCB_CLIENT_SECRET changed? Connect HCB again")
	}
	return string(plain), nil
}

func (a *API) hcbCipher() (cipher.AEAD, error) {
	if len(a.HCBTokenKey) != 32 {
		return nil, errHCBOff
	}
	block, err := aes.NewCipher(a.HCBTokenKey)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// hcbToken is an access token for HCB, refreshed if it has run out. The
// settings row stays locked while it's refreshed, so two refreshes never
// race: HCB revokes a refresh token once it's been used.
func (a *API) hcbToken(ctx context.Context) (string, error) {
	if a.HCB == nil {
		return "", errHCBOff
	}
	tx, err := a.Pool.Begin(ctx)
	if err != nil {
		return "", err
	}
	defer tx.Rollback(ctx)
	q := a.Queries.WithTx(tx)
	s, err := q.LockHCBSettings(ctx)
	if err != nil {
		return "", err
	}
	if s.AccessToken == nil || s.RefreshToken == nil {
		return "", errHCBNotConnected
	}
	if s.TokenExpiresAt != nil && time.Now().Before(*s.TokenExpiresAt) {
		return a.openHCB(s.AccessToken)
	}
	refresh, err := a.openHCB(s.RefreshToken)
	if err != nil {
		return "", err
	}
	// A refresh mustn't be cut off partway by a closed page: the new tokens
	// have to be saved.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 45*time.Second)
	defer cancel()
	tok, err := a.HCB.Refresh(ctx, refresh)
	if hcb.Refused(err) {
		return "", fmt.Errorf("HCB won't renew Crossroads' access (%w): connect HCB again", err)
	}
	if err != nil {
		return "", fmt.Errorf("renewing HCB access: %w", err)
	}
	access, err := a.sealHCB(tok.AccessToken)
	if err != nil {
		return "", err
	}
	// Doorkeeper doesn't always hand out a new refresh token.
	newRefresh := s.RefreshToken
	if tok.RefreshToken != "" {
		if newRefresh, err = a.sealHCB(tok.RefreshToken); err != nil {
			return "", err
		}
	}
	if err := q.SetHCBTokens(ctx, db.SetHCBTokensParams{AccessToken: access, RefreshToken: newRefresh, TokenExpiresAt: &tok.ExpiresAt}); err != nil {
		return "", err
	}
	// Only use the new token once it's saved: until then the old refresh
	// token still works.
	if err := tx.Commit(ctx); err != nil {
		return "", err
	}
	return tok.AccessToken, nil
}

// grantBatch is orders to send as one card grant: pending orders of one
// grant item, all one person's.
type grantBatch struct {
	OrderIDs  []int64
	By        int64 // the admin sending it, or who switched automatic sending on
	Automatic bool
}

// sendHCBGrant sends a batch as one card grant. It returns the grant as it
// ended up, sent, failed or unknown, with a nil error, or an error and no
// grant if nothing was sent: errOrdersChanged, errNotAutomatic, or HCB not
// being reachable. A failed or unknown grant in automatic sending switches
// automatic sending off.
func (a *API) sendHCBGrant(ctx context.Context, b grantBatch) (db.HcbGrant, error) {
	if len(b.OrderIDs) == 0 {
		return db.HcbGrant{}, errOrdersChanged
	}
	token, err := a.hcbToken(ctx)
	if err != nil {
		return db.HcbGrant{}, err
	}

	// Write the grant down as sending, with its orders, before HCB is asked.
	tx, err := a.Pool.Begin(ctx)
	if err != nil {
		return db.HcbGrant{}, err
	}
	defer tx.Rollback(ctx)
	q := a.Queries.WithTx(tx)
	// Every send waits its turn, so the daily cap can't be overrun by two at
	// once.
	settings, err := q.LockHCBSettings(ctx)
	if err != nil {
		return db.HcbGrant{}, err
	}
	orders, err := q.LockGrantOrdersToSend(ctx, b.OrderIDs)
	if err != nil {
		return db.HcbGrant{}, err
	}
	if len(orders) != len(b.OrderIDs) {
		return db.HcbGrant{}, errOrdersChanged
	}
	var amount int64
	for _, o := range orders {
		if o.UserID != orders[0].UserID || o.ShopItemID != orders[0].ShopItemID {
			return db.HcbGrant{}, errors.New("one grant can only be one person's orders of one item")
		}
		amount += int64(*o.GrantCents)
	}
	userID, itemID := orders[0].UserID, orders[0].ShopItemID
	if userID == b.By {
		return db.HcbGrant{}, errors.New("nobody sends a grant to themselves: someone else has to")
	}
	if amount > hcbMaxGrantCents {
		return db.HcbGrant{}, fmt.Errorf("one grant can be at most %s; send it in parts", money(hcbMaxGrantCents))
	}
	if b.Automatic {
		if !settings.AutoSend || settings.AutoSendBy == nil || *settings.AutoSendBy != b.By {
			return db.HcbGrant{}, errors.New("automatic sending is off")
		}
		// Whoever switched it on has to still be a superadmin.
		if by, err := q.GetUser(ctx, b.By); err != nil {
			return db.HcbGrant{}, err
		} else if by.Role != db.UserRoleSuperadmin {
			return db.HcbGrant{}, fmt.Errorf("%s switched automatic sending on and isn't a superadmin any more", by.Name)
		}
		if amount > int64(settings.MaxAutoGrantCents) {
			return db.HcbGrant{}, errNotAutomatic
		}
		sent, err := q.AutoGrantCentsSince(ctx, time.Now().Add(-24*time.Hour))
		if err != nil {
			return db.HcbGrant{}, err
		}
		if sent+amount > int64(settings.MaxAutoDayCents) {
			return db.HcbGrant{}, errNotAutomatic
		}
	}
	user, err := q.GetUser(ctx, userID)
	if err != nil {
		return db.HcbGrant{}, err
	}
	if b.Automatic && !user.YswsEligible {
		return db.HcbGrant{}, errNotAutomatic
	}
	email := strings.ToLower(strings.TrimSpace(user.Email))
	if email == "" {
		return db.HcbGrant{}, errors.New("they have no email to send the grant to")
	}
	gs, err := q.GetHCBGrantSettings(ctx, itemID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return db.HcbGrant{}, err
	}
	item, err := q.GetShopItem(ctx, itemID)
	if err != nil {
		return db.HcbGrant{}, err
	}
	grant, err := q.CreateHCBGrant(ctx, db.CreateHCBGrantParams{
		UserID: userID, ShopItemID: itemID, Email: email, AmountCents: int32(amount),
		Automatic: b.Automatic, SentBy: b.By,
	})
	if err != nil {
		return db.HcbGrant{}, err
	}
	if err := q.AttachOrdersToHCBGrant(ctx, db.AttachOrdersToHCBGrantParams{GrantID: &grant.ID, Ids: b.OrderIDs}); err != nil {
		return db.HcbGrant{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return db.HcbGrant{}, err
	}

	// From here the grant is on record, so whatever happens it ends up sent,
	// failed or unknown. An admin closing the page mustn't cut HCB off
	// partway.
	sendCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	made, sendErr := a.HCB.CreateCardGrant(sendCtx, token, a.HCBOrg, cardGrantRequest(email, amount, item.Name, gs, time.Now()))
	cancel()
	status, hcbID, problem := db.HcbGrantStatusSent, &made.ID, (*string)(nil)
	switch {
	case sendErr == nil && made.ID == "":
		status, hcbID = db.HcbGrantStatusUnknown, nil
		problem = ptr("HCB said it made the grant but didn't say its ID. Find it on HCB and mark it sent.")
	case hcb.Refused(sendErr):
		status, hcbID, problem = db.HcbGrantStatusFailed, nil, ptr(sendErr.Error())
	case sendErr != nil:
		status, hcbID = db.HcbGrantStatusUnknown, nil
		problem = ptr(fmt.Sprintf("Couldn't tell whether HCB made it (%v). Check HCB before doing anything else.", sendErr))
	}
	// Saving how it ended gets its own time, and a few tries: losing it
	// leaves a grant HCB may have made recorded as still sending.
	var saveErr error
	for try := range 3 {
		if try > 0 {
			time.Sleep(time.Duration(try) * time.Second)
		}
		saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		var saved db.HcbGrant
		saved, saveErr = a.finishHCBGrant(saveCtx, grant.ID, status, hcbID, problem, nil)
		cancel()
		if saveErr == nil {
			grant = saved
			break
		}
	}
	if saveErr != nil {
		why := fmt.Sprintf("Grant #%d ended %s (HCB ID %q) but couldn't be saved: %v. It shows as stuck under Orders → Grants.", grant.ID, status, made.ID, saveErr)
		log.Print("hcb: " + why)
		if b.Automatic {
			a.stopHCBAutoSend(ctx, why)
		}
		return grant, fmt.Errorf("%w: %s", errHCBNotSaved, why)
	}
	if b.Automatic && status != db.HcbGrantStatusSent {
		a.stopHCBAutoSend(ctx, fmt.Sprintf("Grant #%d to %s %s: %s", grant.ID, email, status, deref(problem)))
	}
	return grant, nil
}

// errHCBNotSaved is a grant that may have been sent, whose ending couldn't
// be saved.
var errHCBNotSaved = errors.New("the grant may have been sent")

func ptr[T any](v T) *T { return &v }

// finishHCBGrant records how a grant ended: sent fulfils its orders, failed
// lets go of them so they can be sent again.
func (a *API) finishHCBGrant(ctx context.Context, id int64, status db.HcbGrantStatus, hcbID, problem *string, resolvedBy *int64) (db.HcbGrant, error) {
	tx, err := a.Pool.Begin(ctx)
	if err != nil {
		return db.HcbGrant{ID: id}, err
	}
	defer tx.Rollback(ctx)
	q := a.Queries.WithTx(tx)
	grant, err := q.FinishHCBGrant(ctx, db.FinishHCBGrantParams{ID: id, Status: status, HcbID: hcbID, Error: problem, ResolvedBy: resolvedBy})
	if err != nil {
		return db.HcbGrant{ID: id}, err
	}
	switch status {
	case db.HcbGrantStatusSent:
		if err := q.FulfillHCBGrantOrders(ctx, db.FulfillHCBGrantOrdersParams{
			GrantID: &id, Notes: fmt.Sprintf("Sent as HCB card grant %s (%s).", *hcbID, money(int64(grant.AmountCents))),
		}); err != nil {
			return grant, err
		}
	case db.HcbGrantStatusFailed:
		if err := q.ReleaseHCBGrantOrders(ctx, &id); err != nil {
			return grant, err
		}
	}
	return grant, tx.Commit(ctx)
}

func money(cents int64) string { return fmt.Sprintf("$%d.%02d", cents/100, cents%100) }

func (a *API) stopHCBAutoSend(ctx context.Context, why string) {
	log.Printf("hcb: automatic sending switched off: %s", why)
	if err := a.Queries.StopHCBAutoSend(ctx, &why); err != nil {
		log.Printf("hcb: switching automatic sending off: %v", err)
	}
}

// hcbPurpose is the purpose a card grant gets when its item doesn't set one:
// the item's name, cut to what HCB takes.
func hcbPurpose(itemName string) string {
	name := []rune(strings.Join(strings.Fields(itemName), " "))
	if len(name) > hcb.MaxPurpose {
		name = append(name[:hcb.MaxPurpose-1], '…')
	}
	return string(name)
}

// cardGrantRequest is what HCB is sent for a grant, with the item's settings.
func cardGrantRequest(email string, amount int64, itemName string, gs db.HcbGrantSetting, now time.Time) hcb.NewCardGrant {
	g := hcb.NewCardGrant{
		AmountCents:              amount,
		Email:                    email,
		Purpose:                  hcbPurpose(itemName),
		MerchantLock:             deref(gs.MerchantLock),
		CategoryLock:             deref(gs.CategoryLock),
		KeywordLock:              deref(gs.KeywordLock),
		InviteMessage:            cmp.Or(deref(gs.InviteMessage), hcbDefaultInviteMessage),
		Instructions:             cmp.Or(deref(gs.Instructions), hcbDefaultInstructions),
		OneTimeUse:               gs.OneTimeUse,
		PreAuthorizationRequired: gs.PreAuthorizationRequired,
	}
	if gs.Purpose != nil {
		g.Purpose = *gs.Purpose
	}
	if gs.ExpiryDays != nil {
		g.ExpirationAt = now.UTC().AddDate(0, 0, int(*gs.ExpiryDays)).Format(time.DateOnly)
	}
	return g
}

// RunHCBGrants sends grant orders automatically every interval while
// automatic sending is on.
func (a *API) RunHCBGrants(ctx context.Context, interval time.Duration) {
	if a.HCB == nil {
		return
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		if err := a.SendHCBGrantsNow(ctx, time.Now()); err != nil && ctx.Err() == nil {
			log.Printf("sending grants automatically: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// SendHCBGrantsNow is one round of RunHCBGrants: each person's pending
// orders of each grant item that are at least a day old go as one grant.
// Grants over the per-grant cap, past the daily cap, or to whoever switched
// it on wait for an admin.
func (a *API) SendHCBGrantsNow(ctx context.Context, now time.Time) error {
	if a.HCB == nil {
		return nil
	}
	s, err := a.Queries.GetHCBSettings(ctx)
	if err != nil || !s.AutoSend || s.AutoSendBy == nil {
		return err
	}
	by := *s.AutoSendBy
	batches, err := a.Queries.ListAutoGrantBatches(ctx, now.Add(-hcbAutoHold))
	if err != nil {
		return err
	}
	for _, b := range batches {
		if b.UserID == by || b.AmountCents > int64(s.MaxAutoGrantCents) {
			continue
		}
		grant, err := a.sendHCBGrant(ctx, grantBatch{OrderIDs: b.OrderIds, By: by, Automatic: true})
		switch {
		case errors.Is(err, errNotAutomatic), errors.Is(err, errOrdersChanged):
			continue
		case errors.Is(err, errHCBNotSaved):
			return err // sendHCBGrant switched it off
		case err != nil:
			a.stopHCBAutoSend(ctx, err.Error())
			return err
		case grant.Status != db.HcbGrantStatusSent:
			return nil // sendHCBGrant switched it off
		}
	}
	return nil
}

// ---- Admin endpoints ----

type hcbGrantJSON struct {
	ID          int64             `json:"id"`
	Status      db.HcbGrantStatus `json:"status"`
	HCBID       *string           `json:"hcb_id"`
	Error       *string           `json:"error"`
	AmountCents int32             `json:"amount_cents"`
	Email       string            `json:"email"`
	Automatic   bool              `json:"automatic"`
	CreatedAt   time.Time         `json:"created_at"`
	FinishedAt  *time.Time        `json:"finished_at"`
	// Whether an admin can say how it ended: unknown, or stuck sending.
	NeedsChecking bool `json:"needs_checking"`
}

func toHCBGrantJSON(g db.HcbGrant, now time.Time) hcbGrantJSON {
	return hcbGrantJSON{
		ID: g.ID, Status: g.Status, HCBID: g.HcbID, Error: g.Error, AmountCents: g.AmountCents, Email: g.Email,
		Automatic: g.Automatic, CreatedAt: g.CreatedAt, FinishedAt: g.FinishedAt,
		NeedsChecking: hcbNeedsChecking(g, now),
	}
}

func hcbNeedsChecking(g db.HcbGrant, now time.Time) bool {
	return g.Status == db.HcbGrantStatusUnknown || (g.Status == db.HcbGrantStatusSending && now.Sub(g.CreatedAt) > hcbStuckAfter)
}

type hcbGrantListJSON struct {
	hcbGrantJSON
	User     adminUserJSON `json:"user"`
	ItemName string        `json:"item_name"`
	OrderIDs []int64       `json:"order_ids"`
}

// adminHCB is GET /admin/hcb: the connection, automatic sending, and the
// latest grants, the ones to check first.
func (a *API) adminHCB(w http.ResponseWriter, r *http.Request) {
	s, err := a.Queries.GetHCBSettings(r.Context())
	if err != nil {
		respond.ServerError(w, r, err)
		return
	}
	sentToday, err := a.Queries.AutoGrantCentsSince(r.Context(), time.Now().Add(-24*time.Hour))
	if err != nil {
		respond.ServerError(w, r, err)
		return
	}
	rows, err := a.Queries.ListHCBGrants(r.Context())
	if err != nil {
		respond.ServerError(w, r, err)
		return
	}
	now := time.Now()
	grants := []hcbGrantListJSON{}
	for _, row := range rows {
		grants = append(grants, hcbGrantListJSON{
			hcbGrantJSON: toHCBGrantJSON(row.HcbGrant, now),
			User:         toAdminUserJSON(row.User), ItemName: row.ItemName, OrderIDs: row.OrderIds,
		})
	}
	names, err := a.userNames(r.Context(), s.ConnectedBy, s.AutoSendBy)
	if err != nil {
		respond.ServerError(w, r, err)
		return
	}
	respond.JSON(w, http.StatusOK, struct {
		// Whether this server can talk to HCB at all: only the real site,
		// with HCB_CLIENT_ID and HCB_CLIENT_SECRET set.
		Available       bool               `json:"available"`
		Org             string             `json:"org"`
		Connected       bool               `json:"connected"`
		HCBUserName     *string            `json:"hcb_user_name"`
		ConnectedByName *string            `json:"connected_by_name"`
		ConnectedAt     *time.Time         `json:"connected_at"`
		AutoSend        bool               `json:"auto_send"`
		AutoSendByName  *string            `json:"auto_send_by_name"`
		AutoSendStopped *string            `json:"auto_send_stopped"`
		HoldHours       int                `json:"hold_hours"`
		MaxGrantCents   int32              `json:"max_auto_grant_cents"`
		MaxDayCents     int32              `json:"max_auto_day_cents"`
		AutoSentCents   int64              `json:"auto_sent_cents_24h"`
		Grants          []hcbGrantListJSON `json:"grants"`
	}{
		Available: a.HCB != nil, Org: a.HCBOrg, Connected: s.AccessToken != nil,
		HCBUserName: s.HcbUserName, ConnectedByName: names[0], ConnectedAt: s.ConnectedAt,
		AutoSend: s.AutoSend, AutoSendByName: names[1], AutoSendStopped: s.AutoSendStopped,
		HoldHours: int(hcbAutoHold.Hours()), MaxGrantCents: s.MaxAutoGrantCents, MaxDayCents: s.MaxAutoDayCents,
		AutoSentCents: sentToday, Grants: grants,
	})
}

// userNames looks up the names of the users given, nil for nil.
func (a *API) userNames(ctx context.Context, ids ...*int64) ([]*string, error) {
	out := make([]*string, len(ids))
	for i, id := range ids {
		if id == nil {
			continue
		}
		u, err := a.Queries.GetUser(ctx, *id)
		if err != nil {
			return nil, err
		}
		out[i] = &u.Name
	}
	return out, nil
}

// adminHCBSettings is PATCH /admin/hcb/settings {"auto_send": true,
// "max_auto_grant_cents": 25000, "max_auto_day_cents": 100000}, for
// superadmins. Automatic grants are sent as whoever last switched it on or
// changed its caps.
func (a *API) adminHCBSettings(w http.ResponseWriter, r *http.Request) {
	admin := auth.User(r.Context())
	if admin.Role != db.UserRoleSuperadmin {
		respond.Error(w, http.StatusForbidden, "Only superadmins can change how grants are sent.")
		return
	}
	var body struct {
		AutoSend      *bool  `json:"auto_send"`
		MaxGrantCents *int32 `json:"max_auto_grant_cents"`
		MaxDayCents   *int32 `json:"max_auto_day_cents"`
	}
	if !decode(w, r, &body) {
		return
	}
	s, err := a.Queries.GetHCBSettings(r.Context())
	if err != nil {
		respond.ServerError(w, r, err)
		return
	}
	params := db.SetHCBAutoSendParams{
		AutoSend: s.AutoSend, AutoSendStopped: s.AutoSendStopped,
		MaxAutoGrantCents: s.MaxAutoGrantCents, MaxAutoDayCents: s.MaxAutoDayCents,
	}
	if body.MaxGrantCents != nil {
		params.MaxAutoGrantCents = *body.MaxGrantCents
	}
	if body.MaxDayCents != nil {
		params.MaxAutoDayCents = *body.MaxDayCents
	}
	if params.MaxAutoGrantCents <= 0 || params.MaxAutoDayCents <= 0 {
		respond.Error(w, http.StatusUnprocessableEntity, "The caps have to be above $0.")
		return
	}
	if params.MaxAutoGrantCents > hcbMaxGrantCents {
		respond.Error(w, http.StatusUnprocessableEntity, fmt.Sprintf("The cap per grant can be at most %s.", money(hcbMaxGrantCents)))
		return
	}
	if body.AutoSend != nil {
		if *body.AutoSend && (a.HCB == nil || s.AccessToken == nil) {
			respond.Error(w, http.StatusConflict, "Connect HCB before switching automatic sending on.")
			return
		}
		params.AutoSend = *body.AutoSend
		params.AutoSendStopped = nil
	}
	// Whoever last switched it on or changed its caps is who it sends as.
	if params.AutoSend {
		params.AutoSendBy = &admin.ID
	}
	s, err = a.Queries.SetHCBAutoSend(r.Context(), params)
	if err != nil {
		respond.ServerError(w, r, err)
		return
	}
	respond.JSON(w, http.StatusOK, struct {
		AutoSend      bool  `json:"auto_send"`
		MaxGrantCents int32 `json:"max_auto_grant_cents"`
		MaxDayCents   int32 `json:"max_auto_day_cents"`
	}{s.AutoSend, s.MaxAutoGrantCents, s.MaxAutoDayCents})
}

// hcbState is the OAuth state for a connection started by userID: a random
// part, and a MAC tying it to them. A state cookie planted from another
// hackclub.com site can't be paired with a code for someone else's browser.
func (a *API) hcbState(userID int64, random string) string {
	mac := hmac.New(sha256.New, a.HCBTokenKey)
	fmt.Fprintf(mac, "hcb oauth state\x00%d\x00%s", userID, random)
	return random + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func (a *API) hcbStateOK(userID int64, state string) bool {
	random, _, ok := strings.Cut(state, ".")
	return ok && random != "" && hmac.Equal([]byte(state), []byte(a.hcbState(userID, random)))
}

// adminHCBConnect is GET /admin/hcb/connect, opened in the browser by a
// superadmin: it sends them to HCB to approve Crossroads, as one of the
// org's managers.
func (a *API) adminHCBConnect(w http.ResponseWriter, r *http.Request) {
	admin := auth.User(r.Context())
	if admin.Role != db.UserRoleSuperadmin {
		http.Error(w, "Only superadmins can connect HCB.", http.StatusForbidden)
		return
	}
	if a.HCB == nil {
		http.Error(w, "HCB isn't set up on this server.", http.StatusNotFound)
		return
	}
	state := a.hcbState(admin.ID, rand.Text())
	http.SetCookie(w, &http.Cookie{
		Name: hcbStateCookie, Value: state, Path: "/api/admin/hcb/",
		MaxAge: int((10 * time.Minute).Seconds()), HttpOnly: true,
		Secure: strings.HasPrefix(a.PublicURL, "https://"), SameSite: http.SameSiteLaxMode,
	})
	http.Redirect(w, r, a.HCB.AuthorizeURL(state), http.StatusFound)
}

// adminHCBCallback is where HCB sends the superadmin back:
// GET /admin/hcb/callback?code=...&state=... It keeps the tokens, revokes
// the ones they replace, and goes back to Orders → Grants with a result code
// (Grants.svelte says what each means).
func (a *API) adminHCBCallback(w http.ResponseWriter, r *http.Request) {
	back := func(result string) {
		http.Redirect(w, r, "/admin?tab=orders&view=grants&hcb="+result, http.StatusFound)
	}
	admin := auth.User(r.Context())
	cookie, err := r.Cookie(hcbStateCookie)
	http.SetCookie(w, &http.Cookie{Name: hcbStateCookie, Path: "/api/admin/hcb/", MaxAge: -1})
	query := r.URL.Query()
	switch {
	case admin.Role != db.UserRoleSuperadmin:
		back("not-superadmin")
		return
	case a.HCB == nil:
		back("off")
		return
	case err != nil || subtle.ConstantTimeCompare([]byte(query.Get("state")), []byte(cookie.Value)) != 1 ||
		!a.hcbStateOK(admin.ID, cookie.Value):
		back("expired")
		return
	case query.Get("error") != "":
		back("denied")
		return
	}
	tok, err := a.HCB.Exchange(r.Context(), query.Get("code"))
	if err != nil {
		log.Printf("hcb: exchanging the code: %v", err)
		back("exchange-failed")
		return
	}
	// Who approved is only shown to admins. The app's scopes (restricted
	// card_grants:read card_grants:write) don't include users:read, so HCB
	// refuses this, and the connection goes ahead without a name.
	me, err := a.HCB.Me(r.Context(), tok.AccessToken)
	if err != nil {
		log.Printf("hcb: reading the user, so connecting without a name: %v", err)
		me = hcb.User{}
	}
	access, err := a.sealHCB(tok.AccessToken)
	if err != nil {
		respond.ServerError(w, r, err)
		return
	}
	refresh, err := a.sealHCB(tok.RefreshToken)
	if err != nil {
		respond.ServerError(w, r, err)
		return
	}
	before, err := a.Queries.GetHCBSettings(r.Context())
	if err != nil {
		respond.ServerError(w, r, err)
		return
	}
	var name *string
	if n := strings.TrimSpace(me.Name + " " + me.Email); n != "" {
		name = &n
	}
	if _, err := a.Queries.SetHCBConnection(r.Context(), db.SetHCBConnectionParams{
		ConnectedBy: &admin.ID, HcbUserName: name, AccessToken: access, RefreshToken: refresh, TokenExpiresAt: &tok.ExpiresAt,
	}); err != nil {
		respond.ServerError(w, r, err)
		return
	}
	// A GET isn't in the audit log by itself, and this is the one that puts
	// a credential for the org's money in place.
	details, _ := json.Marshal(map[string]any{"hcb_user": name, "previous_hcb_user": before.HcbUserName})
	if err := a.Queries.AddAuditEvent(r.Context(), db.AddAuditEventParams{Kind: "hcb.connected", ActorID: &admin.ID, Details: details}); err != nil {
		log.Printf("hcb: recording the connection in the audit log: %v", err)
	}
	a.revokeHCBTokens(r.Context(), before)
	back("connected")
}

// revokeHCBTokens tells HCB to stop honouring the tokens in s, when they're
// being forgotten or replaced. It's best effort: Crossroads forgets them
// whether HCB answers or not.
func (a *API) revokeHCBTokens(ctx context.Context, s db.HcbSetting) {
	if a.HCB == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 20*time.Second)
	defer cancel()
	for _, sealed := range [][]byte{s.RefreshToken, s.AccessToken} {
		if sealed == nil {
			continue
		}
		token, err := a.openHCB(sealed)
		if err == nil {
			err = a.HCB.Revoke(ctx, token)
		}
		if err != nil {
			log.Printf("hcb: revoking an old token: %v", err)
		}
	}
}

// adminHCBDisconnect is DELETE /admin/hcb/connection: Crossroads revokes
// its HCB tokens and forgets them, and automatic sending goes off.
func (a *API) adminHCBDisconnect(w http.ResponseWriter, r *http.Request) {
	if auth.User(r.Context()).Role != db.UserRoleSuperadmin {
		respond.Error(w, http.StatusForbidden, "Only superadmins can disconnect HCB.")
		return
	}
	before, err := a.Queries.GetHCBSettings(r.Context())
	if err != nil {
		respond.ServerError(w, r, err)
		return
	}
	if _, err := a.Queries.DisconnectHCB(r.Context()); err != nil {
		respond.ServerError(w, r, err)
		return
	}
	a.revokeHCBTokens(r.Context(), before)
	w.WriteHeader(http.StatusNoContent)
}

// adminSendHCBGrant is POST /admin/hcb/grants {"order_ids": [1, 2]}: send
// those orders, one person's pending orders of one grant item, as one card
// grant now. It answers with the grant, which may have failed or be
// unknown; its error says what happened.
func (a *API) adminSendHCBGrant(w http.ResponseWriter, r *http.Request) {
	admin := auth.User(r.Context())
	var body struct {
		OrderIDs []int64 `json:"order_ids"`
	}
	if !decode(w, r, &body) {
		return
	}
	if len(body.OrderIDs) == 0 {
		respond.Error(w, http.StatusUnprocessableEntity, "Say which orders to send: order_ids.")
		return
	}
	grant, err := a.sendHCBGrant(r.Context(), grantBatch{OrderIDs: body.OrderIDs, By: admin.ID})
	switch {
	case errors.Is(err, errHCBNotSaved):
		respond.Error(w, http.StatusBadGateway, fmt.Sprintf("Grant #%d may have been sent, but Crossroads couldn't save how it ended. Don't send it again: check HCB and settle it under To check, in Orders → Grants.", grant.ID))
	case errors.Is(err, errHCBOff), errors.Is(err, errHCBNotConnected), errors.Is(err, errOrdersChanged):
		respond.Error(w, http.StatusConflict, sentence(err))
	case err != nil && !isServerSide(err):
		respond.Error(w, http.StatusUnprocessableEntity, sentence(err))
	case err != nil:
		respond.ServerError(w, r, err)
	default:
		respond.JSON(w, http.StatusOK, toHCBGrantJSON(grant, time.Now()))
	}
}

// isServerSide is whether an error from sendHCBGrant is Crossroads' own
// (the database), not something to tell the admin about in words.
func isServerSide(err error) bool {
	var pgErr interface{ SQLState() string }
	return errors.As(err, &pgErr) || errors.Is(err, context.Canceled)
}

func sentence(err error) string {
	s := err.Error()
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:] + "."
}

// hcbCandidates is the card grants on HCB that could be grant g: to the same
// email for the same amount, and not already some other Crossroads grant.
func (a *API) hcbCandidates(ctx context.Context, g db.HcbGrant) ([]hcb.CardGrant, error) {
	token, err := a.hcbToken(ctx)
	if err != nil {
		return nil, err
	}
	all, err := a.HCB.ListCardGrants(ctx, token, a.HCBOrg)
	if err != nil {
		return nil, fmt.Errorf("couldn't list HCB's card grants: %w", err)
	}
	recorded, err := a.Queries.ListRecordedHCBIDs(ctx)
	if err != nil {
		return nil, err
	}
	out := []hcb.CardGrant{}
	for _, c := range all {
		if strings.EqualFold(c.Email, g.Email) && c.AmountCents == int64(g.AmountCents) && !slices.Contains(recorded, c.ID) {
			out = append(out, c)
		}
	}
	return out, nil
}

// adminResolveHCBGrant is POST /admin/hcb/grants/{grantID}/resolve, for a
// grant that's unknown or stuck sending: {"status": "sent", "hcb_id":
// "cdg_..."} if HCB made it, which fulfils its orders, or {"status":
// "failed"} if it didn't, which puts them back for an admin to send.
//
// Crossroads checks HCB first: "sent" has to name a card grant to the same
// email for the same amount that isn't already another grant, and "failed"
// is refused while HCB has one. A superadmin can say "force": true when
// HCB's list can't be trusted (it's down, or the grant is too old to be in
// it). Nobody settles their own grant.
func (a *API) adminResolveHCBGrant(w http.ResponseWriter, r *http.Request) {
	admin := auth.User(r.Context())
	id, ok := idParam(w, r, "grantID")
	if !ok {
		return
	}
	var body struct {
		Status db.HcbGrantStatus `json:"status"`
		HCBID  string            `json:"hcb_id"`
		Force  bool              `json:"force"`
	}
	if !decode(w, r, &body) {
		return
	}
	body.HCBID = strings.TrimSpace(body.HCBID)
	if i := strings.LastIndex(body.HCBID, "/"); i >= 0 { // a pasted link
		body.HCBID = body.HCBID[i+1:]
	}
	switch {
	case body.Status != db.HcbGrantStatusSent && body.Status != db.HcbGrantStatusFailed:
		respond.Error(w, http.StatusUnprocessableEntity, `status has to be "sent" or "failed".`)
		return
	case body.Status == db.HcbGrantStatusSent && !strings.HasPrefix(body.HCBID, "cdg_"):
		respond.Error(w, http.StatusUnprocessableEntity, "Give the card grant's ID from HCB: it starts with cdg_.")
		return
	case body.Force && admin.Role != db.UserRoleSuperadmin:
		respond.Error(w, http.StatusForbidden, "Only superadmins can settle a grant without HCB's list agreeing.")
		return
	}
	grant, err := a.Queries.GetHCBGrant(r.Context(), id)
	if errors.Is(err, pgx.ErrNoRows) {
		respond.Error(w, http.StatusNotFound, "That grant doesn't exist.")
		return
	}
	if err != nil {
		respond.ServerError(w, r, err)
		return
	}
	if grant.UserID == admin.ID {
		respond.Error(w, http.StatusForbidden, "That grant is yours, so someone else has to settle it.")
		return
	}
	if !hcbNeedsChecking(grant, time.Now()) {
		respond.Error(w, http.StatusConflict, fmt.Sprintf("That grant is %s, so there's nothing to settle.", grant.Status))
		return
	}
	if body.Status == db.HcbGrantStatusSent {
		recorded, err := a.Queries.ListRecordedHCBIDs(r.Context())
		if err != nil {
			respond.ServerError(w, r, err)
			return
		}
		if slices.Contains(recorded, body.HCBID) {
			respond.Error(w, http.StatusConflict, body.HCBID+" is already another Crossroads grant.")
			return
		}
	}
	if !body.Force {
		candidates, err := a.hcbCandidates(r.Context(), grant)
		if err != nil {
			respond.Error(w, http.StatusBadGateway, sentence(err)+" A superadmin can settle it anyway.")
			return
		}
		match := slices.ContainsFunc(candidates, func(c hcb.CardGrant) bool { return c.ID == body.HCBID })
		switch {
		case body.Status == db.HcbGrantStatusSent && !match:
			respond.Error(w, http.StatusConflict, fmt.Sprintf("HCB has no card grant %s for %s to %s. A superadmin can settle it anyway.", body.HCBID, money(int64(grant.AmountCents)), grant.Email))
			return
		case body.Status == db.HcbGrantStatusFailed && len(candidates) > 0:
			respond.Error(w, http.StatusConflict, fmt.Sprintf("HCB has a card grant for %s to %s that isn't on any other Crossroads grant (%s), so it probably was made. Mark it sent instead.", money(int64(grant.AmountCents)), grant.Email, candidates[0].ID))
			return
		}
	}
	var hcbID *string
	problem := grant.Error
	if body.Status == db.HcbGrantStatusSent {
		hcbID = &body.HCBID
	} else {
		problem = ptr(strings.TrimSpace(deref(grant.Error) + " Checked on HCB: it wasn't made."))
	}
	grant, err = a.finishHCBGrant(r.Context(), id, body.Status, hcbID, problem, &admin.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		respond.Error(w, http.StatusConflict, "Someone settled that grant just now.")
		return
	}
	if err != nil {
		respond.ServerError(w, r, err)
		return
	}
	respond.JSON(w, http.StatusOK, toHCBGrantJSON(grant, time.Now()))
}

// adminHCBGrantMatches is GET /admin/hcb/grants/{grantID}/matches: the card
// grants on HCB that could be this one, to settle an unknown grant with.
func (a *API) adminHCBGrantMatches(w http.ResponseWriter, r *http.Request) {
	id, ok := idParam(w, r, "grantID")
	if !ok {
		return
	}
	grant, err := a.Queries.GetHCBGrant(r.Context(), id)
	if errors.Is(err, pgx.ErrNoRows) {
		respond.Error(w, http.StatusNotFound, "That grant doesn't exist.")
		return
	}
	if err != nil {
		respond.ServerError(w, r, err)
		return
	}
	candidates, err := a.hcbCandidates(r.Context(), grant)
	if err != nil {
		respond.Error(w, http.StatusBadGateway, sentence(err))
		return
	}
	respond.JSON(w, http.StatusOK, candidates)
}

// ---- Per-item settings ----

// hcbGrantSettingsJSON is how a grant item's card grants are set up on HCB,
// in a shop item's "hcb". Empty strings and null use HCB's defaults, except
// that the purpose defaults to the item's name (hcbPurpose) and the invite
// message and instructions to Crossroads' own (hcbDefaultInviteMessage,
// hcbDefaultInstructions). Locks are
// comma-separated: merchant IDs, category names (e.g.
// "grocery_stores_supermarkets") or keywords.
type hcbGrantSettingsJSON struct {
	Purpose                  *string `json:"purpose"`
	MerchantLock             *string `json:"merchant_lock"`
	CategoryLock             *string `json:"category_lock"`
	KeywordLock              *string `json:"keyword_lock"`
	InviteMessage            *string `json:"invite_message"`
	Instructions             *string `json:"instructions"`
	ExpiryDays               *int32  `json:"expiry_days"` // from when it's sent; at most 730
	OneTimeUse               bool    `json:"one_time_use"`
	PreAuthorizationRequired bool    `json:"pre_authorization_required"`
}

func toHCBGrantSettingsJSON(s db.HcbGrantSetting) *hcbGrantSettingsJSON {
	return &hcbGrantSettingsJSON{
		Purpose: s.Purpose, MerchantLock: s.MerchantLock, CategoryLock: s.CategoryLock, KeywordLock: s.KeywordLock,
		InviteMessage: s.InviteMessage, Instructions: s.Instructions, ExpiryDays: s.ExpiryDays,
		OneTimeUse: s.OneTimeUse, PreAuthorizationRequired: s.PreAuthorizationRequired,
	}
}

// params tidies the settings into what's saved for itemID, or says what's
// wrong with them.
func (s hcbGrantSettingsJSON) params(itemID int64) (db.UpsertHCBGrantSettingsParams, string) {
	tidy := func(p *string, max int, name string) (*string, string) {
		if p == nil {
			return nil, ""
		}
		v := strings.TrimSpace(*p)
		if len([]rune(v)) > max {
			return nil, fmt.Sprintf("hcb.%s can be at most %d characters.", name, max)
		}
		return nonEmpty(v), ""
	}
	// A lock is a list: tidy the spaces around each part.
	lock := func(p *string, name string) (*string, string) {
		v, problem := tidy(p, 2000, name)
		if v == nil || problem != "" {
			return v, problem
		}
		var parts []string
		for part := range strings.SplitSeq(*v, ",") {
			if part = strings.TrimSpace(part); part != "" {
				parts = append(parts, part)
			}
		}
		return nonEmpty(strings.Join(parts, ",")), ""
	}
	out := db.UpsertHCBGrantSettingsParams{
		ShopItemID: itemID, ExpiryDays: s.ExpiryDays,
		OneTimeUse: s.OneTimeUse, PreAuthorizationRequired: s.PreAuthorizationRequired,
	}
	var problems [6]string
	out.Purpose, problems[0] = tidy(s.Purpose, hcb.MaxPurpose, "purpose")
	out.MerchantLock, problems[1] = lock(s.MerchantLock, "merchant_lock")
	out.CategoryLock, problems[2] = lock(s.CategoryLock, "category_lock")
	out.KeywordLock, problems[3] = lock(s.KeywordLock, "keyword_lock")
	out.InviteMessage, problems[4] = tidy(s.InviteMessage, 2000, "invite_message")
	out.Instructions, problems[5] = tidy(s.Instructions, 5000, "instructions")
	for _, p := range problems {
		if p != "" {
			return out, p
		}
	}
	if s.ExpiryDays != nil && (*s.ExpiryDays < 1 || *s.ExpiryDays > 730) {
		return out, "hcb.expiry_days has to be between 1 and 730 (HCB allows two years), or null for HCB's default."
	}
	return out, ""
}
