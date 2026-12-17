-- The review derby (api/derby.go).

-- name: GetDerbySettings :one
select * from derby_settings;

-- name: UpdateDerbySettings :one
update derby_settings set
    first_week = sqlc.narg(first_week),
    box_type_id = sqlc.narg(box_type_id),
    underdog_box_type_id = sqlc.narg(underdog_box_type_id)
returning *;

-- name: ListDerbyReviewers :many
-- The reviewers who can be picked, by name.
select users.id, users.name, users.name_customized, users.slack_id, cr.opted_in_at, cr.tagline
from derby_reviewers cr
join users on users.id = cr.user_id
where users.role <> 'superadmin'
order by users.name, users.id;

-- name: IsDerbyReviewer :one
select exists (
    select 1 from derby_reviewers cr
    join users on users.id = cr.user_id
    where cr.user_id = $1 and users.role <> 'superadmin'
);

-- name: SetDerbyTagline :execrows
-- A reviewer's own tagline. No rows means they haven't opted in.
update derby_reviewers set tagline = sqlc.arg(tagline)
where user_id = sqlc.arg(user_id) and exists (select 1 from users where users.id = derby_reviewers.user_id and users.role <> 'superadmin');

-- name: RemoveDerbyReviewersExcept :exec
delete from derby_reviewers where user_id <> all(sqlc.arg(user_ids)::bigint[]);

-- name: AddDerbyReviewers :exec
-- Opts in those of user_ids who aren't yet. Whoever already is keeps the
-- time they opted in.
insert into derby_reviewers (user_id)
select unnest(sqlc.arg(user_ids)::bigint[])
on conflict (user_id) do nothing;

-- name: CountDerbyCandidates :one
-- How many of user_ids are people who can be opted in: superadmins can't.
select count(*) from users where id = any(sqlc.arg(user_ids)::bigint[]) and role <> 'superadmin';

-- name: HasShipped :one
-- Whether this person has ever shipped a project.
select exists (
    select 1 from submissions
    join projects on projects.id = submissions.project_id
    where projects.user_id = $1
);

-- name: DerbyStandings :many
-- Every opted-in reviewer's reviews in [starts, ends), the most first. It
-- counts as the dashboard does (ReviewerStats' quarters: a soft reject is a
-- quarter of a review, a final check half of one, and redos don't count), except that a first review
-- that was later sent back doesn't count at all. Reviewers without any are
-- listed with zeroes.
select
    users.id, users.name, users.name_customized,
    count(d.id)::bigint as reviews,
    count(d.id) filter (where d.stage = 'pending')::bigint as first_reviews,
    coalesce(sum(submissions.new_seconds) filter (where d.stage = 'pending'), 0)::bigint as seconds_first_reviewed,
    coalesce(sum(case when d.kind = 'rejection' and (not d.blocks_resubmit or (c.verdict is not null and c.verdict <> 'upheld')) then 1
        when d.stage in ('fraud_check', 'awaiting_hq') and d.created_at >= (select final_checks_half_from from review_settings) then 2 else 4 end)
        filter (where not d.redo), 0)::bigint as quarters
from derby_reviewers cr
join users on users.id = cr.user_id and users.role <> 'superadmin'
left join ship_events d on d.actor_id = users.id
    and d.kind in ('approval', 'rejection', 'fraud_pass', 'final_approval', 'sent_back')
    and d.created_at >= sqlc.arg(starts) and d.created_at < sqlc.arg(ends)
    and not (d.stage = 'pending' and exists (
        select 1 from ship_events later
        where later.submission_id = d.submission_id and later.kind = 'sent_back' and later.id > d.id
    ))
left join submissions on submissions.id = d.submission_id
left join hard_reject_checks c on c.ship_event_id = d.id
group by users.id
order by quarters desc, users.name, users.id;

-- name: GetDerbyPick :one
select * from derby_picks where week_start = $1 and user_id = $2;

-- name: CreateDerbyPick :one
-- No row means they've already picked this week.
insert into derby_picks (week_start, user_id, reviewer_id) values ($1, $2, $3)
on conflict (week_start, user_id) do nothing
returning *;

-- name: ListDerbyWeeks :many
-- The settled weeks, the latest first.
select * from derby_weeks order by week_start desc;

-- name: ClaimDerbyWeek :one
-- Starts settling a week. No row means it's settled already.
insert into derby_weeks (week_start, seed) values ($1, $2)
on conflict (week_start) do nothing
returning *;

-- name: DerbyWinnersBetween :many
-- The reviewers who won a week in [starts, ends).
select distinct reviewer_id from derby_results
where won and week_start >= sqlc.arg(starts)::date and week_start < sqlc.arg(ends)::date;

-- name: AddDerbyResult :exec
insert into derby_results (week_start, reviewer_id, quarters, rank, won, underdog)
values ($1, $2, $3, $4, $5, $6);

-- name: ListDerbyResults :many
-- A settled week's results, the winners first.
select r.*, users.name, users.name_customized, users.slack_id
from derby_results r
join users on users.id = r.reviewer_id
where r.week_start = $1
order by r.rank, users.name, users.id;

-- name: GrantDerbyBoxes :many
-- A box for everyone who picked a winner of a settled week: the underdog
-- box if their pick was one.
insert into boxes (user_id, box_type_id, derby_week)
select p.user_id,
    case when r.underdog then sqlc.arg(underdog_box_type_id)::bigint else sqlc.arg(box_type_id)::bigint end,
    p.week_start
from derby_picks p
join derby_results r on r.week_start = p.week_start and r.reviewer_id = p.reviewer_id
where p.week_start = sqlc.arg(week_start) and r.won
on conflict (user_id, derby_week) where derby_week is not null do nothing
returning *;

-- name: GetDerbyBox :one
-- The box someone won in a week.
select * from boxes where user_id = $1 and derby_week = $2;
