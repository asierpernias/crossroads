package api

// Reviewer bonuses, on the review dashboard (GET /review/bonuses):
//
//   - the daily shipment: 3 tickets for 3 reviews in a day;
//   - the weekly shipment: 8 tickets for 10 reviews in a week;
//   - first place: reviews that put or keep their reviewer alone in the lead
//     for the week pay 1.1x (reviewpay.go).
//
// Days and weeks (Monday to Sunday) are Eastern. A final check (fraud check or HQ sign-off) is half a review. A soft reject is a quarter
// of a review, a hard one its check softened too, and redos don't count;
// the dashboard counts the same way. Shipments are tickets whatever the
// reviewer's paid in, straight onto their balance as a review_bonus entry,
// once per day or week. Like the rest of their pay, they wait for an admin to
// pass the reviewer's trial; then the ones they've earned since bonuses
// started (review_settings' bonuses_from) come all at once.

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/scherepi/crossroads-backend/auth"
	"github.com/scherepi/crossroads-backend/db"
	"github.com/scherepi/crossroads-backend/respond"
)

// A shipment: how many reviews it takes (in quarters) and what it gives.
type shipment struct {
	Kind     string // review_bonuses' kind
	Quarters int64
	Tickets  int32
}

var (
	dailyShipment  = shipment{"daily", 3 * 4, 3}
	weeklyShipment = shipment{"weekly", 10 * 4, 8}
)

// weekOf is the Monday of day's week (both YYYY-MM-DD).
func weekOf(day string) string {
	t, _ := time.Parse(time.DateOnly, day)
	return t.AddDate(0, 0, -((int(t.Weekday()) + 6) % 7)).Format(time.DateOnly)
}

type bonusKey struct {
	Reviewer int64
	Kind     string
	Period   string
}

// GrantReviewBonuses gives every shipment that's been earned and not given
// yet, to everyone or to one reviewer.
func (a *API) GrantReviewBonuses(ctx context.Context, now time.Time, reviewer *int64) error {
	settings, err := a.Queries.GetReviewSettings(ctx)
	if err != nil {
		return err
	}
	since, _ := reviewWeek(settings.BonusesFrom)
	firstDay := settings.BonusesFrom.In(reviewZone).Format(time.DateOnly)
	days, err := a.Queries.ReviewPointsByDay(ctx, db.ReviewPointsByDayParams{Starts: since, Ends: now.Add(time.Minute), ReviewerID: reviewer})
	if err != nil || len(days) == 0 {
		return err
	}
	given, err := a.Queries.ListReviewBonuses(ctx, db.ListReviewBonusesParams{Since: since, ReviewerID: reviewer})
	if err != nil {
		return err
	}
	have := map[bonusKey]bool{}
	for _, b := range given {
		have[bonusKey{b.ReviewerID, b.Kind, b.Period.Format(time.DateOnly)}] = true
	}
	profiles, err := a.Queries.ListPayProfiles(ctx)
	if err != nil {
		return err
	}
	passed := map[int64]bool{}
	for _, p := range profiles {
		passed[p.UserID] = p.TrialPassedAt != nil
	}

	var due []bonusKey
	weeks := map[bonusKey]int64{}
	for _, d := range days {
		if !passed[d.ReviewerID] {
			continue
		}
		if d.Day >= firstDay && d.Quarters >= dailyShipment.Quarters {
			due = append(due, bonusKey{d.ReviewerID, dailyShipment.Kind, d.Day})
		}
		weeks[bonusKey{d.ReviewerID, weeklyShipment.Kind, weekOf(d.Day)}] += d.Quarters
	}
	for k, quarters := range weeks {
		if quarters >= weeklyShipment.Quarters {
			due = append(due, k)
		}
	}
	due = slices.DeleteFunc(due, func(k bonusKey) bool { return have[k] })
	// One reviewer at a time, in the same order every time.
	slices.SortFunc(due, func(x, y bonusKey) int {
		return cmp.Or(cmp.Compare(x.Reviewer, y.Reviewer), cmp.Compare(x.Period, y.Period), cmp.Compare(x.Kind, y.Kind))
	})
	for _, k := range due {
		if err := a.giveBonus(ctx, k); err != nil {
			return err
		}
	}
	return nil
}

