package api

// Reviewer compensation: what each review is worth, a reviewer's own view of
// it (the review page's Compensation tab), dollar invoices, and paying (the
// admin page's Reviewer pay tab, for admins).
//
// A review is what GET /review/stats counts, except redos. It's worth:
//
//   - 4 tickets or 60 cents, or a crunch period's rate if it was made in one
//     (the highest, if two overlap);
//   - a soft reject, 1 ticket or 15 cents. Before Nov 25, 2026 at 10:30 AM
//     Eastern it was a full review;
//   - a final check (any other decision at the fraud check or HQ sign-off),
//     half a review, from review_settings' final_checks_half_from (migration
//     73); before that, a full one;
//   - a hard reject, a full review once HQ or an admin upholds it
//     (hardrejects.go). Until then it's held; not upheld, it's a soft reject.
//
// A reviewer's first 10 reviews are a trial: together they're worth 45
// tickets, paid when an admin passes it, after looking them over. Until then
// nothing else is paid either. Anyone with more than 10 reviews when this
// started passed (migration 47), and anyone some of whose first 10 were
// already paid the old way has no trial: those reviews are paid one by one.
//
// Reviewers are paid in tickets, or in dollars if they asked and an admin
// set them up as a contractor. Tickets go to them as a stamp adjustment, when
// an admin pays them, or automatically for days that are over if that's
// switched on. Dollars are invoiced: a contractor makes an invoice for
// everything they're owed, which fixes its reviews and amounts, and a
// admin marks it paid once the money's sent. What each review was paid
// is kept with it (review_payment_events), so nothing is paid twice and a
// change of rate only changes what's unpaid.

import (
	"cmp"
	"context"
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
	"github.com/scherepi/crossroads-backend/respond"
)

const (
	payInTickets = "tickets"
	payInUSD     = "usd"

	baseTicketsPerReview = 4
	baseCentsPerReview   = 60
	softTicketsPerReview = 1
	softCentsPerReview   = 15

	trialReviews = 10
	trialTickets = 45
)

// softRejectsPaidLessFrom is when soft rejects stopped being paid as full
// reviews.
var softRejectsPaidLessFrom = time.Date(2026, 11, 25, 10, 30, 0, 0, reviewZone)

// Where a review is with being paid.
const (
	reviewTrial    = "trial"    // one of the first 10: the trial pays for it
	reviewPaid     = "paid"     // paid
	reviewInvoiced = "invoiced" // on an open invoice
	reviewOwed     = "owed"     // can be paid now
	reviewHeld     = "held"     // waiting: for a hard reject's check, or the trial
)

// pricedReview is a review and what it's worth: unpaid, what it would be paid
// now; paid, what it was.
type pricedReview struct {
	db.ListReviewsForPayRow
	SoftReject bool   // a soft reject (or a hard one that wasn't upheld)
	SoftRate   bool   // paid as a soft reject
	HalfRate   bool   // paid as half a review: a final check that isn't a soft reject
	Tickets    int32  // worth in tickets
	Cents      int32  // worth in US cents
	State      string // reviewTrial, …
	HeldFor    string // reviewHeld: "check" or "trial"

	exactTickets, exactCents int64 // its worth with its multiplier, in hundredths
}

// reviewerAccount is everything about one reviewer's pay.
type reviewerAccount struct {
	ReviewerID int64
	Profile    db.ReviewerPayProfile // a zero one (tickets, no dollars, no trial passed) if they have none
	Reviews    []pricedReview        // oldest first
	// The trial: TrialApplies unless some of the first 10 were paid the old way.
	TrialApplies bool
	TrialPassed  bool
	TrialPaid    bool
	TrialEvents  []int64 // the first 10, while the trial applies
}

// Method is how they're paid: dollars only once they're set up for them.
func (acc *reviewerAccount) Method() string {
	if acc.Profile.Method == payInUSD && acc.Profile.UsdEnabled {
		return payInUSD
	}
	return payInTickets
}

// TrialOwed is whether the trial's 45 tickets are due.
func (acc *reviewerAccount) TrialOwed() bool {
	return acc.TrialApplies && acc.TrialPassed && !acc.TrialPaid && len(acc.TrialEvents) == trialReviews
}

// Owed is the reviews that can be paid now, on days before before
// (YYYY-MM-DD, Eastern) if it's set.
func (acc *reviewerAccount) Owed(before string) []pricedReview {
	var out []pricedReview
	for _, r := range acc.Reviews {
		if r.State == reviewOwed && (before == "" || r.Day < before) {
			out = append(out, r)
		}
	}
	return out
}

// worth is what reviews come to in currency.
func worth(reviews []pricedReview, currency string) (total int64) {
	for _, r := range reviews {
		total += int64(r.amount(currency))
	}
	return total
}

func (r pricedReview) amount(currency string) int32 {
	if currency == payInUSD {
		return r.Cents
	}
	return r.Tickets
}

// accounts works out everyone's pay, or one reviewer's (reviewer non-nil).
// To pay from it, the reviewer's row has to be locked first.
func accounts(ctx context.Context, q *db.Queries, reviewer *int64) (map[int64]*reviewerAccount, error) {
	rows, err := q.ListReviewsForPay(ctx, reviewer)
	if err != nil {
		return nil, err
	}
	crunches, err := q.ListCrunchPeriods(ctx)
	if err != nil {
		return nil, err
	}
	profiles := map[int64]db.ReviewerPayProfile{}
	if reviewer != nil {
		p, err := q.GetPayProfile(ctx, *reviewer)
		switch {
		case err == nil:
			profiles[p.UserID] = p
		case !errors.Is(err, pgx.ErrNoRows):
			return nil, err
		}
	} else {
		all, err := q.ListPayProfiles(ctx)
		if err != nil {
			return nil, err
		}
		for _, p := range all {
			profiles[p.UserID] = p
		}
	}
	out := map[int64]*reviewerAccount{}
	if reviewer != nil {
		out[*reviewer] = &reviewerAccount{ReviewerID: *reviewer}
	}
	for _, row := range rows {
		acc := out[row.ReviewerID]
		if acc == nil {
			acc = &reviewerAccount{ReviewerID: row.ReviewerID}
			out[row.ReviewerID] = acc
		}
		acc.Reviews = append(acc.Reviews, pricedReview{ListReviewsForPayRow: row})
	}
	for id, acc := range out {
		profile, ok := profiles[id]
		if !ok {
			profile = db.ReviewerPayProfile{UserID: id, Method: payInTickets}
		}
		acc.Profile = profile
		acc.price(crunches)
	}
	return out, nil
}

