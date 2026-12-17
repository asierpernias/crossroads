-- name: ListReviewsForPay :many
-- Every review (what GET /review/stats counts, except redos: a reviewer
-- changing a review that was sent back to them was already paid for it),
-- with what reviewer pay needs to work out its worth (api/compensation.go):
-- the Eastern day, whether it's a hard reject and what its check said, and
-- whether it's been paid or is on an open invoice. Each reviewer's oldest
-- first. Everyone's, or one reviewer's.
select e.id, e.actor_id::bigint as reviewer_id, e.kind, e.blocks_resubmit, e.created_at, e.submission_id,
    ((e.created_at at time zone 'America/New_York')::date)::text as day,
    c.verdict as check_verdict,
    (c.ship_event_id is not null)::boolean as checked,
    pe.payment_id as paid_by_payment,
    coalesce(pe.amount, rp.rate) as paid_amount, -- per review; a flat-rate payment's rate; null for the trial's
    rp.currency as paid_currency,
    coalesce(rp.trial, false)::boolean as paid_in_trial,
    coalesce(open_invoice.invoice_id, 0)::bigint as invoice_id, -- 0: on none
    coalesce(open_invoice.cents, 0)::integer as invoice_cents,
    -- Its pay as fixed when it was made (review_pay); null if it hasn't
    -- been yet, when it's priced by the rates now.
    rp_fixed.full_tickets, rp_fixed.full_cents, rp_fixed.soft_tickets, rp_fixed.soft_cents,
    -- A final check, paid as half a review: a decision at the fraud check or
    -- HQ sign-off made since review_settings' final_checks_half_from.
    (e.stage in ('fraud_check', 'awaiting_hq') and e.created_at >= (select final_checks_half_from from review_settings))::boolean as final_check,
    coalesce(rp_fixed.multiplier_pct, 100)::integer as multiplier_pct,
    coalesce(rp_fixed.lead, false)::boolean as lead
from ship_events e
left join hard_reject_checks c on c.ship_event_id = e.id
left join review_pay rp_fixed on rp_fixed.ship_event_id = e.id
left join review_payment_events pe on pe.ship_event_id = e.id
left join review_payments rp on rp.id = pe.payment_id
left join lateral (
    select ie.invoice_id, ie.cents from review_invoice_events ie
    join review_invoices i on i.id = ie.invoice_id
    where ie.ship_event_id = e.id and i.canceled_at is null and i.payment_id is null
    limit 1
) open_invoice on true
where e.kind in ('approval', 'rejection', 'fraud_pass', 'final_approval', 'sent_back')
    and not e.redo
    and e.actor_id is not null
    and (sqlc.narg(reviewer_id)::bigint is null or e.actor_id = sqlc.narg(reviewer_id))
order by e.actor_id, e.created_at, e.id;

-- name: ListTrialReviews :many
-- A reviewer's first 10 reviews, for an admin to look over.
select e.id, e.kind, e.blocks_resubmit, e.created_at, e.submission_id, projects.name as project_name
from ship_events e
join submissions on submissions.id = e.submission_id
join projects on projects.id = submissions.project_id
where e.actor_id = $1
    and e.kind in ('approval', 'rejection', 'fraud_pass', 'final_approval', 'sent_back')
    and not e.redo
order by e.created_at, e.id
limit 10;

-- name: ListReviewersForPay :many
-- Everyone who has made a review, and what they've been paid for them: in
-- tickets, and in US cents.
select users.id, users.name, users.slack_id,
    coalesce((select sum(rp.amount) from review_payments rp where rp.reviewer_id = users.id and rp.currency = 'tickets'), 0)::bigint as paid_tickets,
    coalesce((select sum(rp.amount) from review_payments rp where rp.reviewer_id = users.id and rp.currency = 'usd'), 0)::bigint as paid_cents
from users
where exists (
    select 1 from ship_events e
    where e.actor_id = users.id and e.kind in ('approval', 'rejection', 'fraud_pass', 'final_approval', 'sent_back')
        and not e.redo
)
order by lower(users.name), users.id;

-- name: PaidToReviewer :one
-- What a reviewer has been paid for reviews: in tickets, and in US cents.
select
    coalesce(sum(amount) filter (where currency = 'tickets'), 0)::bigint as tickets,
    coalesce(sum(amount) filter (where currency = 'usd'), 0)::bigint as cents