// giveBonus puts one shipment's tickets onto the reviewer's balance, unless
// it's there already.
func (a *API) giveBonus(ctx context.Context, k bonusKey) error {
	s := dailyShipment
	if k.Kind == weeklyShipment.Kind {
		s = weeklyShipment
	}
	period, err := time.Parse(time.DateOnly, k.Period)
	if err != nil {
		return err
	}
	tx, err := a.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	q := a.Queries.WithTx(tx)
	if _, err := q.LockUser(ctx, k.Reviewer); err != nil {
		return err
	}
	if has, err := q.HasReviewBonus(ctx, db.HasReviewBonusParams{ReviewerID: k.Reviewer, Kind: k.Kind, Period: period}); err != nil || has {
		return err
	}
	note := fmt.Sprintf("Review bonus: %d reviews on %s.", s.Quarters/4, period.Format("Jan 2"))
	if s.Kind == weeklyShipment.Kind {
		note = fmt.Sprintf("Review bonus: %d reviews in the week of %s.", s.Quarters/4, period.Format("Jan 2"))
	}
	entry, err := q.AddStampEntry(ctx, db.AddStampEntryParams{UserID: k.Reviewer, Kind: db.StampEntryKindReviewBonus, Amount: s.Tickets, Note: &note})
	if err != nil {
		return err
	}
	if _, err := q.CreateReviewBonus(ctx, db.CreateReviewBonusParams{ReviewerID: k.Reviewer, Kind: k.Kind, Period: period, Tickets: s.Tickets,
		LedgerID: entry.ID}); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// RunReviewBonuses gives shipments as they're earned, every interval, and
// prices any review that didn't price itself.
func (a *API) RunReviewBonuses(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		if err := a.PriceMissingReviews(ctx); err != nil && ctx.Err() == nil {
			log.Printf("pricing reviews: %v", err)
		}
		if err := a.GrantReviewBonuses(ctx, time.Now(), nil); err != nil && ctx.Err() == nil {
			log.Printf("giving review bonuses: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

type shipmentJSON struct {
	Reviews  float64 `json:"reviews"` // done so far: a soft reject is 0.25, a final check 0.5
	Goal     int64   `json:"goal"`    // reviews it takes
	Tickets  int32   `json:"tickets"`
	Earned   bool    `json:"earned"` // reached
	Given    bool    `json:"given"`  // the tickets are on their balance
	Counting bool    `json:"counting"`
}

type leaderNameJSON struct {
	ID      int64   `json:"id"`
	Name    string  `json:"name"`
	Reviews float64 `json:"reviews"`
}

// reviewBonuses is GET /review/bonuses: the viewer's shipments for today
// and this week, and who's in the lead.
func (a *API) reviewBonuses(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	viewer := auth.User(ctx)
	now := time.Now()
	// Anything they've just earned, so the box is open when they look.
	if err := a.GrantReviewBonuses(ctx, now, &viewer.ID); err != nil {
		respond.ServerError(w, r, err)
		return
	}
	settings, err := a.Queries.GetReviewSettings(ctx)
	if err != nil {
		respond.ServerError(w, r, err)
		return
	}
	weekStart, weekEnd := reviewWeek(now)
	today := now.In(reviewZone).Format(time.DateOnly)
	week, err := a.Queries.ReviewerStats(ctx, db.ReviewerStatsParams{Starts: weekStart, Ends: weekEnd})
	if err != nil {
		respond.ServerError(w, r, err)
		return
	}
	days, err := a.Queries.ReviewPointsByDay(ctx, db.ReviewPointsByDayParams{Starts: weekStart, Ends: weekEnd, ReviewerID: &viewer.ID})
	if err != nil {
		respond.ServerError(w, r, err)
		return
	}
	given, err := a.Queries.ListReviewBonuses(ctx, db.ListReviewBonusesParams{Since: weekStart, ReviewerID: &viewer.ID})
	if err != nil {
		respond.ServerError(w, r, err)
		return
	}
	leadReviews, err := a.Queries.CountLeadReviews(ctx, db.CountLeadReviewsParams{ReviewerID: viewer.ID, Starts: weekStart, Ends: weekEnd})
	if err != nil {
		respond.ServerError(w, r, err)
		return
	}
	profile, err := a.Queries.GetPayProfile(ctx, viewer.ID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		respond.ServerError(w, r, err)
		return
	}
	trialPassed := err == nil && profile.TrialPassedAt != nil

	var todayQ, weekQ int64
	for _, d := range days {
		weekQ += d.Quarters
		if d.Day == today {
			todayQ = d.Quarters
		}
	}
	has := func(kind, period string) bool {
		return slices.ContainsFunc(given, func(b db.ReviewBonus) bool { return b.Kind == kind && b.Period.Format(time.DateOnly) == period })
	}
	counting := !now.Before(settings.BonusesFrom)
	daily := shipmentJSON{Reviews: float64(todayQ) / 4, Goal: dailyShipment.Quarters / 4, Tickets: dailyShipment.Tickets,
		Earned: todayQ >= dailyShipment.Quarters, Given: has(dailyShipment.Kind, today), Counting: counting}
	weekly := shipmentJSON{Reviews: float64(weekQ) / 4, Goal: weeklyShipment.Quarters / 4, Tickets: weeklyShipment.Tickets,
		Earned: weekQ >= weeklyShipment.Quarters, Given: has(weeklyShipment.Kind, weekStart.Format(time.DateOnly)), Counting: counting}

	// The lead: the most this week, alone. Ties have no leader. Second place
	// is the next one down (in a tie, the other one at the top).
	standings := slices.Clone(week)
	slices.SortStableFunc(standings, func(x, y db.ReviewerStatsRow) int { return cmp.Compare(y.Quarters, x.Quarters) })
	standings = slices.DeleteFunc(standings, func(r db.ReviewerStatsRow) bool { return r.Quarters <= 0 })
	name := func(r db.ReviewerStatsRow) *leaderNameJSON {
		return &leaderNameJSON{r.ID, r.Name, float64(r.Quarters) / 4}
	}
	var leader, second *leaderNameJSON
	var best int64
	tied := len(standings) > 1 && standings[0].Quarters == standings[1].Quarters
	if len(standings) > 0 {
		best = standings[0].Quarters
		if !tied {
			leader = name(standings[0])
		}
	}
	if len(standings) > 1 {
		second = name(standings[1])
	}
	behind := float64(0)
	if best > 0 && (leader == nil || leader.ID != viewer.ID) {
		behind = float64(best-weekQ)/4 + 0.25 // a quarter more than the top, to be alone in it
	}
	local := now.In(reviewZone)
	dayEnd := time.Date(local.Year(), local.Month(), local.Day()+1, 0, 0, 0, 0, reviewZone)

	respond.JSON(w, http.StatusOK, struct {
		Today       string          `json:"today"`
		DayEnd      time.Time       `json:"day_end"` // when the day resets
		WeekStart   time.Time       `json:"week_start"`
		WeekEnd     time.Time       `json:"week_end"` // when the week resets
		TrialPassed bool            `json:"trial_passed"`
		Daily       shipmentJSON    `json:"daily"`
		Weekly      shipmentJSON    `json:"weekly"`
		LeadPct     int             `json:"lead_pct"`
		Leader      *leaderNameJSON `json:"leader"` // null: nobody, or a tie
		Second      *leaderNameJSON `json:"second"` // the next one down; in a tie, the other at the top
		Tied        bool            `json:"tied"`
		TopReviews  float64         `json:"top_reviews"`
		YouLead     bool            `json:"you_lead"`
		Behind      float64         `json:"behind"`       // reviews until they'd be alone in the lead
		LeadReviews int64           `json:"lead_reviews"` // their reviews this week that earned 1.1x
	}{today, dayEnd, weekStart, weekEnd, trialPassed, daily, weekly, leadMultiplierPct, leader, second, tied, float64(best) / 4,
		leader != nil && leader.ID == viewer.ID, behind, leadReviews})
}