// price works out each review's worth and state.
func (acc *reviewerAccount) price(crunches []db.ReviewCrunchPeriod) {
	acc.TrialPassed = acc.Profile.TrialPassedAt != nil
	first := acc.Reviews[:min(trialReviews, len(acc.Reviews))]
	acc.TrialApplies = !slices.ContainsFunc(first, func(r pricedReview) bool { return r.PaidByPayment != nil && !r.PaidInTrial })
	for i := range acc.Reviews {
		r := &acc.Reviews[i]
		hard := r.Kind == db.ShipEventKindRejection && r.BlocksResubmit
		checking := hard && r.Checked && r.CheckVerdict == nil
		upheld := hard && (!r.Checked || deref(r.CheckVerdict) == verdictUpheld)
		r.SoftReject = r.Kind == db.ShipEventKindRejection && !upheld && !checking
		r.SoftRate = r.SoftReject && !r.CreatedAt.Before(softRejectsPaidLessFrom)
		// The rates it was made at (review_pay), or now's if it isn't priced.
		fullT, fullC, softT, softC := reviewRates(crunches, r.CreatedAt)
		if r.FullTickets != nil {
			fullT, fullC, softT, softC = *r.FullTickets, *r.FullCents, *r.SoftTickets, *r.SoftCents
		}
		r.Tickets, r.Cents = fullT, fullC
		if r.SoftReject {
			r.Tickets, r.Cents = softT, softC
		}
		// In hundredths, with its multiplier; rounded a day at a time below.
		r.exactTickets, r.exactCents = int64(r.Tickets)*int64(r.MultiplierPct), int64(r.Cents)*int64(r.MultiplierPct)
		if r.HalfRate = r.FinalCheck && !r.SoftReject; r.HalfRate {
			// Half a review: an odd hundredth is dropped.
			r.exactTickets, r.exactCents = r.exactTickets/2, r.exactCents/2
			r.Tickets, r.Cents = (r.Tickets+1)/2, (r.Cents+1)/2
		}
		trial := acc.TrialApplies && i < trialReviews
		if trial {
			acc.TrialEvents = append(acc.TrialEvents, r.ID)
			if r.PaidInTrial {
				acc.TrialPaid = true
			}
		}
		switch {
		case r.PaidByPayment != nil:
			r.State = reviewPaid
			r.Tickets, r.Cents = 0, 0 // what it was paid, not what it'd be now: nothing apart, for the trial's
			if r.PaidAmount != nil {
				if deref(r.PaidCurrency) == payInUSD {
					r.Cents = *r.PaidAmount
				} else {
					r.Tickets = *r.PaidAmount
				}
			}
		case trial:
			r.State = reviewTrial
		case r.InvoiceID != 0:
			r.State, r.Cents = reviewInvoiced, r.InvoiceCents
		case checking:
			r.State, r.HeldFor = reviewHeld, "check"
		case !acc.TrialPassed:
			r.State, r.HeldFor = reviewHeld, "trial"
		default:
			r.State = reviewOwed
		}
	}
	acc.roundDays()
}

// roundDays turns the exact worth (in hundredths, from multipliers) of the
// reviews still to be paid into whole tickets and cents: each day's total is
// rounded once, half up, and shared out over its reviews, the ones with the
// biggest fractions getting the extra. 3 reviews at 4.4 tickets make 13,
// not 12. Paid and invoiced reviews keep what they were paid, and the trial's
// aren't paid one by one.
func (acc *reviewerAccount) roundDays() {
	for start := 0; start < len(acc.Reviews); {
		end := start
		var day []*pricedReview
		for ; end < len(acc.Reviews) && acc.Reviews[end].Day == acc.Reviews[start].Day; end++ {
			if r := &acc.Reviews[end]; r.State == reviewOwed || r.State == reviewHeld {
				day = append(day, r)
			}
		}
		apportion(day, func(r *pricedReview) (*int32, int64) { return &r.Tickets, r.exactTickets })
		apportion(day, func(r *pricedReview) (*int32, int64) { return &r.Cents, r.exactCents })
		start = end
	}
}

// apportion sets each review's amount (field gives where it goes and the
// exact hundredths) so they add up to the rounded total.
func apportion(reviews []*pricedReview, field func(*pricedReview) (*int32, int64)) {
	var total int64
	for _, r := range reviews {
		_, exact := field(r)
		total += exact
	}
	left := (total+50)/100 - func() (n int64) {
		for _, r := range reviews {
			_, exact := field(r)
			n += exact / 100
		}
		return n
	}()
	order := make([]int, len(reviews))
	for i := range order {
		order[i] = i
	}
	// Biggest fraction first; the earlier review on a tie.
	slices.SortStableFunc(order, func(x, y int) int {
		_, ex := field(reviews[x])
		_, ey := field(reviews[y])
		return cmp.Compare(ey%100, ex%100)
	})
	for _, i := range order {
		out, exact := field(reviews[i])
		*out = int32(exact / 100)
		if left > 0 && exact%100 > 0 {
			*out++
			left--
		}
	}
}

// crunchRate is what a full review made at t is worth.
func crunchRate(crunches []db.ReviewCrunchPeriod, t time.Time) (tickets, cents int32) {
	tickets, cents = baseTicketsPerReview, baseCentsPerReview
	for _, c := range crunches {
		if !t.Before(c.StartsAt) && t.Before(c.EndsAt) {
			tickets, cents = max(tickets, c.TicketsPerReview), max(cents, c.CentsPerReview)
		}
	}
	return tickets, cents
}

// ---- What a reviewer sees ----

type payDayJSON struct {
	Day         string `json:"day"` // YYYY-MM-DD, Eastern
	Reviews     int    `json:"reviews"`
	SoftRejects int    `json:"soft_rejects"`
	FinalChecks int    `json:"final_checks"` // paid as half a review
	Paid        int    `json:"paid"`
	Invoiced    int    `json:"invoiced"`
	Owed        int    `json:"owed"`
	Held        int    `json:"held"`
	Trial       int    `json:"trial"`
	Lead        int    `json:"lead"`    // reviews that earned the lead multiplier
	Tickets     int64  `json:"tickets"` // what the day's reviews are worth, in their method
	Cents       int64  `json:"cents"`
}

// payDays groups a reviewer's reviews by day, oldest first. Amounts are
// what the reviews came to, in what they were paid in, or come to, in how
// the reviewer's paid (dollars once on an invoice).
func payDays(acc *reviewerAccount) []payDayJSON {
	days := []payDayJSON{}
	for _, r := range acc.Reviews {
		if len(days) == 0 || days[len(days)-1].Day != r.Day {
			days = append(days, payDayJSON{Day: r.Day})
		}
		d := &days[len(days)-1]
		d.Reviews++
		if r.SoftReject {
			d.SoftRejects++
		}
		if r.HalfRate {
			d.FinalChecks++
		}
		if r.Lead {
			d.Lead++
		}
		switch r.State {
		case reviewPaid:
			d.Paid++
		case reviewInvoiced:
			d.Invoiced++
		case reviewOwed:
			d.Owed++
		case reviewHeld:
			d.Held++
		case reviewTrial:
			d.Trial++
		}
		switch {
		case r.State == reviewTrial: // the trial's 45 tickets aren't any one day's
		case r.State == reviewPaid: // in whatever it was paid in
			d.Tickets += int64(r.Tickets)
			d.Cents += int64(r.Cents)
		case r.State == reviewInvoiced || acc.Method() == payInUSD:
			d.Cents += int64(r.Cents)
		default:
			d.Tickets += int64(r.Tickets)
		}
	}
	return days
}

type crunchJSON struct {
	ID               int64     `json:"id"`
	Name             string    `json:"name"`
	StartsAt         time.Time `json:"starts_at"`
	EndsAt           time.Time `json:"ends_at"`
	TicketsPerReview int32     `json:"tickets_per_review"`
	CentsPerReview   int32     `json:"cents_per_review"`
}

func toCrunchJSON(c db.ReviewCrunchPeriod) crunchJSON {
	return crunchJSON{ID: c.ID, Name: c.Name, StartsAt: c.StartsAt, EndsAt: c.EndsAt, TicketsPerReview: c.TicketsPerReview, CentsPerReview: c.CentsPerReview}
}

