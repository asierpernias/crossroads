package api_test

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/scherepi/crossroads-backend/db"
)

var eastern, _ = time.LoadLocation("America/New_York")

// et is a time on the Eastern clock: "2026-11-17 12:00".
func et(t *testing.T, s string) time.Time {
	t.Helper()
	at, err := time.ParseInLocation("2006-01-02 15:04", s, eastern)
	if err != nil {
		t.Fatal(err)
	}
	return at
}

var (
	approve    = map[string]any{"action": "approve"}
	softReject = map[string]any{"action": "reject", "feedback": "Add a demo."}
)

// reviewAt has reviewer decide a new ship (whose owner is slackID) and dates
// the decision at. Returns the ship.
func (e *env) reviewAt(t *testing.T, reviewer *db.User, slackID string, body map[string]any, at time.Time) int64 {
	t.Helper()
	_, id := e.shipFor(t, slackID, 1)
	copied := map[string]any{}
	for k, v := range body {
		copied[k] = v
	}
	if status, result := e.decide(t, reviewer, id, copied); status != http.StatusOK {
		t.Fatalf("reviewing: %d %q", status, result.Error)
	}
	if _, err := e.pool.Exec(context.Background(), `update ship_events set created_at = $3 where submission_id = $1 and actor_id = $2
		and kind in ('approval', 'rejection', 'fraud_pass', 'final_approval', 'sent_back')`, id, reviewer.ID, at); err != nil {
		t.Fatal(err)
	}
	e.repriceAt(t, id)
	return id
}

