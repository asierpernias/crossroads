-- +goose Up

-- Digital items: games, software licences and the like, sent by email, so
-- they take no shipping address. Otherwise they're sold like physical items.
alter type shop_item_kind add value if not exists 'digital';

-- +goose Down

-- Postgres can't drop a value from an enum. Items can't stay digital
-- without it, though, so they go back to being physical.
update shop_items set kind = 'physical' where kind::text = 'digital';