type ratesJSON struct {
	Tickets     int          `json:"tickets"`
	Cents       int          `json:"cents"`
	SoftTickets int          `json:"soft_tickets"`
	SoftCents   int          `json:"soft_cents"`
	LeadPct     int          `json:"lead_pct"` // what a review in the week's lead pays, in percent
	Crunches    []crunchJSON `json:"crunches"` // the latest first
}

type trialJSON struct {
	Done    int  `json:"done"`
	Needed  int  `json:"needed"`
	Tickets int  `json:"tickets"`
	Applies bool `json:"applies"`
	Passed  bool `json:"passed"`
	Paid    bool `json:"paid"`
	Owed    bool `json:"owed"`
}

func trialOf(acc *reviewerAccount) trialJSON {
	return trialJSON{Done: min(len(acc.Reviews), trialReviews), Needed: trialReviews, Tickets: trialTickets, Applies: acc.TrialApplies,
		Passed: acc.TrialPassed, Paid: acc.TrialPaid, Owed: acc.TrialOwed()}
}

type invoiceJSON struct {
	ID           int64      `json:"id"`
	Number       string     `json:"number"`
	ReviewerID   int64      `json:"reviewer_id"`
	ReviewerName string     `json:"reviewer_name"`
	Cents        int32      `json:"cents"`
	Reviews      int32      `json:"reviews"`
	FirstDay     string     `json:"first_day"`
	LastDay      string     `json:"last_day"`
	CreatedAt    time.Time  `json:"created_at"`
	Status       string     `json:"status"` // open, paid, canceled
	CanceledAt   *time.Time `json:"canceled_at"`
}

func toInvoiceJSON(i db.ReviewInvoice, name string) invoiceJSON {
	status := "open"
	switch {
	case i.PaymentID != nil:
		status = "paid"
	case i.CanceledAt != nil:
		status = "canceled"
	}
	return invoiceJSON{ID: i.ID, Number: invoiceNumber(i.ID), ReviewerID: i.ReviewerID, ReviewerName: name, Cents: i.Cents, Reviews: i.Reviews,
		FirstDay: i.FirstDay.Format(time.DateOnly), LastDay: i.LastDay.Format(time.DateOnly), CreatedAt: i.CreatedAt, Status: status,
		CanceledAt: i.CanceledAt}
}

func invoiceNumber(id int64) string { return fmt.Sprintf("CR-%04d", id) }

func (a *API) payRates(ctx context.Context) (ratesJSON, error) {
	crunches, err := a.Queries.ListCrunchPeriods(ctx)
	if err != nil {
		return ratesJSON{}, err
	}
	out := ratesJSON{Tickets: baseTicketsPerReview, Cents: baseCentsPerReview, SoftTickets: softTicketsPerReview, SoftCents: softCentsPerReview,
		LeadPct: leadMultiplierPct, Crunches: []crunchJSON{}}
	for _, c := range crunches {
		out.Crunches = append(out.Crunches, toCrunchJSON(c))
	}
	return out, nil
}

// compensation is GET /review/compensation: the viewer's own pay. Until
// they've done their 10 trial reviews (state "locked") it's only how far
// along they are; until an admin passes the trial ("trial_check") nothing's
// paid; then ("open") everything.
func (a *API) compensation(w http.ResponseWriter, r *http.Request) {
	a.writeCompensation(w, r, auth.User(r.Context()))
}

// adminReviewerCompensation is GET
// /admin/reviewer-pay/reviewers/{userID}/compensation: exactly what
// that reviewer's Compensation tab shows them, for an admin to see it
// from their side. Read only.
func (a *API) adminReviewerCompensation(w http.ResponseWriter, r *http.Request) {
	id, ok := idParam(w, r, "userID")
	if !ok {
		return
	}
	user, err := a.Queries.GetUser(r.Context(), id)
	if errors.Is(err, pgx.ErrNoRows) {
		respond.Error(w, http.StatusNotFound, "That person doesn't exist.")
		return
	}
	if err != nil {
		respond.ServerError(w, r, err)
		return
	}
	a.writeCompensation(w, r, &user)
}

// writeCompensation answers with viewer's pay, as their Compensation tab
// shows it.
func (a *API) writeCompensation(w http.ResponseWriter, r *http.Request, viewer *db.User) {
	accs, err := accounts(r.Context(), a.Queries, &viewer.ID)
	if err != nil {
		respond.ServerError(w, r, err)
		return
	}
	acc := accs[viewer.ID]
	rates, err := a.payRates(r.Context())
	if err != nil {
		respond.ServerError(w, r, err)
		return
	}
	paid, err := a.Queries.PaidToReviewer(r.Context(), viewer.ID)
	if err != nil {
		respond.ServerError(w, r, err)
		return
	}
	settings, err := a.Queries.GetReviewSettings(r.Context())
	if err != nil {
		respond.ServerError(w, r, err)
		return
	}
	invoices := []invoiceJSON{}
	rows, err := a.Queries.ListReviewInvoices(r.Context(), &viewer.ID)
	if err != nil {
		respond.ServerError(w, r, err)
		return
	}
	for _, row := range rows {
		invoices = append(invoices, toInvoiceJSON(row.ReviewInvoice, row.ReviewerName))
	}

	state := "open"
	switch {
	case acc.TrialPassed:
	case len(acc.Reviews) < trialReviews:
		state = "locked"
	default:
		state = "trial_check"
	}
	type owedJSON struct {
		Reviews int   `json:"reviews"`
		Tickets int64 `json:"tickets"`
		Cents   int64 `json:"cents"`
	}
	out := struct {
		Name          string        `json:"name"` // whose pay it is
		State         string        `json:"state"`
		Trial         trialJSON     `json:"trial"`
		Method        string        `json:"method"`      // how they'll be paid
		Asked         string        `json:"asked"`       // what they asked for
		USDEnabled    bool          `json:"usd_enabled"` // set up as a contractor
		Rates         ratesJSON     `json:"rates"`
		Days          []payDayJSON  `json:"days"`
		Owed          owedJSON      `json:"owed"`
		HeldForCheck  int           `json:"held_for_check"`
		HeldForTrial  int           `json:"held_for_trial"`
		InvoicedCents int64         `json:"invoiced_cents"`
		PaidTickets   int64         `json:"paid_tickets"`
		PaidCents     int64         `json:"paid_cents"`
		Invoices      []invoiceJSON `json:"invoices"`
		// Tickets are paid automatically after each day ends, so say when.
		AutoPayTickets bool `json:"auto_pay_tickets"`
	}{Name: viewer.Name, AutoPayTickets: settings.AutoPayReviewTickets, State: state, Trial: trialOf(acc), Method: acc.Method(), Asked: acc.Profile.Method, USDEnabled: acc.Profile.UsdEnabled,
		Rates: rates, Days: []payDayJSON{}, PaidTickets: paid.Tickets, PaidCents: paid.Cents, Invoices: invoices}
	if state != "locked" {
		out.Days = payDays(acc)
	}
	owed := acc.Owed("")
	out.Owed = owedJSON{Reviews: len(owed), Tickets: worth(owed, payInTickets), Cents: worth(owed, payInUSD)}
	for _, rv := range acc.Reviews {
		switch {
		case rv.State == reviewHeld && rv.HeldFor == "check":
			out.HeldForCheck++
		case rv.State == reviewHeld:
			out.HeldForTrial++
		case rv.State == reviewInvoiced:
			out.InvoicedCents += int64(rv.Cents)
		}
	}
	respond.JSON(w, http.StatusOK, out)
}

