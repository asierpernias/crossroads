package api

// The review derby. Each week, Monday to Sunday Eastern like the
// reviewers' dashboard, everyone who's shipped a project picks one of the
// reviewers who've opted in. Picks are blind: nobody sees how any reviewer is
// doing until they've picked, and then only how their own pick is, so a pick
// can be made any day of the week but never changed. Reviewers and admins
// don't pick: their dashboard shows them the week's leaderboard. Whoever picked the
// reviewer with the most reviews gets a box, and an underdog box, with better
// odds, if that reviewer hadn't won any of the three derbies before.
// Reviewers who tie for the most all win.
//
// Reviews are counted as the dashboard counts them (a soft reject is a
// quarter of a review, a final check half of one, redos don't count), except that a first review that
// was sent back doesn't count. Superadmins are never ranked and can't be
// picked.
//
// A week is settled once, when its results are revealed: 9:00 AM Eastern the
// Monday after. That's when the boxes are granted too, so a box doesn't give
// the result away early, and a review sent back before then doesn't count.
// The week before the first derby seeds the underdogs: its top three
// count as having won.

import (
	"context"
	"errors"
	"log"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/scherepi/crossroads-backend/auth"
	"github.com/scherepi/crossroads-backend/db"
	"github.com/scherepi/crossroads-backend/respond"
)

const (
	// When a week's results are revealed, Eastern time, the Monday after.
	derbyRevealHour = 9
	// A reviewer is an underdog if they won none of this many weeks before.
	derbyUnderdogWeeks = 3
	// How many of the seed week's reviewers count as having won.
	derbySeedWinners = 3
)

// weekDate is the day a week starts on, as the database keeps it.
func weekDate(start time.Time) time.Time {
	local := start.In(reviewZone)
	return time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, time.UTC)
}

// derbyWeek is the week that starts on date: Monday 12:00 AM to the next
// Monday 12:00 AM, Eastern time.
func derbyWeek(date time.Time) (time.Time, time.Time) {
	start := time.Date(date.Year(), date.Month(), date.Day(), 0, 0, 0, 0, reviewZone)
	return start, start.AddDate(0, 0, 7)
}

// derbyReveal is when the results of the week that ends at end are
// revealed.
func derbyReveal(end time.Time) time.Time {
	local := end.In(reviewZone)
	return time.Date(local.Year(), local.Month(), local.Day(), derbyRevealHour, 0, 0, 0, reviewZone)
}

