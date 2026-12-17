-- +goose Up

-- Stipends are grants: money for a person, sent as an HCB card grant
-- (api/hcbgrants.go). Each stipend item becomes a grant whose piece is the
-- whole stipend, at the price it had, so it keeps its price and value and
-- people can stack them. A grant without grant_cents_per_hour costs its
-- price a piece instead of being priced by the hour (api/shop.go grantPrice).
alter table shop_items drop constraint shop_items_grant_fields;

-- Their orders say what they're worth, as grant orders do, so they can go out
-- through HCB. Stipend orders are always one piece.
update orders set grant_cents = shop_items.stipend_cents
from shop_items
where shop_items.id = orders.shop_item_id and shop_items.kind = 'stipend';

-- Grants have no per-person limit (stock caps the budget) and no discounts.
update shop_items set
    kind = 'grant', grant_cents = stipend_cents, grant_cents_per_hour = null, stipend_cents = null,
    max_per_user = null, discount_percent = null, discount_ends_at = null
where kind = 'stipend';

alter table shop_items add constraint shop_items_grant_fields
    check ((kind = 'grant') = (grant_cents is not null) and (grant_cents_per_hour is null or kind = 'grant'));

-- Their pending orders can now be sent automatically. One may already have
-- been paid some other way, so automatic sending goes off until an admin has
-- looked.
update hcb_settings set auto_send = false, updated_at = now(),
    auto_send_stopped = 'Stipends are grants now, so pending stipend orders would be sent too. Check none was already paid some other way, then switch it back on.'
where auto_send;

-- +goose Down

alter table shop_items drop constraint shop_items_grant_fields;
-- The grants without a rate were stipends. Limits and discounts don't come
-- back.
update orders set grant_cents = null
from shop_items
where shop_items.id = orders.shop_item_id and shop_items.kind = 'grant' and shop_items.grant_cents_per_hour is null;
update shop_items set kind = 'stipend', stipend_cents = grant_cents, grant_cents = null
where kind = 'grant' and grant_cents_per_hour is null;
alter table shop_items add constraint shop_items_grant_fields
    check ((kind = 'grant') = (grant_cents is not null and grant_cents_per_hour is not null));