// railyard is where reviewers ask to be set up as contractors.
const railyard = "#crossroads-railyard"

// setPayMethod is PUT /review/compensation/method {"method": "tickets" | "usd"}.
// Dollars only for contractors, which an admin sets up.
func (a *API) setPayMethod(w http.ResponseWriter, r *http.Request) {
	viewer := auth.User(r.Context())
	var body struct {
		Method string `json:"method"`
	}
	if !decode(w, r, &body) {
		return
	}
	if body.Method != payInTickets && body.Method != payInUSD {
		respond.Error(w, http.StatusUnprocessableEntity, `method has to be "tickets" or "usd".`)
		return
	}
	if body.Method == payInUSD {
		profile, err := a.Queries.GetPayProfile(r.Context(), viewer.ID)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			respond.ServerError(w, r, err)
			return
		}
		if !profile.UsdEnabled {
			respond.Error(w, http.StatusForbidden, "To be paid in dollars, you need to be set up as a contractor first. Ask in "+railyard+".")
			return
		}
	}
	profile, err := a.Queries.SetPayMethod(r.Context(), db.SetPayMethodParams{UserID: viewer.ID, Method: body.Method})
	if err != nil {
		respond.ServerError(w, r, err)
		return
	}
	respond.JSON(w, http.StatusOK, struct {
		Method string `json:"method"`
	}{profile.Method})
}

// createInvoice is POST /review/compensation/invoices: a contractor invoices
// for everything they're owed. Its reviews and amounts are fixed from now on.
func (a *API) createInvoice(w http.ResponseWriter, r *http.Request) {
	viewer := auth.User(r.Context())
	tx, err := a.Pool.Begin(r.Context())
	if err != nil {
		respond.ServerError(w, r, err)
		return
	}
	defer tx.Rollback(r.Context())
	q := a.Queries.WithTx(tx)
	if _, err := q.LockUser(r.Context(), viewer.ID); err != nil {
		respond.ServerError(w, r, err)
		return
	}
	accs, err := accounts(r.Context(), q, &viewer.ID)
	if err != nil {
		respond.ServerError(w, r, err)
		return
	}
	acc := accs[viewer.ID]
	owed := acc.Owed("")
	switch {
	case !acc.TrialPassed:
		respond.Error(w, http.StatusForbidden, "You can invoice once an admin has looked over your trial reviews.")
		return
	case acc.Method() != payInUSD:
		respond.Error(w, http.StatusForbidden, "Invoices are for reviewers paid in dollars. Switch to dollars first; you need to be set up as a contractor (ask in "+railyard+").")
		return
	case len(owed) == 0 || worth(owed, payInUSD) == 0:
		respond.Error(w, http.StatusConflict, "There's nothing to invoice for: every review you've made is paid, on an invoice, or waiting.")
		return
	case worth(owed, payInUSD) > math.MaxInt32:
		respond.Error(w, http.StatusUnprocessableEntity, "That's too much for one invoice.")
		return
	}
	ids, cents, soft := make([]int64, len(owed)), make([]int32, len(owed)), make([]bool, len(owed))
	for i, rv := range owed {
		ids[i], cents[i], soft[i] = rv.ID, rv.Cents, rv.SoftRate
	}
	first, _ := time.Parse(time.DateOnly, owed[0].Day)
	last, _ := time.Parse(time.DateOnly, owed[len(owed)-1].Day)
	invoice, err := q.CreateReviewInvoice(r.Context(), db.CreateReviewInvoiceParams{ReviewerID: viewer.ID, Cents: int32(worth(owed, payInUSD)),
		Reviews: int32(len(owed)), FirstDay: first, LastDay: last})
	if err != nil {
		respond.ServerError(w, r, err)
		return
	}
	if _, err := q.AddReviewInvoiceEvents(r.Context(), db.AddReviewInvoiceEventsParams{InvoiceID: invoice.ID, EventIds: ids, Cents: cents, Soft: soft}); err != nil {
		respond.ServerError(w, r, err)
		return
	}
	if err := tx.Commit(r.Context()); err != nil {
		respond.ServerError(w, r, err)
		return
	}
	respond.JSON(w, http.StatusCreated, toInvoiceJSON(invoice, viewer.Name))
}

// invoiceFor loads an invoice the viewer may see: their own, or any for an
// admin.
func (a *API) invoiceFor(w http.ResponseWriter, r *http.Request) (db.GetReviewInvoiceRow, bool) {
	viewer := auth.User(r.Context())
	id, ok := idParam(w, r, "invoiceID")
	if !ok {
		return db.GetReviewInvoiceRow{}, false
	}
	row, err := a.Queries.GetReviewInvoice(r.Context(), id)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && row.ReviewInvoice.ReviewerID != viewer.ID && !canPayInUSD(viewer)) {
		respond.Error(w, http.StatusNotFound, "That invoice doesn't exist.")
		return row, false
	}
	if err != nil {
		respond.ServerError(w, r, err)
		return row, false
	}
	return row, true
}

// getInvoice is GET /review/compensation/invoices/{invoiceID}: an invoice and
// its lines, one per day and rate.
func (a *API) getInvoice(w http.ResponseWriter, r *http.Request) {
	row, ok := a.invoiceFor(w, r)
	if !ok {
		return
	}
	lines, err := a.Queries.ListReviewInvoiceLines(r.Context(), row.ReviewInvoice.ID)
	if err != nil {
		respond.ServerError(w, r, err)
		return
	}
	type lineJSON struct {
		Day        string `json:"day"`
		SoftReject bool   `json:"soft_reject"`
		FinalCheck bool   `json:"final_check"` // paid as half a review
		Reviews    int64  `json:"reviews"`
		Cents      int32  `json:"cents"`  // each
		Amount     int64  `json:"amount"` // cents
		Crunch     bool   `json:"crunch"` // reviews at a crunch period's rate
		Lead       bool   `json:"lead"`   // reviews in the week's lead, at 1.1x
	}
	out := struct {
		invoiceJSON
		ReviewerEmail   string     `json:"reviewer_email"`
		ReviewerSlackID *string    `json:"reviewer_slack_id"`
		PaidAt          *time.Time `json:"paid_at"`
		Lines           []lineJSON `json:"lines"`
	}{invoiceJSON: toInvoiceJSON(row.ReviewInvoice, row.ReviewerName), ReviewerEmail: row.ReviewerEmail, ReviewerSlackID: row.ReviewerSlackID,
		Lines: []lineJSON{}}
	for _, l := range lines {
		out.Lines = append(out.Lines, lineJSON{Day: l.Day, SoftReject: l.SoftReject, FinalCheck: l.FinalCheck, Reviews: l.Reviews, Cents: l.Cents, Amount: l.Reviews * int64(l.Cents),
			Crunch: !l.SoftReject && l.Crunch, Lead: l.Lead})
	}
	if id := row.ReviewInvoice.PaymentID; id != nil {
		payments, err := a.Queries.ListReviewPayments(r.Context(), []string{payInUSD})
		if err != nil {
			respond.ServerError(w, r, err)
			return
		}
		for _, p := range payments {
			if p.ReviewPayment.ID == *id {
				out.PaidAt = &p.ReviewPayment.CreatedAt
			}
		}
	}
	respond.JSON(w, http.StatusOK, out)
}