// repriceAt prices ship id's reviews again, as of when they're now dated:
// a review prices itself when it's made, which a test moving it doesn't.
func (e *env) repriceAt(t *testing.T, id int64) {
	t.Helper()
	if _, err := e.pool.Exec(context.Background(), `delete from review_pay where ship_event_id in
		(select id from ship_events where submission_id = $1)`, id); err != nil {
		t.Fatal(err)
	}
	if err := e.api.PriceMissingReviews(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// trialReviews has reviewer do their 10 trial reviews, on Nov 1.
func (e *env) trialReviews(t *testing.T, reviewer *db.User, prefix string) {
	t.Helper()
	for i := range 10 {
		e.reviewAt(t, reviewer, fmt.Sprintf("%sT%d", prefix, i), approve, et(t, "2026-11-01 12:00").Add(time.Duration(i)*time.Minute))
	}
}

type compensation struct {
	State string `json:"state"`
	Trial struct {
		Done   int  `json:"done"`
		Passed bool `json:"passed"`
		Paid   bool `json:"paid"`
		Owed   bool `json:"owed"`
	} `json:"trial"`
	Method string `json:"method"`
	Days   []struct {
		Day         string `json:"day"`
		Reviews     int    `json:"reviews"`
		SoftRejects int    `json:"soft_rejects"`
		FinalChecks int    `json:"final_checks"`
		Paid        int    `json:"paid"`
		Owed        int    `json:"owed"`
		Held        int    `json:"held"`
		Trial       int    `json:"trial"`
	} `json:"days"`
	Owed struct {
		Reviews int   `json:"reviews"`
		Tickets int64 `json:"tickets"`
		Cents   int64 `json:"cents"`
	} `json:"owed"`
	HeldForCheck  int   `json:"held_for_check"`
	HeldForTrial  int   `json:"held_for_trial"`
	InvoicedCents int64 `json:"invoiced_cents"`
	PaidTickets   int64 `json:"paid_tickets"`
	PaidCents     int64 `json:"paid_cents"`
}

func (e *env) compensation(t *testing.T, reviewer *db.User) compensation {
	t.Helper()
	var c compensation
	e.mustCall(t, reviewer, http.StatusOK, "GET", "/api/review/compensation", nil, &c)
	return c
}

type payOverview struct {
	Reviewers []struct {
		ID           int64 `json:"id"`
		OwedTickets  int64 `json:"owed_tickets"`
		OwedCents    int64 `json:"owed_cents"`
		TrialReviews []struct {
			SubmissionID int64 `json:"submission_id"`
		} `json:"trial_reviews"`
	} `json:"reviewers"`
	AutoPayTickets bool `json:"auto_pay_tickets"`
}

func (e *env) payOverview(t *testing.T, super *db.User) payOverview {
	t.Helper()
	var o payOverview
	e.mustCall(t, super, http.StatusOK, "GET", "/api/admin/reviewer-pay", nil, &o)
	return o
}

// The first 10 reviews are a trial: nothing to see until they're done,
// nothing paid until an admin passes it, then 45 tickets for them.
func TestTrialReviews(t *testing.T) {
	e := newEnv(t)
	reviewer := e.newStageReviewer(t, "UREV", true, false, false)
	super := e.newSuperadmin(t)
	for i := range 9 {
		e.reviewAt(t, reviewer, fmt.Sprintf("UA%d", i), approve, et(t, "2026-11-23 12:00"))
	}
	if c := e.compensation(t, reviewer); c.State != "locked" || c.Trial.Done != 9 || len(c.Days) != 0 {
		t.Errorf("after 9 reviews: %+v", c)
	}
	e.reviewAt(t, reviewer, "UA9", approve, et(t, "2026-11-23 12:00"))
	e.reviewAt(t, reviewer, "UA10", approve, et(t, "2026-11-23 13:00"))
	c := e.compensation(t, reviewer)
	if c.State != "trial_check" || c.Trial.Done != 10 || c.HeldForTrial != 1 || c.Owed.Reviews != 0 || len(c.Days) != 1 || c.Days[0].Trial != 10 {
		t.Errorf("after 11 reviews: %+v", c)
	}

	o := e.payOverview(t, super)
	if len(o.Reviewers) != 1 || len(o.Reviewers[0].TrialReviews) != 10 || o.Reviewers[0].OwedTickets != 0 {
		t.Fatalf("overview: %+v", o)
	}
	// Nothing to pay yet, and nobody passes their own.
	if status := e.call(t, super, "POST", "/api/admin/reviewer-pay/tickets", map[string]any{"payments": []map[string]any{{"reviewer_id": reviewer.ID, "tickets": 4}}}, nil); status != http.StatusConflict {
		t.Errorf("paying before the trial passed: %d, want 409", status)
	}
	if status := e.call(t, super, "POST", "/api/admin/reviewer-pay/reviewers/"+itoa(super.ID)+"/trial", nil, nil); status != http.StatusForbidden {
		t.Errorf("passing your own trial: %d, want 403", status)
	}

	e.mustCall(t, super, http.StatusOK, "POST", "/api/admin/reviewer-pay/reviewers/"+itoa(reviewer.ID)+"/trial", nil, nil)
	if got := e.stamps(t, reviewer); got != 45 {
		t.Errorf("after passing the trial: %d tickets, want 45", got)
	}
	c = e.compensation(t, reviewer)
	if c.State != "open" || !c.Trial.Paid || c.Owed.Tickets != 4 || c.Owed.Cents != 60 || c.PaidTickets != 45 {
		t.Errorf("after passing: %+v", c)
	}
	if status := e.call(t, super, "POST", "/api/admin/reviewer-pay/reviewers/"+itoa(reviewer.ID)+"/trial", nil, nil); status != http.StatusConflict {
		t.Errorf("passing it twice: %d, want 409", status)
	}
}

// What each review is worth: crunch periods, soft rejects before and after
// Nov 25 at 10:30 AM, and hard rejects once they're checked.
func TestReviewRates(t *testing.T) {
	e := newEnv(t)
	reviewer := e.newStageReviewer(t, "UREV", true, false, false)
	hq := e.newStageReviewer(t, "UHQ", true, true, true)
	super := e.newSuperadmin(t)
	e.trialReviews(t, reviewer, "UR")
	e.mustCall(t, super, http.StatusOK, "POST", "/api/admin/reviewer-pay/reviewers/"+itoa(reviewer.ID)+"/trial", nil, nil)

	e.reviewAt(t, reviewer, "U1", approve, et(t, "2026-11-17 12:00"))              // launch crunch: 5, 75¢
	e.reviewAt(t, reviewer, "U2", approve, et(t, "2026-11-20 10:30"))              // after it: 4, 60¢
	e.reviewAt(t, reviewer, "U3", softReject, et(t, "2026-11-24 12:00"))           // a soft reject, before: 4, 60¢
	e.reviewAt(t, reviewer, "U4", softReject, et(t, "2026-11-25 11:00"))           // after: 1, 15¢
	hard := e.reviewAt(t, reviewer, "U5", scriptReject, et(t, "2026-11-25 12:00")) // held for its check
	requeued := e.reviewAt(t, reviewer, "U6", scriptReject, et(t, "2026-11-25 13:00"))

	c := e.compensation(t, reviewer)
	if c.Owed.Tickets != 5+4+4+1 || c.Owed.Cents != 75+60+60+15 || c.HeldForCheck != 2 {
		t.Errorf("before the checks: %+v", c.Owed)
	}
	e.upholdHardReject(t, hq, hard)
	e.mustCall(t, hq, http.StatusNoContent, "POST", "/api/review/submissions/"+itoa(requeued)+"/hard-reject-check", map[string]any{"verdict": "requeue", "note": "Not a script."}, nil)
	c = e.compensation(t, reviewer)
	if c.Owed.Tickets != 14+4+1 || c.Owed.Cents != 210+60+15 || c.HeldForCheck != 0 {
		t.Errorf("after the checks: %+v %d", c.Owed, c.HeldForCheck)
	}
	var soft int
	for _, d := range c.Days {
		soft += d.SoftRejects
	}
	if soft != 3 { // two soft rejects, and the requeued hard reject
		t.Errorf("%d soft rejects, want 3", soft)
	}

	// Paying: what the admin saw, or nothing.
	pay := func(tickets int64) int {
		return e.call(t, super, "POST", "/api/admin/reviewer-pay/tickets", map[string]any{"payments": []map[string]any{{"reviewer_id": reviewer.ID, "tickets": tickets}}}, nil)
	}
	if status := pay(18); status != http.StatusConflict {
		t.Errorf("paying the wrong amount: %d, want 409", status)
	}
	if status := e.call(t, super, "POST", "/api/admin/reviewer-pay/tickets", map[string]any{"payments": []map[string]any{{"reviewer_id": super.ID, "tickets": 1}}}, nil); status != http.StatusForbidden {
		t.Errorf("paying yourself: %d, want 403", status)
	}
	if status := pay(19); status != http.StatusCreated {
		t.Fatalf("paying: %d", status)
	}
	if got := e.stamps(t, reviewer); got != 45+19 {
		t.Errorf("%d tickets, want %d", got, 45+19)
	}
	c = e.compensation(t, reviewer)
	if c.Owed.Reviews != 0 || c.PaidTickets != 45+19 {
		t.Errorf("after paying: %+v", c)
	}
	for _, d := range c.Days {
		if d.Owed != 0 || d.Paid != d.Reviews {
			t.Errorf("a day isn't all paid: %+v", d)
		}
	}
	// A changed crunch period doesn't change what's paid.
	if _, err := e.pool.Exec(context.Background(), "update review_crunch_periods set tickets_per_review = 50"); err != nil {
		t.Fatal(err)
	}
	if c := e.compensation(t, reviewer); c.Owed.Tickets != 0 {
		t.Errorf("owed after the crunch changed: %+v", c.Owed)
	}
}

// A final check (a decision at the fraud check or HQ sign-off) counts and pays
// as half a review once final_checks_half_from has passed, and as a full one
// before. A soft reject there is still a quarter.
func TestFinalChecksAreHalf(t *testing.T) {
	e := newEnv(t)
	first := e.newStageReviewer(t, "UFIRST", true, false, false)
	hq := e.newStageReviewer(t, "UHQ", true, true, true)
	super := e.newSuperadmin(t)
	e.trialReviews(t, hq, "UH")
	e.mustCall(t, super, http.StatusOK, "POST", "/api/admin/reviewer-pay/reviewers/"+itoa(hq.ID)+"/trial", nil, nil)
	if _, err := e.pool.Exec(context.Background(), "update review_settings set final_checks_half_from = $1", et(t, "2026-12-01 00:00")); err != nil {
		t.Fatal(err)
	}
	// signOff has HQ decide a ship the first reviewer approved, at.
	signOff := func(slackID string, body map[string]any, at time.Time) {
		t.Helper()
		id := e.reviewAt(t, first, slackID, approve, at.Add(-time.Hour))
		if status, result := e.decide(t, hq, id, body); status != http.StatusOK {
			t.Fatalf("signing off: %d %q", status, result.Error)
		}
		if _, err := e.pool.Exec(context.Background(), `update ship_events set created_at = $3 where submission_id = $1 and actor_id = $2
			and kind in ('approval', 'rejection', 'fraud_pass', 'final_approval', 'sent_back')`, id, hq.ID, at); err != nil {
			t.Fatal(err)
		}
		e.repriceAt(t, id)
	}
	signOff("U1", map[string]any{"action": "approve"}, et(t, "2026-11-30 12:00")) // before: a full review
	signOff("U2", map[string]any{"action": "approve"}, et(t, "2026-12-02 12:00")) // after: half
	signOff("U3", softReject, et(t, "2026-12-02 13:00"))                          // a soft reject: a quarter

	c := e.compensation(t, hq)
	if c.Owed.Tickets != 4+2+1 || c.Owed.Cents != 60+30+15 {
		t.Errorf("owed: %+v, want 7 tickets or 105¢", c.Owed)
	}
	var finals int
	for _, d := range c.Days {
		finals += d.FinalChecks
	}
	if finals != 1 {
		t.Errorf("%d final checks paid as half, want 1", finals)
	}

	days, err := e.api.Queries.ReviewPointsByDay(context.Background(), db.ReviewPointsByDayParams{
		Starts: et(t, "2026-11-30 00:00"), Ends: et(t, "2026-12-03 00:00"), ReviewerID: &hq.ID})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]int64{}
	for _, d := range days {
		got[d.Day] = d.Quarters
	}
	if len(got) != 2 || got["2026-11-30"] != 4 || got["2026-12-02"] != 2+1 {
		t.Errorf("points in quarters: %v, want 4 on Nov 30 and 3 on Dec 2", got)
	}
}

// Contractors are paid in dollars, by invoice.
func TestInvoices(t *testing.T) {
	e := newEnv(t)
	reviewer := e.newStageReviewer(t, "UREV", true, false, false)
	other := e.newStageReviewer(t, "UOTHER", true, false, false)
	super := e.newSuperadmin(t)
	e.trialReviews(t, reviewer, "UI")
	e.mustCall(t, super, http.StatusOK, "POST", "/api/admin/reviewer-pay/reviewers/"+itoa(reviewer.ID)+"/trial", nil, nil)
	e.reviewAt(t, reviewer, "U1", approve, et(t, "2026-11-23 12:00"))
	e.reviewAt(t, reviewer, "U2", approve, et(t, "2026-11-23 13:00"))

	var refused apiError
	if status := e.call(t, reviewer, "PUT", "/api/review/compensation/method", map[string]any{"method": "usd"}, &refused); status != http.StatusForbidden || !strings.Contains(refused.Error, "#crossroads-railyard") {
		t.Errorf("dollars without being a contractor: %d %q", status, refused.Error)
	}
	if status := e.call(t, reviewer, "POST", "/api/review/compensation/invoices", nil, nil); status != http.StatusForbidden {
		t.Errorf("invoicing in tickets: %d, want 403", status)
	}
	e.mustCall(t, super, http.StatusOK, "PATCH", "/api/admin/reviewer-pay/reviewers/"+itoa(reviewer.ID), map[string]any{"usd_enabled": true}, nil)
	e.mustCall(t, reviewer, http.StatusOK, "PUT", "/api/review/compensation/method", map[string]any{"method": "usd"}, nil)

	type invoice struct {
		ID      int64  `json:"id"`
		Number  string `json:"number"`
		Cents   int    `json:"cents"`
		Reviews int    `json:"reviews"`
		Status  string `json:"status"`
		Lines   []struct {
			Day     string `json:"day"`
			Reviews int    `json:"reviews"`
			Cents   int    `json:"cents"`
			Amount  int    `json:"amount"`
		} `json:"lines"`
	}
	var inv invoice
	e.mustCall(t, reviewer, http.StatusCreated, "POST", "/api/review/compensation/invoices", nil, &inv)
	if inv.Cents != 120 || inv.Reviews != 2 || inv.Status != "open" || inv.Number == "" {
		t.Errorf("invoice: %+v", inv)
	}
	if status := e.call(t, reviewer, "POST", "/api/review/compensation/invoices", nil, nil); status != http.StatusConflict {
		t.Errorf("invoicing with nothing owed: %d, want 409", status)
	}
	if c := e.compensation(t, reviewer); c.InvoicedCents != 120 || c.Owed.Reviews != 0 {
		t.Errorf("after invoicing: %+v", c)
	}
	url := "/api/review/compensation/invoices/" + itoa(inv.ID)
	if status := e.call(t, other, "GET", url, nil, nil); status != http.StatusNotFound {
		t.Errorf("someone else's invoice: %d, want 404", status)
	}
	e.mustCall(t, reviewer, http.StatusOK, "GET", url, nil, &inv)
	if len(inv.Lines) != 1 || inv.Lines[0].Day != "2026-11-23" || inv.Lines[0].Reviews != 2 || inv.Lines[0].Amount != 120 {
		t.Errorf("lines: %+v", inv.Lines)
	}

	paid := "/api/admin/review-invoices/" + itoa(inv.ID) + "/paid"
	if status := e.call(t, reviewer, "POST", paid, nil, nil); status != http.StatusForbidden {
		t.Errorf("a reviewer marking it paid: %d, want 403", status)
	}
	e.mustCall(t, super, http.StatusOK, "POST", paid, nil, nil)
	if status := e.call(t, super, "POST", paid, nil, nil); status != http.StatusConflict {
		t.Errorf("paying it twice: %d, want 409", status)
	}
	if c := e.compensation(t, reviewer); c.PaidCents != 120 || c.InvoicedCents != 0 {
		t.Errorf("after paying: %+v", c)
	}
	if got := e.stamps(t, reviewer); got != 45 {
		t.Errorf("a dollar payment changed their tickets: %d", got)
	}

	// Canceled, its reviews can go on another.
	e.reviewAt(t, reviewer, "U3", approve, et(t, "2026-11-24 12:00"))
	e.mustCall(t, reviewer, http.StatusCreated, "POST", "/api/review/compensation/invoices", nil, &inv)
	e.mustCall(t, reviewer, http.StatusOK, "POST", "/api/review/compensation/invoices/"+itoa(inv.ID)+"/cancel", nil, nil)
	if c := e.compensation(t, reviewer); c.Owed.Cents != 60 || c.InvoicedCents != 0 {
		t.Errorf("after canceling: %+v", c)
	}
	e.mustCall(t, reviewer, http.StatusCreated, "POST", "/api/review/compensation/invoices", nil, &inv)
	if inv.Cents != 60 {
		t.Errorf("the next invoice: %+v", inv)
	}

	// No longer a contractor: back to tickets.
	e.mustCall(t, super, http.StatusOK, "PATCH", "/api/admin/reviewer-pay/reviewers/"+itoa(reviewer.ID), map[string]any{"usd_enabled": false}, nil)
	if c := e.compensation(t, reviewer); c.Method != "tickets" {
		t.Errorf("method after losing contractor status: %q", c.Method)
	}
}

// Automatic payouts pay tickets for days that are over, and trials that
// passed without being paid.
func TestPayingTicketsAutomatically(t *testing.T) {
	e := newEnv(t)
	reviewer := e.newStageReviewer(t, "UREV", true, false, false)
	veteran := e.newStageReviewer(t, "UVET", true, false, false)
	super := e.newSuperadmin(t)
	e.trialReviews(t, reviewer, "UA")
	e.mustCall(t, super, http.StatusOK, "POST", "/api/admin/reviewer-pay/reviewers/"+itoa(reviewer.ID)+"/trial", nil, nil)
	e.reviewAt(t, reviewer, "U1", approve, et(t, "2026-11-23 12:00"))
	e.reviewAt(t, reviewer, "U2", approve, et(t, "2026-11-24 12:00"))
	// Passed by migration 47, never paid for the trial.
	e.trialReviews(t, veteran, "UV")
	if _, err := e.pool.Exec(context.Background(), "insert into reviewer_pay_profiles (user_id, trial_passed_at) values ($1, now())", veteran.ID); err != nil {
		t.Fatal(err)
	}

	now := et(t, "2026-11-24 18:00")
	if err := e.api.PayReviewTicketsNow(context.Background(), now); err != nil {
		t.Fatal(err)
	}
	if got := e.stamps(t, reviewer); got != 45 {
		t.Errorf("paid while it was off: %d", got)
	}
	e.mustCall(t, super, http.StatusOK, "PATCH", "/api/admin/reviewer-pay/settings", map[string]any{"auto_pay_tickets": true}, nil)
	if err := e.api.PayReviewTicketsNow(context.Background(), now); err != nil {
		t.Fatal(err)
	}
	if got := e.stamps(t, reviewer); got != 45+4 {
		t.Errorf("reviewer: %d tickets, want %d (not today's review)", got, 45+4)
	}
	if got := e.stamps(t, veteran); got != 45 {
		t.Errorf("veteran: %d tickets, want 45", got)
	}
	if !e.payOverview(t, super).AutoPayTickets {
		t.Error("the overview says it's off")
	}
	// Running again pays nothing twice.
	if err := e.api.PayReviewTicketsNow(context.Background(), now); err != nil {
		t.Fatal(err)
	}
	if got := e.stamps(t, reviewer); got != 45+4 {
		t.Errorf("paid twice: %d", got)
	}
}

// An admin can see a reviewer's Compensation tab as they see it.
func TestSeeingAReviewersCompensation(t *testing.T) {
	e := newEnv(t)
	reviewer := e.newStageReviewer(t, "UREV", true, false, false)
	other := e.newStageReviewer(t, "UOTHER", true, false, false)
	super := e.newSuperadmin(t)
	e.trialReviews(t, reviewer, "US")
	url := "/api/admin/reviewer-pay/reviewers/" + itoa(reviewer.ID) + "/compensation"
	var theirs, seen compensation
	e.mustCall(t, reviewer, http.StatusOK, "GET", "/api/review/compensation", nil, &theirs)
	e.mustCall(t, super, http.StatusOK, "GET", url, nil, &seen)
	if seen.State != theirs.State || seen.State != "trial_check" || len(seen.Days) != len(theirs.Days) || seen.Trial != theirs.Trial {
		t.Errorf("theirs %+v, seen %+v", theirs, seen)
	}
	e.mustCall(t, e.newAdmin(t), http.StatusOK, "GET", url, nil, nil)
	for _, who := range []*db.User{reviewer, other} {
		if status := e.call(t, who, "GET", url, nil, nil); status != http.StatusForbidden {
			t.Errorf("%s seeing someone's compensation: %d, want 403", who.Role, status)
		}
	}
	if status := e.call(t, super, "GET", "/api/admin/reviewer-pay/reviewers/999999/compensation", nil, nil); status != http.StatusNotFound {
		t.Errorf("someone who doesn't exist: %d, want 404", status)
	}
}

func TestReviewerPayIsForAdmins(t *testing.T) {
	e := newEnv(t)
	reviewer := e.newReviewer(t)
	if status := e.call(t, reviewer, "GET", "/api/admin/reviewer-pay", nil, nil); status != http.StatusForbidden {
		t.Errorf("a reviewer reading reviewer pay: %d, want 403", status)
	}
	if status := e.call(t, reviewer, "POST", "/api/admin/crunch-periods", map[string]any{}, nil); status != http.StatusForbidden {
		t.Errorf("a reviewer adding a crunch period: %d, want 403", status)
	}
	if status := e.call(t, e.newUser(t, "UPART"), "GET", "/api/review/compensation", nil, nil); status != http.StatusForbidden {
		t.Errorf("a participant's compensation: %d, want 403", status)
	}

	// Admins, not only superadmins, can pay reviewers, but not themselves.
	admin := e.newAdmin(t)
	if status := e.call(t, admin, "GET", "/api/admin/reviewer-pay", nil, nil); status != http.StatusOK {
		t.Errorf("an admin reading reviewer pay: %d, want 200", status)
	}
	if status := e.call(t, admin, "POST", "/api/admin/reviewer-pay/reviewers/"+itoa(reviewer.ID)+"/trial", nil, nil); status == http.StatusForbidden {
		t.Errorf("an admin passing a trial: %d, want anything but 403", status)
	}
	if status := e.call(t, admin, "POST", "/api/admin/reviewer-pay/tickets", map[string]any{"payments": []map[string]any{{"reviewer_id": admin.ID, "tickets": 0}}}, nil); status != http.StatusForbidden {
		t.Errorf("an admin paying themselves: %d, want 403", status)
	}
}