from review_payments where reviewer_id = $1;

-- name: ListReviewPayments :many
select sqlc.embed(review_payments), reviewer.name as reviewer_name, coalesce(payer.name, '')::text as paid_by_name
from review_payments
join users reviewer on reviewer.id = review_payments.reviewer_id
left join users payer on payer.id = review_payments.paid_by
where review_payments.currency = any(sqlc.arg(currencies)::text[])
order by review_payments.id desc
limit 100;

-- name: CreateReviewPayment :one
insert into review_payments (reviewer_id, paid_by, currency, reviews, rate, amount, ledger_id, note, trial)
values ($1, $2, $3, $4, $5, $6, $7, $8, $9)
returning *;

-- name: MarkReviewsPaid :execrows
-- amounts lines up with event_ids; a null amount (the trial's) is fine.
insert into review_payment_events (ship_event_id, payment_id, amount)
select unnest(sqlc.arg(event_ids)::bigint[]), sqlc.arg(payment_id)::bigint, unnest(sqlc.arg(amounts)::int[]);

-- name: GetPayProfile :one
select * from reviewer_pay_profiles where user_id = $1;

-- name: ListPayProfiles :many
select * from reviewer_pay_profiles;

-- name: SetPayMethod :one
insert into reviewer_pay_profiles (user_id, method) values ($1, $2)
on conflict (user_id) do update set method = excluded.method, updated_at = now()
returning *;

-- name: SetUSDEnabled :one
insert into reviewer_pay_profiles (user_id, usd_enabled) values ($1, $2)
on conflict (user_id) do update set usd_enabled = excluded.usd_enabled, updated_at = now()
returning *;

-- name: PassTrial :one
insert into reviewer_pay_profiles (user_id, trial_passed_at, trial_passed_by) values ($1, now(), $2)
on conflict (user_id) do update set trial_passed_at = coalesce(reviewer_pay_profiles.trial_passed_at, now()),
    trial_passed_by = coalesce(reviewer_pay_profiles.trial_passed_by, excluded.trial_passed_by), updated_at = now()
returning *;

-- name: ListCrunchPeriods :many
select * from review_crunch_periods order by starts_at desc, id desc;

-- name: CreateCrunchPeriod :one
insert into review_crunch_periods (name, starts_at, ends_at, tickets_per_review, cents_per_review, created_by)
values ($1, $2, $3, $4, $5, $6)
returning *;

-- name: UpdateCrunchPeriod :one
update review_crunch_periods
set name = $2, starts_at = $3, ends_at = $4, tickets_per_review = $5, cents_per_review = $6
where id = $1
returning *;

-- name: DeleteCrunchPeriod :execrows
delete from review_crunch_periods where id = $1;

-- name: CreateReviewInvoice :one
insert into review_invoices (reviewer_id, cents, reviews, first_day, last_day)
values ($1, $2, $3, $4, $5)
returning *;

-- name: AddReviewInvoiceEvents :execrows
insert into review_invoice_events (invoice_id, ship_event_id, cents, soft_reject)
select sqlc.arg(invoice_id)::bigint, unnest(sqlc.arg(event_ids)::bigint[]), unnest(sqlc.arg(cents)::int[]), unnest(sqlc.arg(soft)::boolean[]);

-- name: ListReviewInvoices :many
-- Invoices, the newest first: one reviewer's, or everyone's.
select sqlc.embed(review_invoices), reviewer.name as reviewer_name
from review_invoices
join users reviewer on reviewer.id = review_invoices.reviewer_id
where sqlc.narg(reviewer_id)::bigint is null or review_invoices.reviewer_id = sqlc.narg(reviewer_id)
order by review_invoices.id desc
limit 200;

-- name: GetReviewInvoice :one
select sqlc.embed(review_invoices), reviewer.name as reviewer_name, reviewer.email as reviewer_email, reviewer.slack_id as reviewer_slack_id
from review_invoices
join users reviewer on reviewer.id = review_invoices.reviewer_id
where review_invoices.id = $1;

-- name: LockReviewInvoice :one
select * from review_invoices where id = $1 for update;

-- name: ListReviewInvoiceLines :many
-- An invoice's reviews by Eastern day and rate: one line each.
-- Lead: at the week's leader's multiplier. Crunch: at a crunch period's rate.
-- Final check: paid as half a review (ListReviewsForPay's final_check).
select ((e.created_at at time zone 'America/New_York')::date)::text as day,
    ie.soft_reject, coalesce(p.lead, false)::boolean as lead, coalesce(p.full_cents > 60, ie.cents > 60)::boolean as crunch,
    (not ie.soft_reject and e.stage in ('fraud_check', 'awaiting_hq') and e.created_at >= (select final_checks_half_from from review_settings))::boolean as final_check,
    ie.cents, count(*)::bigint as reviews
from review_invoice_events ie
join ship_events e on e.id = ie.ship_event_id
left join review_pay p on p.ship_event_id = ie.ship_event_id
where ie.invoice_id = $1
group by day, ie.soft_reject, 3, 4, 5, ie.cents
order by day, ie.soft_reject, 5, 3, 4, ie.cents;

-- name: ListReviewInvoiceEvents :many
select ship_event_id, cents from review_invoice_events where invoice_id = $1 order by ship_event_id;

-- name: CancelReviewInvoice :one
update review_invoices set canceled_at = now(), canceled_by = $2
where id = $1 and canceled_at is null and payment_id is null
returning *;

-- name: MarkReviewInvoicePaid :one
update review_invoices set payment_id = $2
where id = $1 and canceled_at is null and payment_id is null
returning *;

-- name: SetAutoPayReviewTickets :one
update review_settings set auto_pay_review_tickets = $1, auto_pay_review_tickets_by = $2 returning *;

-- name: LockReviewPricing :exec
-- One review priced at a time, so two made at once can't both see
-- themselves in the lead.
select pg_advisory_xact_lock(7210048);

-- name: CreateReviewPay :exec
insert into review_pay (ship_event_id, reviewer_id, full_tickets, full_cents, soft_tickets, soft_cents, multiplier_pct, lead)
values ($1, $2, $3, $4, $5, $6, $7, $8)
on conflict (ship_event_id) do nothing;

-- name: ListUnpricedReviews :many
-- Reviews without a review_pay row, oldest first. There shouldn't be any:
-- every decision prices itself.
select e.* from ship_events e
where e.kind in ('approval', 'rejection', 'fraud_pass', 'final_approval', 'sent_back')
    and not e.redo and e.actor_id is not null
    and not exists (select 1 from review_pay p where p.ship_event_id = e.id)
order by e.created_at, e.id
limit 1000;

-- name: ListRepriceableReviews :many
-- Reviews made in [starts, ends) that aren't paid or on an invoice: the
-- ones a crunch period changing there reprices.
select p.ship_event_id, e.created_at
from review_pay p
join ship_events e on e.id = p.ship_event_id
where e.created_at >= sqlc.arg(starts) and e.created_at < sqlc.arg(ends)
    and not exists (select 1 from review_payment_events pe where pe.ship_event_id = p.ship_event_id)
    and not exists (
        select 1 from review_invoice_events ie join review_invoices i on i.id = ie.invoice_id
        where ie.ship_event_id = p.ship_event_id and i.canceled_at is null
    );

-- name: SetReviewPayRates :exec
update review_pay set full_tickets = $2, full_cents = $3, soft_tickets = $4, soft_cents = $5, priced_at = now()
where ship_event_id = $1;

-- name: ReviewPointsUpTo :many
-- Each reviewer's reviews from starts up to and including the review
-- (upto_at, upto_id), in quarters: a soft reject (a hard one its check
-- softened included) is 1, a final check (a decision at the fraud check or
-- HQ sign-off, since review_settings' final_checks_half_from) 2, anything
-- else 4. Redos don't count.
select e.actor_id::bigint as reviewer_id,
    sum(case when e.kind = 'rejection' and (not e.blocks_resubmit or (c.verdict is not null and c.verdict <> 'upheld')) then 1
        when e.stage in ('fraud_check', 'awaiting_hq') and e.created_at >= (select final_checks_half_from from review_settings) then 2 else 4 end)::bigint as quarters
from ship_events e
left join hard_reject_checks c on c.ship_event_id = e.id
where e.kind in ('approval', 'rejection', 'fraud_pass', 'final_approval', 'sent_back')
    and not e.redo and e.actor_id is not null
    and e.created_at >= sqlc.arg(starts)
    and (e.created_at, e.id) <= (sqlc.arg(upto_at)::timestamptz, sqlc.arg(upto_id)::bigint)
group by e.actor_id;