// cancelInvoice is POST /review/compensation/invoices/{invoiceID}/cancel: an
// open invoice, by whoever made it or an admin. Its reviews can go on
// another.
func (a *API) cancelInvoice(w http.ResponseWriter, r *http.Request) {
	viewer := auth.User(r.Context())
	row, ok := a.invoiceFor(w, r)
	if !ok {
		return
	}
	invoice, err := a.Queries.CancelReviewInvoice(r.Context(), db.CancelReviewInvoiceParams{ID: row.ReviewInvoice.ID, CanceledBy: &viewer.ID})
	if errors.Is(err, pgx.ErrNoRows) {
		respond.Error(w, http.StatusConflict, "It isn't open: it's been paid or canceled already.")
		return
	}
	if err != nil {
		respond.ServerError(w, r, err)
		return
	}
	respond.JSON(w, http.StatusOK, toInvoiceJSON(invoice, row.ReviewerName))
}

// ---- Paying (admins) ----

// canPayInUSD is whether someone can see and record dollar payments.
func canPayInUSD(u *db.User) bool { return u.Role.IsAdmin() }

type trialReviewJSON struct {
	SubmissionID int64     `json:"submission_id"`
	ProjectName  string    `json:"project_name"`
	Decision     string    `json:"decision"`
	CreatedAt    time.Time `json:"created_at"`
}

type payReviewerJSON struct {
	ID            int64             `json:"id"`
	Name          string            `json:"name"`
	SlackID       *string           `json:"slack_id"`
	Method        string            `json:"method"`
	Asked         string            `json:"asked"`
	USDEnabled    bool              `json:"usd_enabled"`
	Reviews       int               `json:"reviews"`
	Trial         trialJSON         `json:"trial"`
	TrialReviews  []trialReviewJSON `json:"trial_reviews"` // while it waits for an admin to pass it
	OwedReviews   int               `json:"owed_reviews"`
	OwedTickets   int64             `json:"owed_tickets"` // what paying in tickets now comes to, the trial included
	OwedCents     int64             `json:"owed_cents"`   // what's owed in dollars, not yet invoiced
	HeldForCheck  int               `json:"held_for_check"`
	HeldForTrial  int               `json:"held_for_trial"`
	InvoicedCents int64             `json:"invoiced_cents"`
	PaidTickets   int64             `json:"paid_tickets"`
	PaidCents     int64             `json:"paid_cents"`
}

type reviewPaymentJSON struct {
	ID           int64     `json:"id"`
	ReviewerID   int64     `json:"reviewer_id"`
	ReviewerName string    `json:"reviewer_name"`
	PaidByName   string    `json:"paid_by_name"` // for automatic payouts, whoever switched them on
	Currency     string    `json:"currency"`     // tickets or usd
	Reviews      int32     `json:"reviews"`
	Amount       int32     `json:"amount"` // tickets, or US cents
	Trial        bool      `json:"trial"`
	Note         string    `json:"note"`
	CreatedAt    time.Time `json:"created_at"`
}

// ticketsDue is what paying acc in tickets now comes to: the trial, and
// their reviews if they're paid in tickets.
func ticketsDue(acc *reviewerAccount, before string) (trial bool, reviews []pricedReview, total int64) {
	if acc.TrialOwed() {
		trial, total = true, trialTickets
	}
	if acc.Method() == payInTickets {
		reviews = acc.Owed(before)
		total += worth(reviews, payInTickets)
	}
	return trial, reviews, total
}

// adminReviewerPay is GET /admin/reviewer-pay: every reviewer and what
// they're owed, the open and recent invoices, the crunch periods, the latest
// payments, and whether tickets are paid automatically.
func (a *API) adminReviewerPay(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	people, err := a.Queries.ListReviewersForPay(ctx)
	if err != nil {
		respond.ServerError(w, r, err)
		return
	}
	accs, err := accounts(ctx, a.Queries, nil)
	if err != nil {
		respond.ServerError(w, r, err)
		return
	}
	reviewers := []payReviewerJSON{}
	for _, p := range people {
		acc := accs[p.ID]
		if acc == nil {
			continue
		}
		_, _, tickets := ticketsDue(acc, "")
		out := payReviewerJSON{ID: p.ID, Name: p.Name, SlackID: p.SlackID, Method: acc.Method(), Asked: acc.Profile.Method,
			USDEnabled: acc.Profile.UsdEnabled, Reviews: len(acc.Reviews), Trial: trialOf(acc), TrialReviews: []trialReviewJSON{},
			OwedTickets: tickets, PaidTickets: p.PaidTickets, PaidCents: p.PaidCents}
		owed := acc.Owed("")
		out.OwedReviews = len(owed)
		if acc.Method() == payInUSD {
			out.OwedCents = worth(owed, payInUSD)
		}
		for _, rv := range acc.Reviews {
			switch {
			case rv.State == reviewHeld && rv.HeldFor == "check":
				out.HeldForCheck++
			case rv.State == reviewHeld:
				out.HeldForTrial++
			case rv.State == reviewInvoiced:
				out.InvoicedCents += int64(rv.Cents)
			}
		}
		if !acc.TrialPassed && len(acc.Reviews) >= trialReviews {
			trial, err := a.Queries.ListTrialReviews(ctx, &p.ID)
			if err != nil {
				respond.ServerError(w, r, err)
				return
			}
			for _, t := range trial {
				out.TrialReviews = append(out.TrialReviews, trialReviewJSON{SubmissionID: t.SubmissionID, ProjectName: t.ProjectName,
					Decision: decisionName(t.Kind, t.BlocksResubmit), CreatedAt: t.CreatedAt})
			}
		}
		reviewers = append(reviewers, out)
	}

	invoices := []invoiceJSON{}
	rows, err := a.Queries.ListReviewInvoices(ctx, nil)
	if err != nil {
		respond.ServerError(w, r, err)
		return
	}
	for _, row := range rows {
		invoices = append(invoices, toInvoiceJSON(row.ReviewInvoice, row.ReviewerName))
	}
	rates, err := a.payRates(ctx)
	if err != nil {
		respond.ServerError(w, r, err)
		return
	}
	paymentRows, err := a.Queries.ListReviewPayments(ctx, []string{payInTickets, payInUSD})
	if err != nil {
		respond.ServerError(w, r, err)
		return
	}
	payments := []reviewPaymentJSON{}
	for _, row := range paymentRows {
		p := row.ReviewPayment
		payments = append(payments, reviewPaymentJSON{ID: p.ID, ReviewerID: p.ReviewerID, ReviewerName: row.ReviewerName,
			PaidByName: row.PaidByName, Currency: p.Currency, Reviews: p.Reviews, Amount: p.Amount, Trial: p.Trial, Note: p.Note,
			CreatedAt: p.CreatedAt})
	}
	settings, err := a.Queries.GetReviewSettings(ctx)
	if err != nil {
		respond.ServerError(w, r, err)
		return
	}
	respond.JSON(w, http.StatusOK, struct {
		Reviewers      []payReviewerJSON   `json:"reviewers"`
		Invoices       []invoiceJSON       `json:"invoices"`
		Rates          ratesJSON           `json:"rates"`
		Payments       []reviewPaymentJSON `json:"payments"`
		AutoPayTickets bool                `json:"auto_pay_tickets"`
	}{reviewers, invoices, rates, payments, settings.AutoPayReviewTickets})
}

func decisionName(kind db.ShipEventKind, hard bool) string {
	if kind == db.ShipEventKindRejection && hard {
		return "Hard reject"
	}
	return decisionLabel(kind)
}

