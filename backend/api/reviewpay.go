package api

// Each review's pay, fixed when it's made (review_pay, migration 52). A
// decision prices itself in its own transaction (decide, in stages.go): it
// keeps the rates at the time, a full review's and a soft reject's, and the
// multiplier it earned. compensation.go works out what it's worth from that:
// the rate for what it turned out to be (a hard reject's check can still
// soften it), times the multiplier.
//
// The multiplier: a review that leaves its reviewer with more reviews that
// week (Monday to Sunday, Eastern; a soft reject is a quarter of one, a
// final check half) than
// anyone else pays 1.1x. It's settled when the review is made and never
// changes, whoever ends up leading the week. It counts from review_settings'
// bonuses_from.
//
// Rates don't change once a review is priced, with one exception: adding,
// changing or removing a crunch period reprices the reviews in its time that
// aren't paid or on an invoice, so an admin can still put one in after the
// fact.

import (
	"context"
	"time"

	"github.com/scherepi/crossroads-backend/db"
)

// leadMultiplierPct is what a review in the lead pays, in percent.
const leadMultiplierPct = 110

// isPaidReview is whether e is a review that's paid: a decision, not a redo.
func isPaidReview(e db.ShipEvent) bool {
	switch e.Kind {
	case db.ShipEventKindApproval, db.ShipEventKindRejection, db.ShipEventKindFraudPass, db.ShipEventKindFinalApproval, db.ShipEventKindSentBack:
		return !e.Redo && e.ActorID != nil
	}
	return false
}

// reviewRates is what a review made at t pays: as a full review, and as a
// soft reject (a full review before soft rejects were paid less).
func reviewRates(crunches []db.ReviewCrunchPeriod, t time.Time) (fullTickets, fullCents, softTickets, softCents int32) {
	fullTickets, fullCents = crunchRate(crunches, t)
	softTickets, softCents = fullTickets, fullCents
	if !t.Before(softRejectsPaidLessFrom) {
		softTickets, softCents = softTicketsPerReview, softCentsPerReview
	}
	return
}

// priceReview fixes e's pay as of when it was made. It does nothing for
// anything but a paid review, or one that's priced already. q has to be in a
// transaction: reviews are priced one at a time.
func priceReview(ctx context.Context, q *db.Queries, e db.ShipEvent) error {
	if !isPaidReview(e) {
		return nil
	}
	if err := q.LockReviewPricing(ctx); err != nil {
		return err
	}
	settings, err := q.GetReviewSettings(ctx)
	if err != nil {
		return err
	}
	crunches, err := q.ListCrunchPeriods(ctx)
	if err != nil {
		return err
	}
	fullT, fullC, softT, softC := reviewRates(crunches, e.CreatedAt)
	pct, lead := int32(100), false
	if !e.CreatedAt.Before(settings.BonusesFrom) {
		weekStart, _ := reviewWeek(e.CreatedAt)
		points, err := q.ReviewPointsUpTo(ctx, db.ReviewPointsUpToParams{Starts: weekStart, UptoAt: e.CreatedAt, UptoID: e.ID})
		if err != nil {
			return err
		}
		if lead = aloneInLead(points, *e.ActorID); lead {
			pct = leadMultiplierPct
		}
	}
	return q.CreateReviewPay(ctx, db.CreateReviewPayParams{ShipEventID: e.ID, ReviewerID: *e.ActorID, FullTickets: fullT, FullCents: fullC,
		SoftTickets: softT, SoftCents: softC, MultiplierPct: pct, Lead: lead})
}

// aloneInLead is whether reviewer has more than anyone else. A tie isn't a
// lead.
func aloneInLead(points []db.ReviewPointsUpToRow, reviewer int64) bool {
	var mine, best int64
	for _, p := range points {
		if p.ReviewerID == reviewer {
			mine = p.Quarters
		} else {
			best = max(best, p.Quarters)
		}
	}
	return mine > best
}

// PriceMissingReviews prices any review that didn't price itself, as of
// when it was made. There shouldn't be any; RunReviewBonuses calls it to be
// sure.
func (a *API) PriceMissingReviews(ctx context.Context) error {
	events, err := a.Queries.ListUnpricedReviews(ctx)
	if err != nil || len(events) == 0 {
		return err
	}
	tx, err := a.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	q := a.Queries.WithTx(tx)
	for _, e := range events {
		if err := priceReview(ctx, q, e); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

// repriceReviews gives the reviews made in [starts, ends) that aren't paid
// or on an invoice the rates as they are now, after a crunch period there
// changed. Their multipliers stay.
func repriceReviews(ctx context.Context, q *db.Queries, starts, ends time.Time) error {
	crunches, err := q.ListCrunchPeriods(ctx)
	if err != nil {
		return err
	}
	rows, err := q.ListRepriceableReviews(ctx, db.ListRepriceableReviewsParams{Starts: starts, Ends: ends})
	if err != nil {
		return err
	}
	for _, row := range rows {
		fullT, fullC, softT, softC := reviewRates(crunches, row.CreatedAt)
		if err := q.SetReviewPayRates(ctx, db.SetReviewPayRatesParams{ShipEventID: row.ShipEventID, FullTickets: fullT, FullCents: fullC,
			SoftTickets: softT, SoftCents: softC}); err != nil {
			return err
		}
	}
	return nil
}
