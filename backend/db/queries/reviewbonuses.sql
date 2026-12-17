-- Reviewer bonuses (api/reviewbonuses.go).

-- name: ReviewPointsByDay :many
-- Each reviewer's reviews on each Eastern day in [starts, ends), in
-- quarters (as ReviewPointsUpTo counts them). Everyone's, or one reviewer's.
select e.actor_id::bigint as reviewer_id,
    ((e.created_at at time zone 'America/New_York')::date)::text as day,
    sum(case when e.kind = 'rejection' and (not e.blocks_resubmit or (c.verdict is not null and c.verdict <> 'upheld')) then 1
        when e.stage in ('fraud_check', 'awaiting_hq') and e.created_at >= (select final_checks_half_from from review_settings) then 2 else 4 end)::bigint as quarters
from ship_events e
left join hard_reject_checks c on c.ship_event_id = e.id
where e.kind in ('approval', 'rejection', 'fraud_pass', 'final_approval', 'sent_back')
    and not e.redo and e.actor_id is not null
    and e.created_at >= sqlc.arg(starts) and e.created_at < sqlc.arg(ends)
    and (sqlc.narg(reviewer_id)::bigint is null or e.actor_id = sqlc.narg(reviewer_id))
group by 1, 2
order by 1, 2;

-- name: ListReviewBonuses :many
select * from review_bonuses
where period >= sqlc.arg(since)
    and (sqlc.narg(reviewer_id)::bigint is null or reviewer_id = sqlc.narg(reviewer_id))
order by period, id;

-- name: HasReviewBonus :one
select exists (select 1 from review_bonuses where reviewer_id = $1 and kind = $2 and period = $3)::boolean;

-- name: CreateReviewBonus :one
insert into review_bonuses (reviewer_id, kind, period, tickets, ledger_id)
values ($1, $2, $3, $4, $5)
returning *;

-- name: CountLeadReviews :one
-- How many of a reviewer's reviews in [starts, ends) earned the multiplier.
select count(*)::bigint from review_pay p
join ship_events e on e.id = p.ship_event_id
where p.reviewer_id = $1 and p.lead and e.created_at >= sqlc.arg(starts) and e.created_at < sqlc.arg(ends);
