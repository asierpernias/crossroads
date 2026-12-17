-- +goose Up
-- A final check (a decision on a ship at the fraud check or HQ sign-off)
-- counts as half a review, and is paid as half of one, from when this runs.
-- Final checks made before then stay full reviews, so no finished period's
-- count or pay changes. A soft reject at a final check is still a quarter.
-- 00073, not 00070: main has 00070 and 00071, and an open pull request 00072.
alter table review_settings add column final_checks_half_from timestamptz not null default now();

-- +goose Down
alter table review_settings drop column final_checks_half_from;