// adminUpdateReviewerPay is PATCH /admin/reviewer-pay/reviewers/{userID}
// {"usd_enabled": true}: setting someone up as a contractor, who can be paid
// in dollars, or not. Turning it off moves them back to tickets.
func (a *API) adminUpdateReviewerPay(w http.ResponseWriter, r *http.Request) {
	viewer := auth.User(r.Context())
	id, ok := idParam(w, r, "userID")
	if !ok {
		return
	}
	var body struct {
		USDEnabled *bool `json:"usd_enabled"`
	}
	if !decode(w, r, &body) {
		return
	}
	switch {
	case body.USDEnabled == nil:
		respond.Error(w, http.StatusUnprocessableEntity, "Say whether they can be paid in dollars: usd_enabled.")
		return
	case id == viewer.ID:
		respond.Error(w, http.StatusForbidden, "You can't change how you're paid. Ask another admin.")
		return
	}
	if _, err := a.Queries.GetUser(r.Context(), id); errors.Is(err, pgx.ErrNoRows) {
		respond.Error(w, http.StatusNotFound, "That person doesn't exist.")
		return
	} else if err != nil {
		respond.ServerError(w, r, err)
		return
	}
	profile, err := a.Queries.SetUSDEnabled(r.Context(), db.SetUSDEnabledParams{UserID: id, UsdEnabled: *body.USDEnabled})
	if err != nil {
		respond.ServerError(w, r, err)
		return
	}
	if !profile.UsdEnabled && profile.Method == payInUSD {
		if profile, err = a.Queries.SetPayMethod(r.Context(), db.SetPayMethodParams{UserID: id, Method: payInTickets}); err != nil {
			respond.ServerError(w, r, err)
			return
		}
	}
	respond.JSON(w, http.StatusOK, struct {
		USDEnabled bool   `json:"usd_enabled"`
		Method     string `json:"method"`
	}{profile.UsdEnabled, profile.Method})
}

// adminPassTrial is POST /admin/reviewer-pay/reviewers/{userID}/trial:
// an admin looked over their first 10 reviews and they're fine. Pays the
// trial's 45 tickets, and from then on the rest of their reviews can be paid.
func (a *API) adminPassTrial(w http.ResponseWriter, r *http.Request) {
	viewer := auth.User(r.Context())
	id, ok := idParam(w, r, "userID")
	if !ok {
		return
	}
	if id == viewer.ID {
		respond.Error(w, http.StatusForbidden, "You can't pass your own trial. Ask another admin.")
		return
	}
	tx, err := a.Pool.Begin(r.Context())
	if err != nil {
		respond.ServerError(w, r, err)
		return
	}
	defer tx.Rollback(r.Context())
	q := a.Queries.WithTx(tx)
	reviewer, err := q.LockUser(r.Context(), id)
	if errors.Is(err, pgx.ErrNoRows) {
		respond.Error(w, http.StatusNotFound, "That person doesn't exist.")
		return
	}
	if err != nil {
		respond.ServerError(w, r, err)
		return
	}
	accs, err := accounts(r.Context(), q, &id)
	if err != nil {
		respond.ServerError(w, r, err)
		return
	}
	acc := accs[id]
	switch {
	case acc.TrialPassed:
		respond.Error(w, http.StatusConflict, "They've already passed.")
		return
	case len(acc.Reviews) < trialReviews:
		respond.Error(w, http.StatusConflict, fmt.Sprintf("They've only done %d of their %d trial reviews.", len(acc.Reviews), trialReviews))
		return
	}
	if _, err := q.PassTrial(r.Context(), db.PassTrialParams{UserID: id, TrialPassedBy: &viewer.ID}); err != nil {
		respond.ServerError(w, r, err)
		return
	}
	paid := int64(0)
	if acc.TrialApplies && !acc.TrialPaid {
		if err := payTrial(r.Context(), q, &reviewer, &viewer.ID, acc.TrialEvents); err != nil {
			respond.ServerError(w, r, err)
			return
		}
		paid = trialTickets
	}
	if err := tx.Commit(r.Context()); err != nil {
		respond.ServerError(w, r, err)
		return
	}
	respond.JSON(w, http.StatusOK, struct {
		PaidTickets int64 `json:"paid_tickets"`
	}{paid})
}

// ticketPayment is one reviewer in POST /admin/reviewer-pay/tickets:
// tickets is what the admin saw they're owed.
type ticketPayment struct {
	ReviewerID int64 `json:"reviewer_id"`
	Tickets    int64 `json:"tickets"`
}

// adminPayTickets is POST /admin/reviewer-pay/tickets
//
//	{"payments": [{"reviewer_id": 3, "tickets": 52}]}
//
// pays each reviewer everything they're owed in tickets: the trial's 45 if
// it's due, and their reviews if they're paid in tickets. tickets is what the
// admin saw; if it isn't what's owed now, nothing is paid (409). All or
// nothing. Nobody can pay themselves.
func (a *API) adminPayTickets(w http.ResponseWriter, r *http.Request) {
	admin := auth.User(r.Context())
	var body struct {
		Payments []ticketPayment `json:"payments"`
	}
	if !decode(w, r, &body) {
		return
	}
	switch {
	case len(body.Payments) == 0:
		respond.Error(w, http.StatusUnprocessableEntity, "Pick someone to pay.")
		return
	case len(body.Payments) > 500:
		respond.Error(w, http.StatusUnprocessableEntity, "That's too many reviewers at once.")
		return
	}
	seen := map[int64]bool{}
	for _, p := range body.Payments {
		switch {
		case p.ReviewerID == admin.ID:
			respond.Error(w, http.StatusForbidden, "You can't pay yourself. Ask another admin.")
			return
		case seen[p.ReviewerID]:
			respond.Error(w, http.StatusUnprocessableEntity, "Each reviewer can only be in a payment once.")
			return
		case p.Tickets < 1:
			respond.Error(w, http.StatusUnprocessableEntity, "Each payment has to be at least 1 ticket.")
			return
		}
		seen[p.ReviewerID] = true
	}
	// One reviewer at a time, in the same order every time, so two payments
	// at once can't deadlock.
	slices.SortFunc(body.Payments, func(x, y ticketPayment) int { return cmp.Compare(x.ReviewerID, y.ReviewerID) })
	tx, err := a.Pool.Begin(r.Context())
	if err != nil {
		respond.ServerError(w, r, err)
		return
	}
	defer tx.Rollback(r.Context())
	q := a.Queries.WithTx(tx)
	total := int64(0)
	for _, p := range body.Payments {
		reviewer, err := q.LockUser(r.Context(), p.ReviewerID)
		if errors.Is(err, pgx.ErrNoRows) {
			respond.Error(w, http.StatusNotFound, "One of those reviewers doesn't exist.")
			return
		}
		if err != nil {
			respond.ServerError(w, r, err)
			return
		}
		paid, err := payTicketsOwed(r.Context(), q, &reviewer, &admin.ID, "", &p.Tickets)
		if err != nil {
			respondProblem(w, r, err)
			return
		}
		total += paid
	}
	if err := tx.Commit(r.Context()); err != nil {
		respond.ServerError(w, r, err)
		return
	}
	respond.JSON(w, http.StatusCreated, struct {
		PaidTickets int64 `json:"paid_tickets"`
	}{total})
}