// RunDerby settles each derby week when its results are due,
// checking every interval until ctx is done.
func (a *API) RunDerby(ctx context.Context, interval time.Duration) {
	for {
		if err := a.SettleDerby(ctx, time.Now()); err != nil {
			log.Printf("settling the review derby: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(interval):
		}
	}
}

// SettleDerby settles every week whose results are due and aren't
// settled yet, the oldest first, starting with the seed week.
func (a *API) SettleDerby(ctx context.Context, now time.Time) error {
	settings, err := a.Queries.GetDerbySettings(ctx)
	if err != nil {
		return err
	}
	if settings.FirstWeek == nil {
		return nil
	}
	weeks, err := a.Queries.ListDerbyWeeks(ctx)
	if err != nil {
		return err
	}
	first, _ := derbyWeek(*settings.FirstWeek)
	for start := first.AddDate(0, 0, -7); ; start = start.AddDate(0, 0, 7) {
		end := start.AddDate(0, 0, 7)
		if now.Before(derbyReveal(end)) {
			return nil
		}
		if slices.ContainsFunc(weeks, func(w db.DerbyWeek) bool { return w.WeekStart.Equal(weekDate(start)) }) {
			continue
		}
		if err := a.settleDerbyWeek(ctx, settings, start, start.Before(first)); err != nil {
			return err
		}
	}
}

// settleDerbyWeek ranks the week's reviewers, and gives everyone who
// picked a winner their box. The seed week has no picks. Whichever backend
// claims the week settles it; the others find it settled.
func (a *API) settleDerbyWeek(ctx context.Context, settings db.DerbySetting, start time.Time, seed bool) error {
	tx, err := a.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	q := a.Queries.WithTx(tx)

	week := weekDate(start)
	if _, err := q.ClaimDerbyWeek(ctx, db.ClaimDerbyWeekParams{WeekStart: week, Seed: seed}); errors.Is(err, pgx.ErrNoRows) {
		return nil
	} else if err != nil {
		return err
	}
	standings, err := q.DerbyStandings(ctx, db.DerbyStandingsParams{Starts: start, Ends: start.AddDate(0, 0, 7)})
	if err != nil {
		return err
	}
	underdogs, err := derbyUnderdogs(ctx, q, week)
	if err != nil {
		return err
	}
	winning := 1
	if seed {
		winning = derbySeedWinners
	}
	for _, s := range standings {
		rank := derbyRank(standings, s.Quarters)
		if err := q.AddDerbyResult(ctx, db.AddDerbyResultParams{
			WeekStart: week, ReviewerID: s.ID, Quarters: int32(s.Quarters), Rank: int32(rank),
			// Nobody wins a week without a review that counts.
			Won:      rank <= winning && s.Quarters > 0,
			Underdog: underdogs(s.ID),
		}); err != nil {
			return err
		}
	}
	if !seed {
		if _, err := q.GrantDerbyBoxes(ctx, db.GrantDerbyBoxesParams{
			WeekStart: week, BoxTypeID: *settings.BoxTypeID, UnderdogBoxTypeID: *settings.UnderdogBoxTypeID,
		}); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

// derbyRank is where quarters places among standings: 1 for the most,
// and the same for everyone tied.
func derbyRank(standings []db.DerbyStandingsRow, quarters int64) int {
	rank := 1
	for _, s := range standings {
		if s.Quarters > quarters {
			rank++
		}
	}
	return rank
}

// derbyUnderdogs reports who's an underdog in the week that starts
// on week: everyone who won none of the settled weeks in the three before.
func derbyUnderdogs(ctx context.Context, q *db.Queries, week time.Time) (func(reviewerID int64) bool, error) {
	winners, err := q.DerbyWinnersBetween(ctx, db.DerbyWinnersBetweenParams{
		Starts: week.AddDate(0, 0, -7*derbyUnderdogWeeks), Ends: week,
	})
	if err != nil {
		return nil, err
	}
	return func(reviewerID int64) bool { return !slices.Contains(winners, reviewerID) }, nil
}

type derbyReviewerJSON struct {
	ID      int64   `json:"id"`
	Name    string  `json:"name"`
	SlackID *string `json:"slack_id"` // for their picture
	// The line under their name. Until they've written their own
	// (tagline_set), it's one of derbyTaglines.
	Tagline    string `json:"tagline"`
	TaglineSet bool   `json:"tagline_set"`
	// Whether picking them wins the underdog box if they win. Null until last
	// week's results are revealed, since it would give them away.
	Underdog *bool `json:"underdog"`
}

// derbyTaglines stand in for a reviewer's tagline until they've written one.
// Which one a reviewer gets doesn't change.
var derbyTaglines = []string{"in it to win it", "big fan of bugs and mice", "reviewer extraordinaire", "born to review"}

// A tagline is one short line.
const derbyTaglineMax = 60

// derbyReviewer is a reviewer as people picking see them. tagline is the one
// they wrote, or "" if they haven't (or have opted out since).
func derbyReviewer(id int64, name string, customized bool, slackID *string, tagline string, underdog *bool) derbyReviewerJSON {
	out := derbyReviewerJSON{ID: id, Name: publicName(name, customized), SlackID: slackID, Tagline: tagline, TaglineSet: tagline != "", Underdog: underdog}
	if !out.TaglineSet {
		out.Tagline = derbyTaglines[int(id%int64(len(derbyTaglines)))]
	}
	return out
}

type derbyPickJSON struct {
	Reviewer derbyReviewerJSON `json:"reviewer"`
	PickedAt time.Time         `json:"picked_at"`
	// How the pick is doing this week, so far.
	Reviews              int64   `json:"reviews"`
	Points               float64 `json:"points"` // what they're ranked by: a soft reject is 0.25, a final check 0.5
	FirstReviews         int64   `json:"first_reviews"`
	SecondsFirstReviewed int64   `json:"seconds_first_reviewed"`
	Rank                 int     `json:"rank"` // 1 is the most points; ties share a rank
	Of                   int     `json:"of"`   // how many reviewers are ranked
	// The points of the nearest reviewer ahead of them: what it takes to
	// move up. Null when nobody's ahead.
	NextPoints *float64 `json:"next_points"`
}

type derbyWinnerJSON struct {
	ID       int64   `json:"id"`
	Name     string  `json:"name"`
	SlackID  *string `json:"slack_id"`
	Points   float64 `json:"points"`
	Underdog bool    `json:"underdog"`
}

type derbyLastJSON struct {
	WeekStart time.Time         `json:"week_start"`
	WeekEnd   time.Time         `json:"week_end"`
	Winners   []derbyWinnerJSON `json:"winners"` // empty if nobody reviewed
	// Who I picked that week, if anyone, and the box it won me.
	Pick  *derbyReviewerJSON `json:"pick"`
	Won   bool               `json:"won"`
	BoxID *int64             `json:"box_id"`
}

type derbyJSON struct {
	// False when the derby is off or its first week hasn't started.
	// Everything below but first_week is empty then.
	Running   bool       `json:"running"`
	FirstWeek *time.Time `json:"first_week"`
	WeekStart *time.Time `json:"week_start"`
	WeekEnd   *time.Time `json:"week_end"`
	// When this week's results come out.
	RevealAt *time.Time `json:"reveal_at"`
	// Only participants who've shipped a project can pick, once a week.
	CanPick bool `json:"can_pick"`
	// Who can be picked. No counts: picks are blind.
	Reviewers []derbyReviewerJSON `json:"reviewers"`
	Pick      *derbyPickJSON      `json:"pick"`
	// The latest week whose results are out. Null before the first.
	Last *derbyLastJSON `json:"last"`
	// For a reviewer who's opted in: the tagline they've written, "" if they
	// haven't. Null for everyone else.
	MyTagline *string `json:"my_tagline"`
}

// derby is GET /derby: this week's derby as I see it.
// → 200 Derby.
func (a *API) derby(w http.ResponseWriter, r *http.Request) {
	out, err := a.derbyFor(r.Context(), auth.User(r.Context()), time.Now())
	if err != nil {
		respond.ServerError(w, r, err)
		return
	}
	respond.JSON(w, http.StatusOK, out)
}

func (a *API) derbyFor(ctx context.Context, user *db.User, now time.Time) (derbyJSON, error) {
	out := derbyJSON{Reviewers: []derbyReviewerJSON{}}
	settings, err := a.Queries.GetDerbySettings(ctx)
	if err != nil {
		return out, err
	}
	if settings.FirstWeek == nil {
		return out, nil
	}
	first, _ := derbyWeek(*settings.FirstWeek)
	out.FirstWeek = &first
	start, end := reviewWeek(now)
	if start.Before(first) {
		return out, nil
	}
	reveal := derbyReveal(end)
	out.Running, out.WeekStart, out.WeekEnd, out.RevealAt = true, &start, &end, &reveal
	week := weekDate(start)

	weeks, err := a.Queries.ListDerbyWeeks(ctx)
	if err != nil {
		return out, err
	}
	settled := func(date time.Time) bool {
		return slices.ContainsFunc(weeks, func(w db.DerbyWeek) bool { return w.WeekStart.Equal(date) })
	}
	// Who's an underdog this week depends on last week's winners.
	underdog := func(int64) *bool { return nil }
	if settled(week.AddDate(0, 0, -7)) {
		underdogs, err := derbyUnderdogs(ctx, a.Queries, week)
		if err != nil {
			return out, err
		}
		underdog = func(id int64) *bool { is := underdogs(id); return &is }
	}

	reviewers, err := a.Queries.ListDerbyReviewers(ctx)
	if err != nil {
		return out, err
	}
	taglines := map[int64]string{}
	for _, reviewer := range reviewers {
		taglines[reviewer.ID] = reviewer.Tagline
		if reviewer.ID == user.ID { // nobody picks themselves
			out.MyTagline = &reviewer.Tagline
			continue
		}
		out.Reviewers = append(out.Reviewers, derbyReviewer(reviewer.ID, reviewer.Name, reviewer.NameCustomized, reviewer.SlackID, reviewer.Tagline, underdog(reviewer.ID)))
	}

	pick, err := a.Queries.GetDerbyPick(ctx, db.GetDerbyPickParams{WeekStart: week, UserID: user.ID})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		if user.Role == db.UserRoleParticipant {
			if out.CanPick, err = a.Queries.HasShipped(ctx, user.ID); err != nil {
				return out, err
			}
		}
	case err != nil:
		return out, err
	default:
		standings, err := a.Queries.DerbyStandings(ctx, db.DerbyStandingsParams{Starts: start, Ends: end})
		if err != nil {
			return out, err
		}
		picked, err := a.Queries.GetUser(ctx, pick.ReviewerID)
		if err != nil {
			return out, err
		}
		// A pick who's since opted out isn't ranked: rank 0 of everyone left.
		p := derbyPickJSON{
			Reviewer: derbyReviewer(picked.ID, picked.Name, picked.NameCustomized, picked.SlackID, taglines[picked.ID], underdog(picked.ID)),
			PickedAt: pick.PickedAt, Of: len(standings),
		}
		for _, s := range standings {
			if s.ID == pick.ReviewerID {
				p.Reviews, p.Points, p.FirstReviews, p.SecondsFirstReviewed = s.Reviews, float64(s.Quarters)/4, s.FirstReviews, s.SecondsFirstReviewed
				p.Rank = derbyRank(standings, s.Quarters)
				// Standings are the most points first, so the last one ahead is the nearest.
				for _, ahead := range standings {
					if ahead.Quarters > s.Quarters {
						next := float64(ahead.Quarters) / 4
						p.NextPoints = &next
					}
				}
			}
		}
		out.Pick = &p
	}

	// The latest settled week that people picked for.
	for _, w := range weeks {
		if w.Seed {
			continue
		}
		if out.Last, err = a.derbyLast(ctx, user, w.WeekStart, taglines); err != nil {
			return out, err
		}
		break
	}
	return out, nil
}

// derbyLast is how the settled week that starts on week went, and how
// user's pick did. taglines are the ones reviewers have written, by reviewer.
func (a *API) derbyLast(ctx context.Context, user *db.User, week time.Time, taglines map[int64]string) (*derbyLastJSON, error) {
	start, end := derbyWeek(week)
	last := &derbyLastJSON{WeekStart: start, WeekEnd: end, Winners: []derbyWinnerJSON{}}
	results, err := a.Queries.ListDerbyResults(ctx, week)
	if err != nil {
		return nil, err
	}
	pick, err := a.Queries.GetDerbyPick(ctx, db.GetDerbyPickParams{WeekStart: week, UserID: user.ID})
	picked := err == nil
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	for _, result := range results {
		if result.Won {
			last.Winners = append(last.Winners, derbyWinnerJSON{result.ReviewerID, publicName(result.Name, result.NameCustomized), result.SlackID, float64(result.Quarters) / 4, result.Underdog})
		}
		if picked && pick.ReviewerID == result.ReviewerID {
			reviewer := derbyReviewer(result.ReviewerID, result.Name, result.NameCustomized, result.SlackID, taglines[result.ReviewerID], &result.Underdog)
			last.Pick = &reviewer
			last.Won = result.Won
		}
	}
	if picked && last.Pick == nil {
		// They'd opted out by the time the week was settled, so weren't ranked.
		reviewer, err := a.Queries.GetUser(ctx, pick.ReviewerID)
		if err != nil {
			return nil, err
		}
		out := derbyReviewer(reviewer.ID, reviewer.Name, reviewer.NameCustomized, reviewer.SlackID, taglines[reviewer.ID], nil)
		last.Pick = &out
	}
	if last.Won {
		box, err := a.Queries.GetDerbyBox(ctx, db.GetDerbyBoxParams{UserID: user.ID, DerbyWeek: &week})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, err
		}
		if err == nil {
			last.BoxID = &box.ID
		}
	}
	return last, nil
}

// pickDerbyReviewer is POST /derby/pick {reviewer_id}: my pick for this
// week, which can't be changed. → 200 Derby.
func (a *API) pickDerbyReviewer(w http.ResponseWriter, r *http.Request) {
	user := auth.User(r.Context())
	var body struct {
		ReviewerID int64 `json:"reviewer_id"`
	}
	if !decode(w, r, &body) {
		return
	}
	now := time.Now()
	settings, err := a.Queries.GetDerbySettings(r.Context())
	if err != nil {
		respond.ServerError(w, r, err)
		return
	}
	start, _ := reviewWeek(now)
	if settings.FirstWeek == nil || weekDate(start).Before(*settings.FirstWeek) {
		respond.Error(w, http.StatusConflict, "The review derby isn't running right now.")
		return
	}
	if user.Role != db.UserRoleParticipant {
		respond.Error(w, http.StatusForbidden, "Reviewers can't pick: they can see how everyone's doing.")
		return
	}
	if shipped, err := a.Queries.HasShipped(r.Context(), user.ID); err != nil {
		respond.ServerError(w, r, err)
		return
	} else if !shipped {
		respond.Error(w, http.StatusForbidden, "Ship a project to pick a reviewer.")
		return
	}
	if body.ReviewerID == user.ID {
		respond.Error(w, http.StatusUnprocessableEntity, "You can't pick yourself.")
		return
	}
	if ok, err := a.Queries.IsDerbyReviewer(r.Context(), body.ReviewerID); err != nil {
		respond.ServerError(w, r, err)
		return
	} else if !ok {
		respond.Error(w, http.StatusUnprocessableEntity, "That reviewer isn't in the derby.")
		return
	}
	_, err = a.Queries.CreateDerbyPick(r.Context(), db.CreateDerbyPickParams{
		WeekStart: weekDate(start), UserID: user.ID, ReviewerID: body.ReviewerID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		respond.Error(w, http.StatusConflict, "You've already picked a reviewer this week.")
		return
	}
	if err != nil {
		respond.ServerError(w, r, err)
		return
	}
	out, err := a.derbyFor(r.Context(), user, now)
	if err != nil {
		respond.ServerError(w, r, err)
		return
	}
	respond.JSON(w, http.StatusOK, out)
}

// setDerbyTagline is PUT /derby/tagline {tagline}: the line under an
// opted-in reviewer's own name where people pick. "" goes back to a stock
// one. → 200 Derby.
func (a *API) setDerbyTagline(w http.ResponseWriter, r *http.Request) {
	user := auth.User(r.Context())
	var body struct {
		Tagline string `json:"tagline"`
	}
	if !decode(w, r, &body) {
		return
	}
	tagline := strings.Join(strings.Fields(body.Tagline), " ")
	if utf8.RuneCountInString(tagline) > derbyTaglineMax {
		respond.Error(w, http.StatusUnprocessableEntity, "Keep your tagline to "+strconv.Itoa(derbyTaglineMax)+" characters.")
		return
	}
	n, err := a.Queries.SetDerbyTagline(r.Context(), db.SetDerbyTaglineParams{UserID: user.ID, Tagline: tagline})
	if err != nil {
		respond.ServerError(w, r, err)
		return
	}
	if n == 0 {
		respond.Error(w, http.StatusForbidden, "Only reviewers who are in the derby have a tagline.")
		return
	}
	out, err := a.derbyFor(r.Context(), user, time.Now())
	if err != nil {
		respond.ServerError(w, r, err)
		return
	}
	respond.JSON(w, http.StatusOK, out)
}

type derbySettingsJSON struct {
	// The Monday the first derby week starts, YYYY-MM-DD. Null is off.
	FirstWeek         *string `json:"first_week"`
	BoxTypeID         *int64  `json:"box_type_id"`
	UnderdogBoxTypeID *int64  `json:"underdog_box_type_id"`
	// The reviewers who've opted in.
	Reviewers []derbyOptInJSON `json:"reviewers"`
}

type derbyOptInJSON struct {
	ID        int64     `json:"id"`
	Name      string    `json:"name"`
	OptedInAt time.Time `json:"opted_in_at"`
}

// adminDerby is GET /admin/derby. → 200 DerbySettings.
func (a *API) adminDerby(w http.ResponseWriter, r *http.Request) {
	settings, err := a.Queries.GetDerbySettings(r.Context())
	if err != nil {
		respond.ServerError(w, r, err)
		return
	}
	reviewers, err := a.Queries.ListDerbyReviewers(r.Context())
	if err != nil {
		respond.ServerError(w, r, err)
		return
	}
	out := derbySettingsJSON{BoxTypeID: settings.BoxTypeID, UnderdogBoxTypeID: settings.UnderdogBoxTypeID, Reviewers: []derbyOptInJSON{}}
	if settings.FirstWeek != nil {
		day := settings.FirstWeek.Format(time.DateOnly)
		out.FirstWeek = &day
	}
	for _, reviewer := range reviewers {
		out.Reviewers = append(out.Reviewers, derbyOptInJSON{reviewer.ID, reviewer.Name, reviewer.OptedInAt})
	}
	respond.JSON(w, http.StatusOK, out)
}

// adminSetDerby is PUT /admin/derby {first_week, box_type_id,
// underdog_box_type_id, reviewer_ids}: all of the settings, and everyone
// who's opted in. Once a week is settled the first week can be cleared, to
// stop the derby, but not moved. → 200 DerbySettings.
func (a *API) adminSetDerby(w http.ResponseWriter, r *http.Request) {
	var body struct {
		FirstWeek         *string `json:"first_week"`
		BoxTypeID         *int64  `json:"box_type_id"`
		UnderdogBoxTypeID *int64  `json:"underdog_box_type_id"`
		ReviewerIDs       []int64 `json:"reviewer_ids"`
	}
	if !decode(w, r, &body) {
		return
	}
	ctx := r.Context()
	params := db.UpdateDerbySettingsParams{BoxTypeID: body.BoxTypeID, UnderdogBoxTypeID: body.UnderdogBoxTypeID}
	if body.FirstWeek != nil {
		day, err := time.Parse(time.DateOnly, *body.FirstWeek)
		if err != nil || day.Weekday() != time.Monday {
			respond.Error(w, http.StatusUnprocessableEntity, "first_week has to be a Monday, like 2026-12-14.")
			return
		}
		if body.BoxTypeID == nil || body.UnderdogBoxTypeID == nil {
			respond.Error(w, http.StatusUnprocessableEntity, "The derby needs both of its boxes before it can start.")
			return
		}
		params.FirstWeek = &day
	}
	for _, id := range []*int64{body.BoxTypeID, body.UnderdogBoxTypeID} {
		if id == nil {
			continue
		}
		if _, err := a.Queries.GetBoxType(ctx, *id); errors.Is(err, pgx.ErrNoRows) {
			respond.Error(w, http.StatusUnprocessableEntity, "That box type doesn't exist.")
			return
		} else if err != nil {
			respond.ServerError(w, r, err)
			return
		}
	}
	// Never nil: that would be a null array, which removes nobody.
	reviewerIDs := slices.Compact(append([]int64{}, slices.Sorted(slices.Values(body.ReviewerIDs))...))
	if n, err := a.Queries.CountDerbyCandidates(ctx, reviewerIDs); err != nil {
		respond.ServerError(w, r, err)
		return
	} else if int(n) != len(reviewerIDs) {
		respond.Error(w, http.StatusUnprocessableEntity, "Every reviewer has to be someone who isn't a superadmin: they're not in the derby.")
		return
	}

	tx, err := a.Pool.Begin(ctx)
	if err != nil {
		respond.ServerError(w, r, err)
		return
	}
	defer tx.Rollback(ctx)
	q := a.Queries.WithTx(tx)
	current, err := q.GetDerbySettings(ctx)
	if err != nil {
		respond.ServerError(w, r, err)
		return
	}
	weeks, err := q.ListDerbyWeeks(ctx)
	if err != nil {
		respond.ServerError(w, r, err)
		return
	}
	if len(weeks) > 0 && params.FirstWeek != nil && (current.FirstWeek == nil || !current.FirstWeek.Equal(*params.FirstWeek)) {
		// The settled weeks say when it started: the oldest is the seed week.
		started := weeks[len(weeks)-1].WeekStart.AddDate(0, 0, 7)
		if !started.Equal(*params.FirstWeek) {
			respond.Error(w, http.StatusConflict, "The derby started on "+started.Format(time.DateOnly)+", and its first week can't be moved now.")
			return
		}
	}
	if _, err := q.UpdateDerbySettings(ctx, params); err != nil {
		respond.ServerError(w, r, err)
		return
	}
	if err := q.RemoveDerbyReviewersExcept(ctx, reviewerIDs); err != nil {
		respond.ServerError(w, r, err)
		return
	}
	if err := q.AddDerbyReviewers(ctx, reviewerIDs); err != nil {
		respond.ServerError(w, r, err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		respond.ServerError(w, r, err)
		return
	}
	a.adminDerby(w, r)
}
