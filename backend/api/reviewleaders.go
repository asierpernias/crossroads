package api

// The top reviewers: every Sunday and Wednesday at noon Eastern, Tickets,
// Please posts the three who reviewed the most in the 7 days before to
// ReviewChannel, @ing them. Reviews are counted as the dashboard counts them
// (a soft reject is a quarter of a review, a final check half of one, redos
// don't count), but over the
// last 7 days rather than the dashboard's Monday-to-Sunday week.
//
// review_leader_posts keeps each one to a single post, however many
// backends are running. One that couldn't go out within a day of when it
// was due is skipped rather than posted late.

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/scherepi/crossroads-backend/db"
	"github.com/scherepi/crossroads-backend/slack"
)

const (
	reviewLeadersShown = 3
	// When the post goes out, Eastern time, on reviewLeadersDays.
	reviewLeadersHour = 12
	// How long after it was due a post can still go out.
	reviewLeadersFreshFor = 24 * time.Hour
)

var (
	reviewLeadersDays = []time.Weekday{time.Sunday, time.Wednesday}
	reviewMedals      = [reviewLeadersShown]string{":first_place_medal:", ":second_place_medal:", ":third_place_medal:"}
)

// lastReviewLeadersDue is the latest time at or before now that a post was
// due.
func lastReviewLeadersDue(now time.Time) time.Time {
	local := now.In(reviewZone)
	for back := 0; ; back++ {
		due := time.Date(local.Year(), local.Month(), local.Day()-back, reviewLeadersHour, 0, 0, 0, reviewZone)
		if !due.After(now) && slices.Contains(reviewLeadersDays, due.Weekday()) {
			return due
		}
	}
}

// RunReviewLeaders posts the top reviewers when they're due, checking every
// interval until ctx is done.
func (a *API) RunReviewLeaders(ctx context.Context, interval time.Duration) {
	for {
		if err := a.PostReviewLeaders(ctx, time.Now()); err != nil {
			log.Printf("posting the top reviewers: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(interval):
		}
	}
}

// PostReviewLeaders posts the top reviewers of the 7 days before the latest
// time one was due, unless that's been done, it's more than a day late, or
// nobody reviewed.
func (a *API) PostReviewLeaders(ctx context.Context, now time.Time) error {
	if a.Slack == nil || a.ReviewChannel == "" {
		return nil
	}
	due := lastReviewLeadersDue(now)
	if now.Sub(due) > reviewLeadersFreshFor {
		return nil
	}
	rows, err := a.Queries.ReviewerStats(ctx, db.ReviewerStatsParams{Starts: due.AddDate(0, 0, -7), Ends: due})
	if err != nil {
		return err
	}
	text := a.reviewLeadersText(rows)
	if text == "" {
		return nil
	}
	if _, err := a.Queries.ClaimReviewLeadersPost(ctx, due); errors.Is(err, pgx.ErrNoRows) {
		return nil // posted already, or being posted
	} else if err != nil {
		return err
	}
	// If this fails the claim stays unposted, and a later pass takes it again.
	channel, ts, err := a.Slack.Post(ctx, slack.Message{Channel: a.ReviewChannel, Text: text, Username: dmName})
	if err != nil {
		return err
	}
	return a.Queries.MarkReviewLeadersPosted(ctx, db.MarkReviewLeadersPostedParams{DueAt: due, ChannelID: &channel, MessageTs: &ts})
}

// reviewLeadersText is the post, or "" when nobody made a review that
// counts.
func (a *API) reviewLeadersText(rows []db.ReviewerStatsRow) string {
	leaders := byPoints(leadersFrom(rows))
	slackIDs := map[int64]string{}
	for _, r := range rows {
		if r.SlackID != nil {
			slackIDs[r.ID] = *r.SlackID
		}
	}
	var reviewers int
	var points float64
	for _, l := range leaders {
		if l.Points > 0 {
			reviewers++
			points += l.Points
		}
	}
	if reviewers == 0 {
		return ""
	}

	var b strings.Builder
	b.WriteString(":trophy: *Top reviewers of the last 7 days*")
	for i, l := range leaders[:min(reviewLeadersShown, reviewers)] {
		// Someone without a Slack ID can't be @ed, so they're named.
		who := "*" + slackEscape(l.Name) + "*"
		if id := slackIDs[l.ID]; id != "" {
			who = "<@" + id + ">"
		}
		fmt.Fprintf(&b, "\n%s %s with %s", reviewMedals[i], who, reviewsText(l.Points))
	}
	fmt.Fprintf(&b, "\n\nThanks to all %d reviewer%s for %s!", reviewers, plural(reviewers), reviewsText(points))
	return b.String()
}

// reviewsText counts reviews as the dashboard does, where a soft reject is
// a quarter of one: "1 review", "12 reviews", "2¼ reviews", "¾ reviews".
func reviewsText(points float64) string {
	quarters := int(math.Round(points * 4))
	whole, part := quarters/4, [4]string{"", "¼", "½", "¾"}[quarters%4]
	n := strconv.Itoa(whole) + part
	if whole == 0 && part != "" {
		n = part
	}
	if quarters == 4 {
		return "1 review"
	}
	return n + " reviews"
}