// payTicketsOwed pays reviewer (whose row is locked) everything they're owed
// in tickets for reviews on days before before (all of them if it's ""),
// as by. If expect is set and isn't what's owed, it
// pays nothing and says so. Returns how many tickets it paid.
func payTicketsOwed(ctx context.Context, q *db.Queries, reviewer *db.User, by *int64, before string, expect *int64) (int64, error) {
	accs, err := accounts(ctx, q, &reviewer.ID)
	if err != nil {
		return 0, err
	}
	acc := accs[reviewer.ID]
	trial, reviews, total := ticketsDue(acc, before)
	if expect != nil && *expect != total {
		return 0, problem(http.StatusConflict, "%s is owed %d tickets now, not %d. Reload and check again.", reviewer.Name, total, *expect)
	}
	if trial {
		if err := payTrial(ctx, q, reviewer, by, acc.TrialEvents); err != nil {
			return 0, err
		}
	}
	if len(reviews) > 0 {
		amount := worth(reviews, payInTickets)
		if amount > math.MaxInt32 {
			return 0, problem(http.StatusUnprocessableEntity, "That's too much for one payment.")
		}
		ids, amounts := make([]int64, len(reviews)), make([]int32, len(reviews))
		for i, rv := range reviews {
			ids[i], amounts[i] = rv.ID, rv.Tickets
		}
		note := reviewPayNote(len(reviews), reviews[0].Day, reviews[len(reviews)-1].Day)
		if _, err := recordPayment(ctx, q, reviewer.ID, by, payInTickets, int32(amount), ids, amounts, note, false); err != nil {
			return 0, err
		}
	}
	return total, nil
}

// payTrial pays the trial's 45 tickets for its 10 reviews.
func payTrial(ctx context.Context, q *db.Queries, reviewer *db.User, by *int64, events []int64) error {
	_, err := recordPayment(ctx, q, reviewer.ID, by, payInTickets, trialTickets, events, nil,
		fmt.Sprintf("Reviewer pay: your %d trial reviews.", trialReviews), true)
	return err
}

// recordPayment pays for reviews: in tickets, onto the reviewer's balance; in
// dollars, only noting it (the money's sent some other way). amounts is what
// each review was paid, or nil (the trial).
func recordPayment(ctx context.Context, q *db.Queries, reviewerID int64, by *int64, currency string, amount int32,
	ids []int64, amounts []int32, note string, trial bool) (db.ReviewPayment, error) {
	var ledgerID *int64
	if currency == payInTickets {
		entry, err := q.AddStampEntry(ctx, db.AddStampEntryParams{UserID: reviewerID, Kind: db.StampEntryKindAdjustment,
			Amount: amount, CreatedBy: by, Note: &note})
		if err != nil {
			return db.ReviewPayment{}, err
		}
		ledgerID = &entry.ID
	}
	var rate *int32
	if len(amounts) > 0 && !slices.ContainsFunc(amounts, func(x int32) bool { return x != amounts[0] }) {
		rate = &amounts[0]
	}
	payment, err := q.CreateReviewPayment(ctx, db.CreateReviewPaymentParams{ReviewerID: reviewerID, PaidBy: by, Currency: currency,
		Reviews: int32(len(ids)), Rate: rate, Amount: amount, LedgerID: ledgerID, Note: note, Trial: trial})
	if err != nil {
		return payment, err
	}
	n, err := q.MarkReviewsPaid(ctx, db.MarkReviewsPaidParams{EventIds: ids, PaymentID: payment.ID, Amounts: amounts})
	if err == nil && n != int64(len(ids)) {
		err = fmt.Errorf("marked %d of %d reviews paid", n, len(ids))
	}
	return payment, err
}

// reviewPayNote says what a payment was for, on the reviewer's ticket
// history and in the audit log: "Reviewer pay: 14 reviews, Nov 17 to Nov 19."
func reviewPayNote(reviews int, first, last string) string {
	label := func(day string) string {
		t, _ := time.Parse(time.DateOnly, day)
		return t.Format("Jan 2")
	}
	when := label(first)
	if first != last {
		when += " to " + label(last)
	}
	return fmt.Sprintf("Reviewer pay: %d review%s, %s.", reviews, plural(reviews), when)
}

// adminPayInvoice is POST /admin/review-invoices/{invoiceID}/paid: the
// money's been sent, so its reviews are paid.
func (a *API) adminPayInvoice(w http.ResponseWriter, r *http.Request) {
	admin := auth.User(r.Context())
	id, ok := idParam(w, r, "invoiceID")
	if !ok {
		return
	}
	tx, err := a.Pool.Begin(r.Context())
	if err != nil {
		respond.ServerError(w, r, err)
		return
	}
	defer tx.Rollback(r.Context())
	q := a.Queries.WithTx(tx)
	invoice, err := q.LockReviewInvoice(r.Context(), id)
	if errors.Is(err, pgx.ErrNoRows) {
		respond.Error(w, http.StatusNotFound, "That invoice doesn't exist.")
		return
	}
	if err != nil {
		respond.ServerError(w, r, err)
		return
	}
	switch {
	case invoice.ReviewerID == admin.ID:
		respond.Error(w, http.StatusForbidden, "You can't pay yourself. Ask another admin.")
		return
	case invoice.PaymentID != nil:
		respond.Error(w, http.StatusConflict, "It's already been paid.")
		return
	case invoice.CanceledAt != nil:
		respond.Error(w, http.StatusConflict, "It was canceled.")
		return
	}
	events, err := q.ListReviewInvoiceEvents(r.Context(), invoice.ID)
	if err != nil {
		respond.ServerError(w, r, err)
		return
	}
	ids, amounts := make([]int64, len(events)), make([]int32, len(events))
	for i, e := range events {
		ids[i], amounts[i] = e.ShipEventID, e.Cents
	}
	note := fmt.Sprintf("Reviewer pay: invoice %s, %d review%s, %s.", invoiceNumber(invoice.ID), invoice.Reviews, plural(int(invoice.Reviews)),
		dollarsText(int64(invoice.Cents)))
	payment, err := recordPayment(r.Context(), q, invoice.ReviewerID, &admin.ID, payInUSD, invoice.Cents, ids, amounts, note, false)
	if err != nil {
		respond.ServerError(w, r, err)
		return
	}
	if invoice, err = q.MarkReviewInvoicePaid(r.Context(), db.MarkReviewInvoicePaidParams{ID: invoice.ID, PaymentID: &payment.ID}); err != nil {
		respond.ServerError(w, r, err)
		return
	}
	if err := tx.Commit(r.Context()); err != nil {
		respond.ServerError(w, r, err)
		return
	}
	respond.JSON(w, http.StatusOK, toInvoiceJSON(invoice, ""))
}

func dollarsText(cents int64) string { return fmt.Sprintf("$%d.%02d", cents/100, cents%100) }

// crunchFields is the body of POST and PATCH /admin/crunch-periods.
// Times are RFC 3339.
type crunchFields struct {
	Name             string    `json:"name"`
	StartsAt         time.Time `json:"starts_at"`
	EndsAt           time.Time `json:"ends_at"`
	TicketsPerReview int32     `json:"tickets_per_review"`
	CentsPerReview   int32     `json:"cents_per_review"`
}

func (c *crunchFields) problem() string {
	c.Name = strings.TrimSpace(c.Name)
	switch {
	case c.Name == "" || len(c.Name) > 200:
		return "Give it a name, under 200 characters."
	case c.StartsAt.IsZero() || c.EndsAt.IsZero() || !c.EndsAt.After(c.StartsAt):
		return "It has to end after it starts."
	case c.TicketsPerReview < 1 || c.TicketsPerReview > 1000:
		return "Tickets per review have to be between 1 and 1,000."
	case c.CentsPerReview < 1 || c.CentsPerReview > 100_000:
		return "Cents per review have to be between 1 and 100,000."
	}
	return ""
}

// adminCreateCrunch is POST /admin/crunch-periods: reviews made between
// starts_at and ends_at pay tickets_per_review or cents_per_review.
func (a *API) adminCreateCrunch(w http.ResponseWriter, r *http.Request) {
	admin := auth.User(r.Context())
	var body crunchFields
	if !decode(w, r, &body) {
		return
	}
	if p := body.problem(); p != "" {
		respond.Error(w, http.StatusUnprocessableEntity, p)
		return
	}
	var c db.ReviewCrunchPeriod
	err := a.withCrunchChange(r.Context(), 0, func(q *db.Queries) (err error) {
		c, err = q.CreateCrunchPeriod(r.Context(), db.CreateCrunchPeriodParams{Name: body.Name, StartsAt: body.StartsAt, EndsAt: body.EndsAt,
			TicketsPerReview: body.TicketsPerReview, CentsPerReview: body.CentsPerReview, CreatedBy: &admin.ID})
		return err
	})
	if err != nil {
		respond.ServerError(w, r, err)
		return
	}
	respond.JSON(w, http.StatusCreated, toCrunchJSON(c))
}

// adminUpdateCrunch is PATCH /admin/crunch-periods/{periodID}, with
// every field. Reviews already paid or invoiced keep what they were.
func (a *API) adminUpdateCrunch(w http.ResponseWriter, r *http.Request) {
	id, ok := idParam(w, r, "periodID")
	if !ok {
		return
	}
	var body crunchFields
	if !decode(w, r, &body) {
		return
	}
	if p := body.problem(); p != "" {
		respond.Error(w, http.StatusUnprocessableEntity, p)
		return
	}
	var c db.ReviewCrunchPeriod
	err := a.withCrunchChange(r.Context(), id, func(q *db.Queries) (err error) {
		c, err = q.UpdateCrunchPeriod(r.Context(), db.UpdateCrunchPeriodParams{ID: id, Name: body.Name, StartsAt: body.StartsAt,
			EndsAt: body.EndsAt, TicketsPerReview: body.TicketsPerReview, CentsPerReview: body.CentsPerReview})
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		respond.Error(w, http.StatusNotFound, "That crunch period doesn't exist.")
		return
	}
	if err != nil {
		respond.ServerError(w, r, err)
		return
	}
	respond.JSON(w, http.StatusOK, toCrunchJSON(c))
}

// withCrunchChange makes a change to the crunch periods (change) and
// reprices the unpaid reviews in the times it touched: crunch period id's
// as it was (0 for a new one) and as it is.
func (a *API) withCrunchChange(ctx context.Context, id int64, change func(q *db.Queries) error) error {
	tx, err := a.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	q := a.Queries.WithTx(tx)
	windows := func() ([][2]time.Time, error) {
		crunches, err := q.ListCrunchPeriods(ctx)
		var out [][2]time.Time
		for _, c := range crunches {
			if c.ID == id {
				out = append(out, [2]time.Time{c.StartsAt, c.EndsAt})
			}
		}
		return out, err
	}
	before, err := windows()
	if err != nil {
		return err
	}
	if err := change(q); err != nil {
		return err
	}
	if id == 0 { // a new one: the latest
		crunches, err := q.ListCrunchPeriods(ctx)
		if err != nil {
			return err
		}
		id = slices.MaxFunc(crunches, func(x, y db.ReviewCrunchPeriod) int { return cmp.Compare(x.ID, y.ID) }).ID
	}
	after, err := windows()
	if err != nil {
		return err
	}
	for _, w := range append(before, after...) {
		if err := repriceReviews(ctx, q, w[0], w[1]); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

// adminDeleteCrunch is DELETE /admin/crunch-periods/{periodID}.
func (a *API) adminDeleteCrunch(w http.ResponseWriter, r *http.Request) {
	id, ok := idParam(w, r, "periodID")
	if !ok {
		return
	}
	var n int64
	err := a.withCrunchChange(r.Context(), id, func(q *db.Queries) (err error) {
		n, err = q.DeleteCrunchPeriod(r.Context(), id)
		return err
	})
	if err != nil {
		respond.ServerError(w, r, err)
		return
	}
	if n == 0 {
		respond.Error(w, http.StatusNotFound, "That crunch period doesn't exist.")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// adminReviewPaySettings is PATCH /admin/reviewer-pay/settings
// {"auto_pay_tickets": true}: pay tickets automatically, for days that are
// over (RunReviewTicketPayouts), as the admin who switched it on.
func (a *API) adminReviewPaySettings(w http.ResponseWriter, r *http.Request) {
	admin := auth.User(r.Context())
	var body struct {
		AutoPayTickets *bool `json:"auto_pay_tickets"`
	}
	if !decode(w, r, &body) {
		return
	}
	if body.AutoPayTickets == nil {
		respond.Error(w, http.StatusUnprocessableEntity, "Say whether to pay tickets automatically: auto_pay_tickets.")
		return
	}
	settings, err := a.Queries.SetAutoPayReviewTickets(r.Context(), db.SetAutoPayReviewTicketsParams{
		AutoPayReviewTickets: *body.AutoPayTickets, AutoPayReviewTicketsBy: &admin.ID})
	if err != nil {
		respond.ServerError(w, r, err)
		return
	}
	respond.JSON(w, http.StatusOK, struct {
		AutoPayTickets bool `json:"auto_pay_tickets"`
	}{settings.AutoPayReviewTickets})
}

// RunReviewTicketPayouts pays reviewers' tickets every interval while
// automatic payouts are on: the trial's when it's due, and reviews on days
// (Eastern) that are over, for reviewers paid in tickets.
func (a *API) RunReviewTicketPayouts(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		if err := a.PayReviewTicketsNow(ctx, time.Now()); err != nil && ctx.Err() == nil {
			log.Printf("paying reviewers automatically: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// PayReviewTicketsNow is one round of RunReviewTicketPayouts, as of now.
func (a *API) PayReviewTicketsNow(ctx context.Context, now time.Time) error {
	settings, err := a.Queries.GetReviewSettings(ctx)
	if err != nil || !settings.AutoPayReviewTickets || settings.AutoPayReviewTicketsBy == nil {
		return err
	}
	by := *settings.AutoPayReviewTicketsBy
	today := now.In(reviewZone).Format(time.DateOnly)
	accs, err := accounts(ctx, a.Queries, nil)
	if err != nil {
		return err
	}
	var due []int64
	for id, acc := range accs {
		// Nobody pays themselves, automatically or not.
		if _, _, total := ticketsDue(acc, today); total > 0 && id != by {
			due = append(due, id)
		}
	}
	slices.Sort(due)
	for _, id := range due {
		if err := a.payTicketsAutomatically(ctx, id, by, today); err != nil {
			return err
		}
	}
	return nil
}

func (a *API) payTicketsAutomatically(ctx context.Context, id, by int64, before string) error {
	tx, err := a.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	q := a.Queries.WithTx(tx)
	reviewer, err := q.LockUser(ctx, id)
	if err != nil {
		return err
	}
	if _, err := payTicketsOwed(ctx, q, &reviewer, &by, before, nil); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
