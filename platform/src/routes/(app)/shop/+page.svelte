<script module>
	// Out here so leaving the shop and coming back doesn't let Jollibee be bought again.
	let jolted = $state(false);
</script>

<script>
	import { onMount } from 'svelte';
	import { goto } from '$app/navigation';
	import { page } from '$app/state';
	import { api, get, peek } from '#lib/api.js';
	import { session, refresh } from '#lib/session.svelte.js';
	import { CATEGORIES, stampHours, homeCountry } from '#lib/format.js';
	import Station from '#lib/Station.svelte';
	import StampIcon from '#lib/StampIcon.svelte';
	import ShopCar from '#lib/cars/ShopCar.svelte';
	import ShopLadder, { hasLadder } from '#lib/cars/ShopLadder.svelte';
	import CouponLayer from '#lib/CouponLayer.svelte';
	import CouponSpot from '#lib/CouponSpot.svelte';
	import { Coupons, takesCoupons, couponPrice } from '#lib/coupons.svelte.js';

	let items = $state(peek('/shop/items') ?? []);
	// Wide enough for the batches and the price lock to ride in the ticket car;
	// narrower, they sit on the page under the train (see ShopLadder).
	let innerWidth = $state(1440);
	const wide = $derived(innerWidth > 960);
	let error = $state('');
	let message = $state(null); // { tone, text, verify? }
	let buying = $state(null);
	// The buy popup: which item, and (for physical items) a different address if they want one.
	let dialog;
	let pending = $state(null); // the item being bought; a grant's has pieces and the price of them
	let pieces = $state({}); // grant id -> pieces chosen
	let other = $state(null); // null = ship to the Hack Club address
	let dialogError = $state('');
	const blank = () => ({ name: '', line_1: '', line_2: '', city: '', state: '', postal_code: '', country: '' });
	const ADDRESS_FIELDS = [['name', 'Name'], ['line_1', 'Address line 1'], ['line_2', 'Address line 2 (optional)'], ['city', 'City'], ['state', 'State / region'], ['postal_code', 'Postal code'], ['country', 'Country']];

	async function load() {
		try {
			items = await get('/shop/items');
			for (const g of items.filter((i) => i.kind === 'grant')) pieces[g.id] ??= 1;
		} catch (e) {
			error = e.message;
		}
	}
	onMount(load);
	// Discount stamps stuck on items change what they cost, so sticking one reloads them.
	const coupons = new Coupons(load);
	onMount(() => coupons.load());

	// The ticket is the point of the shop, so it gets its own card first, with
	// the price lock for it.
	const ticket = $derived(items.find((i) => i.kind === 'ticket'));
	const lock = $derived(items.find((i) => i.kind === 'price_lock'));
	// Everything else, in the order the API gives: by each item's position (most wanted first).
	const others = $derived(items.filter((i) => i.kind !== 'ticket' && i.kind !== 'price_lock'));
	const rate = $derived(session.me.stamps_per_hour);

	// Filters over everything else, kept in the URL so a filtered shop can be
	// linked to and comes back the same: ?category=games&affordable=1&available=1&sort=price-asc.
	const SORTS = { featured: 'Featured', 'price-asc': 'Price: low to high', 'price-desc': 'Price: high to low' };
	const params = $derived(page.url.searchParams);
	const category = $derived(CATEGORIES[params.get('category')] ? params.get('category') : null);
	const affordable = $derived(params.has('affordable'));
	const available = $derived(params.has('available'));
	const sort = $derived(SORTS[params.get('sort')] ? params.get('sort') : 'featured');
	// Only the categories something's in, and the one picked even if nothing is.
	const categories = $derived(Object.keys(CATEGORIES).filter((c) => c === category || others.some((i) => i.category === c)));
	const filtered = $derived(!!(category || affordable || available));
	// A grant's price is one piece's, so it's affordable when a piece is.
	const shown = $derived.by(() => {
		const list = others.filter((i) => (!category || i.category === category) && (!affordable || i.price <= stamps) && (!available || !soldOutReason(i)));
		// Sorting is stable, so equal prices keep the featured order.
		if (sort === 'price-asc') return list.toSorted((a, b) => a.price - b.price);
		if (sort === 'price-desc') return list.toSorted((a, b) => b.price - a.price);
		return list;
	});
	// null takes a filter off.
	function setFilter(key, value) {
		const url = new URL(page.url.href);
		if (value == null) url.searchParams.delete(key);
		else url.searchParams.set(key, value);
		goto(url, { replace: true, reset: false });
	}
	function clearFilters() {
		const url = new URL(page.url.href);
		for (const key of ['category', 'affordable', 'available']) url.searchParams.delete(key);
		goto(url, { replace: true, reset: false });
	}
	const inHours = (n) => stampHours(n, rate);
	// Tickets sold in batches: which one is on sale, and whether a lock would help.
	const batches = $derived(ticket?.batches);
	const stamps = $derived(session.me.stamps);
	const hasTicket = $derived(!!ticket && ticket.bought > 0);
	const address = $derived(session.me.address);
	const hoursFor = (n) => Math.ceil(n / rate);
	const dollars = (cents) =>
		'$' + (cents / 100).toLocaleString('en-US', { minimumFractionDigits: cents % 100 ? 2 : 0, maximumFractionDigits: 2 });

	// Grants (when they're in the shop, not the Emporium) come in pieces. n
	// pieces cost the tickets for the approved hours they're worth, rounded
	// up, or, for a grant without a rate (a travel stipend), its price a
	// piece, as the backend charges (api/shop.go grantPrice).
	const grantPrice = (g, n) => (g.grant_cents_per_hour == null ? n * g.price : Math.ceil((n * g.grant_cents * rate) / g.grant_cents_per_hour));
	// The most pieces they could get now: what they can afford, what's left, and 200 at once.
	function mostPieces(g) {
		let n = Math.min(200, g.stock ?? 200);
		while (n > 0 && couponPrice(g, grantPrice(g, n)) > stamps) n--;
		return n;
	}
	function setPieces(g, n) {
		pieces[g.id] = Math.max(1, Math.min(200, g.stock ?? 200, Math.round(Number(n) || 1)));
	}

	// The launch sale: everything but the ticket and its lock is some percent
	// off until November 18. Prices go back up when it ends, so the page
	// reloads them then rather than showing prices it wouldn't charge.
	const sale = $derived(others.find((i) => i.sale)?.sale);
	// An item can have a discount of its own instead (backend/api/sale.go),
	// which gets the same sticker. Some end by themselves, like the sale.
	const off = (item) => item.sale ?? item.discount;
	const nextEnd = $derived(Math.min(...others.map((i) => off(i)?.ends_at).filter(Boolean).map((t) => +new Date(t))));
	$effect(() => {
		if (!Number.isFinite(nextEnd)) return;
		const timer = setTimeout(load, Math.min(Math.max(nextEnd - Date.now(), 0) + 5000, 2 ** 31 - 1));
		return () => clearTimeout(timer);
	});
	// What an item costs before the sale or its discount, and a discount
	// stamp, take their part off, if any does, and what they took.
	const fullPrice = (item) => off(item)?.full_price ?? item.coupon?.full_price;
	const discounts = (item) =>
		[item.sale && `${item.sale.percent}% off in the sale`, item.discount && `${item.discount.percent}% off`, item.coupon && `${item.coupon.percent}% off with your ${item.coupon.type.name} stamp`]
			.filter(Boolean)
			.join(', ');
	const until = (iso) => new Date(iso).toLocaleString(undefined, { weekday: 'long', month: 'long', day: 'numeric', hour: 'numeric', minute: '2-digit' });
	// The sale sticker's starburst, as a clip-path: 18 points.
	const burst = `polygon(${Array.from({ length: 36 }, (_, i) => {
		const r = i % 2 ? 43 : 50;
		const a = (Math.PI * i) / 18;
		return `${(50 + r * Math.sin(a)).toFixed(2)}% ${(50 - r * Math.cos(a)).toFixed(2)}%`;
	}).join(', ')})`;

	function soldOutReason(item) {
		if (item.max_per_user != null && item.bought >= item.max_per_user) return item.kind === 'ticket' ? 'You have your rail pass' : 'You have the most you can get';
		if (item.stock === 0) return 'Sold out';
		return '';
	}

	// What buying would leave them short for the ticket, if it would.
	function ticketAfter(item) {
		if (item.kind === 'ticket' || !ticket || hasTicket) return null;
		const after = ticket.price - (stamps - item.price);
		return after > 0 ? after : null;
	}

	function ask(item, n = 1) {
		// A grant's discount stamp takes its 10% off the whole order.
		pending =
			item.kind === 'grant'
				? { ...item, pieces: n, price: couponPrice(item, grantPrice(item, n)), coupon: item.coupon && { ...item.coupon, full_price: grantPrice(item, n) } }
				: item;
		// No address on Hack Club Auth: start with the form open.
		other = item.kind === 'physical' && !address ? blank() : null;
		dialogError = '';
		message = null;
		dialog.showModal();
	}

	async function buy(e) {
		e.preventDefault();
		const item = pending;
		dialogError = '';
		buying = item.id;
		try {
			const body = item.kind === 'grant' ? { quantity: item.pieces } : item.kind === 'physical' && other ? { shipping_address: other } : undefined;
			const order = await api('POST', `/shop/items/${item.id}/orders`, body);
			message = {
				tone: 'good',
				text:
					item.kind === 'ticket'
						? `You have your rail pass (order #${order.id}). You've qualified for the trip!`
						: item.kind === 'price_lock'
							? `Your rail pass is locked at ${inHours(order.locked_price)} (${order.locked_price} tickets), whenever you buy it.`
							: item.kind === 'grant'
								? `Done: a ${dollars(order.grant_cents)} grant (order #${order.id}). We'll be in touch about getting it to you. Track it in My orders.`
								: `Ordered ${item.name} (order #${order.id}). Track it in My orders.`
			};
			dialog.close();
			await Promise.all([load(), refresh(), coupons.load()]);
		} catch (err) {
			// Address problems are fixable in the popup; anything else goes on the page.
			if (err.status === 422) dialogError = err.message;
			else {
				dialog.close();
				message = { tone: 'warn', text: err.message, verify: err.status === 403 };
				if (err.status === 409) await load();
			}
		} finally {
			buying = null;
		}
	}

	const lines = (a) => [a.name, a.line_1, a.line_2, [a.city, a.state, a.postal_code].filter(Boolean).join(', '), a.country].filter(Boolean);

	// Jollibee the Durian: a teaser, not a real item, so not in /shop/items.
	// Buying it flashes the Billups crossing up for three seconds, once a page load.
	let flashing = $state(false);
	async function buyJollibee() {
		jolted = true;
		// Loaded first, so all three seconds are the sign.
		const sign = new Image();
		sign.src = '/billups.webp';
		await sign.decode().catch(() => {});
		flashing = true;
		setTimeout(() => (flashing = false), 3000);
	}
</script>

<svelte:window bind:innerWidth />

<div class="shop">
	<div class="page-head">
		<div class="stack-sm">
			<h1>Shop</h1>
			<p>You have {stamps}<StampIcon /> tickets. You earn {rate} per approved hour.</p>
			{#if homeCountry(session.me)}<p class="small muted">Showing what can be sent to {homeCountry(session.me)}, where your Hack Club address is.</p>{/if}
		</div>
		<a class="btn ghost" href="/shop/orders">My orders</a>
	</div>

	{#if error}<p class="callout warn">{error}</p>{/if}
	<!-- Always in the page so screen readers hear new messages; takes no space while empty. -->
	<div class="status" role="status" aria-live="polite">
		{#if message}
			<p class="callout {message.tone}">
				{message.text}
				{#if message.verify}<span>Verify your identity on <a href="https://auth.hackclub.com" target="_blank" rel="noreferrer">Hack Club Auth</a>, then try again.</span>{/if}
			</p>
		{/if}
	</div>

	{#if ticket}
		<!-- The ticket is a car of the train in the layout. -->
		<Station name="shop">
			<ShopCar live {ticket} {lock} {buying} onask={ask} {wide} />
		</Station>
		{#if !wide && hasLadder(ticket)}
			<section class="card"><ShopLadder {ticket} {lock} {buying} onask={ask} /></section>
		{/if}
	{/if}

	<section class="stack">
		{#if ticket && others.length}<h2>Everything else</h2>{/if}
		{#if sale}<p class="sale-note">{others.every((i) => i.sale) ? 'Everything here' : 'Everything with a sticker'} is {sale.percent}% off until {until(sale.ends_at)}.</p>{/if}
		{#if others.length}
			<div class="filters">
				{#if categories.length}
					<div class="tabs" role="group" aria-label="Category">
						<button aria-pressed={!category} class:active={!category} onclick={() => setFilter('category', null)}>All</button>
						{#each categories as c}
							<button aria-pressed={category === c} class:active={category === c} onclick={() => setFilter('category', category === c ? null : c)}>{CATEGORIES[c]}</button>
						{/each}
					</div>
				{/if}
				<div class="tabs" role="group" aria-label="Show">
					<!-- A checkbox, since it narrows whatever else is picked. -->
					<label class="check affordable"><input type="checkbox" checked={affordable} onchange={(e) => setFilter('affordable', e.currentTarget.checked ? '1' : null)} /> Affordable now</label>
					<button class="hide" aria-pressed={available} class:active={available} onclick={() => setFilter('available', available ? null : '1')}>Hide unavailable</button>
					<label class="sort">
						<span>Sort by</span>
						<select value={sort} onchange={(e) => setFilter('sort', e.currentTarget.value === 'featured' ? null : e.currentTarget.value)}>
							{#each Object.entries(SORTS) as [key, label]}<option value={key}>{label}</option>{/each}
						</select>
					</label>
				</div>
			</div>
		{/if}
		<div class="items" class:on-sale={others.some(off)}>
			{#each shown as item}
				{@const reason = soldOutReason(item)}
				{@const short = item.price - stamps}
				{#if item.kind === 'grant'}
					{@const n = pieces[item.id] ?? 1}
					{@const full = grantPrice(item, n)}
					{@const cost = couponPrice(item, full)}
					<article class="card item grant" data-coupon-item={takesCoupons(item) && !item.coupon ? item.id : undefined} class:coupon-over={coupons.drag?.over === item.id}>
						<div class="thumb-spot">
							<div class="thumb">
								{#if item.image_url}<img src={item.image_url} alt="" loading="lazy" />{/if}
							</div>
							<CouponSpot {coupons} {item} />
						</div>
						<div class="info">
							<h3 class="item-name">{item.name}</h3>
							<span class="price">{item.grant_cents_per_hour == null ? `${dollars(item.grant_cents)} for ${item.price} tickets` : `${dollars(item.grant_cents_per_hour)} per approved hour`}</span>
							{#if item.description}<p class="desc">{item.description}</p>{/if}
							{#if item.stock != null}<span class="small muted">{dollars(item.stock * item.grant_cents)} left in the pot.</span>{/if}
						</div>
						<div class="card-foot grant-buy">
							{#if reason}
								<button class="btn" disabled>{reason}</button>
							{:else}
								<div class="stepper" role="group" aria-label="Grant amount">
									<button class="step" aria-label="{dollars(item.grant_cents)} less" disabled={n <= 1} onclick={() => setPieces(item, n - 1)}>
										<svg viewBox="0 0 20 20" aria-hidden="true"><path d="M4 10h12" /></svg>
									</button>
									<label class="amount">
										<span class="visually-hidden">Grant, in dollars</span>
										<span aria-hidden="true">$</span>
										<input type="number" min={item.grant_cents / 100} step={item.grant_cents / 100} value={(n * item.grant_cents) / 100}
											onchange={(e) => setPieces(item, Number(e.currentTarget.value) / (item.grant_cents / 100))} />
									</label>
									<button class="step" aria-label="{dollars(item.grant_cents)} more" disabled={n >= Math.min(200, item.stock ?? 200)} onclick={() => setPieces(item, n + 1)}>
										<svg viewBox="0 0 20 20" aria-hidden="true"><path d="M4 10h12M10 4v12" /></svg>
									</button>
								</div>
								<span class="cost">{#if item.coupon}<s aria-hidden="true">{full}</s>{' '}{/if}{cost} tickets · {inHours(cost)}{#if item.coupon}<span class="visually-hidden"> ({item.coupon.percent}% off with your {item.coupon.type.name} stamp, was {full})</span>{/if}</span>
								{#if cost > stamps}
									<button class="btn" disabled>Need {cost - stamps} more tickets (~{hoursFor(cost - stamps)}h)</button>
									{#if mostPieces(item) > 0}<button class="link-btn small" onclick={() => setPieces(item, mostPieces(item))}>Most you can get now: {dollars(mostPieces(item) * item.grant_cents)}</button>{/if}
								{:else}
									<button class="btn {hasTicket || !ticket ? 'primary' : 'ghost'}" disabled={buying === item.id} onclick={() => ask(item, n)}>{buying === item.id ? 'Working…' : `Take ${dollars(n * item.grant_cents)}`}</button>
								{/if}
							{/if}
						</div>
					</article>
				{:else}
				{@const was = fullPrice(item)}
				<!-- A discount stamp dropped on it sticks if it can take one (coupons.svelte.js). -->
				<article class="card item" data-coupon-item={takesCoupons(item) && !item.coupon ? item.id : undefined} class:coupon-over={coupons.drag?.over === item.id}>
					{#if off(item)}
						<span class="sticker" style:--burst={burst} aria-hidden="true"><span><b>{off(item).percent}%</b>off</span></span>
					{/if}
					<div class="thumb-spot">
						<div class="thumb">
							{#if item.image_url}<img src={item.image_url} alt="" loading="lazy" />{/if}
						</div>
						<CouponSpot {coupons} {item} />
					</div>
					<div class="info">
						<h3 class="item-name">{item.name}</h3>
						{#if was}
							<span class="price"><s aria-hidden="true">{was}</s> {item.price} tickets<span class="visually-hidden"> ({discounts(item)}, was {was})</span></span>
						{:else}
							<span class="price">{item.price} tickets</span>
						{/if}
						{#if item.description}<p class="desc">{item.description}</p>{/if}
					</div>
					<!-- Pinned to the bottom so the buttons line up across a row. -->
					<div class="card-foot">
						{#if reason}
							<button class="btn" disabled>{reason}</button>
						{:else if short > 0}
							<button class="btn" disabled>Need {short} more tickets (~{hoursFor(short)}h)</button>
						{:else}
							<!-- Secondary until they have the ticket, so the trip stays the obvious choice. -->
							<button class="btn {hasTicket || !ticket ? 'primary' : 'ghost'}" disabled={buying === item.id} onclick={() => ask(item)}>{buying === item.id ? 'Buying…' : `Buy for ${item.price}`}</button>
						{/if}
					</div>
				</article>
				{/if}
			{:else}
				{#if filtered && others.length}
					<p class="empty muted">Nothing here matches. <button class="link-btn" onclick={clearFilters}>Show everything</button></p>
				{:else if !ticket}
					<p class="empty muted">Nothing in the shop yet.</p>
				{/if}
			{/each}
			<!-- Last while nothing's filtered or sorted (buyJollibee). -->
			{#if !filtered && sort === 'featured'}
				<article class="card item">
					<div class="thumb-spot">
						<div class="thumb"><img src="/shop-items/jollibee.webp" alt="" /></div>
					</div>
					<div class="info">
						<h3 class="item-name">Jollibee the Durian</h3>
						<span class="price">??? tickets</span>
						<p class="desc">Seems to have escaped from somewhere curious...</p>
					</div>
					<div class="card-foot">
						<button class="btn {hasTicket || !ticket ? 'primary' : 'ghost'}" disabled={jolted} onclick={buyJollibee}>Buy?</button>
					</div>
				</article>
			{/if}
		</div>
	</section>
</div>

<CouponLayer {coupons} />

{#if flashing}
	<div class="billups"><img src="/billups.webp" alt="A Billups neon crossing signal: STOP – DEATH – STOP" /></div>
{/if}

<dialog bind:this={dialog} aria-labelledby="buy-title" onclose={() => (pending = null)}>
	{#if pending}
		{@const left = stamps - pending.price}
		{@const short = ticketAfter(pending)}
		<form class="stack" method="dialog" onsubmit={buy}>
			<h2 id="buy-title">{pending.kind === 'price_lock' ? `Lock your rail pass at ${inHours(batches.prices[batches.current])}?` : pending.kind === 'grant' ? `Take a ${dollars(pending.pieces * pending.grant_cents)} grant?` : `Buy ${pending.name}?`}</h2>
			<dl class="sums">
				<dt>Price</dt><dd>{#if fullPrice(pending)}<s aria-hidden="true">{fullPrice(pending)}</s>{' '}{/if}{pending.price} tickets{#if fullPrice(pending)}<span class="visually-hidden"> ({discounts(pending)})</span>{/if}</dd>
				<dt>You have</dt><dd>{stamps} tickets</dd>
				<dt>Left after</dt><dd><b>{left} tickets</b></dd>
			</dl>
			{#if pending.coupon}<p class="small">Your {pending.coupon.type.name} stamp takes {pending.coupon.percent}% off. Buying this uses it up.</p>{/if}
			{#if pending.kind === 'ticket'}
				<p>Buying the rail pass is how you qualify for the trip.</p>
			{:else if pending.kind === 'price_lock'}
				<p>
					Your rail pass will cost {batches.prices[batches.current]} tickets whenever you buy it, even after later batches cost more. The
					lock doesn't hold a pass for you: if they sell out before you buy one, you get these {pending.price} tickets back.
				</p>
			{:else if pending.kind === 'grant'}
				<p class="small">That's {inHours(pending.price)} of approved time{pending.grant_cents_per_hour == null ? '' : ` at ${dollars(pending.grant_cents_per_hour)} an hour`}. We'll send it once an admin processes the order.</p>
			{/if}
			{#if pending.kind !== 'ticket' && pending.kind !== 'price_lock' && short}
				<p class="callout warn">Your rail pass costs {ticket.price}. After this you'd need {short} more tickets (about {hoursFor(short)} approved hours) to buy it.</p>
			{/if}

			{#if pending.kind === 'physical'}
				<div class="stack-sm">
					<span class="ship-label">Ship to</span>
					{#if other}
						<div class="addr-form">
							{#each ADDRESS_FIELDS as [k, label]}
								<input placeholder={label} aria-label={label} required={k !== 'line_2' && k !== 'state' && k !== 'postal_code'} bind:value={other[k]} />
							{/each}
						</div>
						{#if address}<button type="button" class="link-btn" onclick={() => (other = null)}>Use my Hack Club address instead</button>{/if}
					{:else}
						<address class="addr">{#each lines(address) as l}<span>{l}</span>{/each}</address>
						<span class="small">This is the address on your Hack Club account. Want it sent somewhere else? <button type="button" class="link-btn" onclick={() => (other = blank())}>Use a different address</button></span>
					{/if}
				</div>
			{/if}

			{#if dialogError}<p class="callout warn" role="alert">{dialogError}</p>{/if}
			<div class="row" style="justify-content: flex-end">
				<button type="button" class="btn ghost" onclick={() => dialog.close()}>Cancel</button>
				<button class="btn primary" disabled={buying === pending.id}>{buying === pending.id ? 'Buying…' : `${pending.kind === 'price_lock' ? 'Lock' : pending.kind === 'grant' ? 'Take it' : 'Buy'} for ${pending.price}`}</button>
			</div>
		</form>
	{/if}
</dialog>

<style>
	.shop { display: flex; flex-direction: column; gap: 24px; }
	.status:not(:has(p)) { margin-top: -24px; }
	/* ---- Items: the site's textured cards, kept short ---- */
	.items {
		display: grid;
		grid-template-columns: repeat(auto-fill, minmax(340px, 1fr));
		gap: 16px;
	}
	.item {
		position: relative;
		display: grid;
		grid-template-columns: 104px minmax(0, 1fr);
		grid-template-rows: 1fr auto;
		gap: 12px 16px;
		padding: 16px;
	}
	.thumb {
		width: 104px;
		height: 104px;
		overflow: hidden;
		background: var(--navy-deep);
		border-radius: 14px;
	}
	.thumb img { width: 100%; height: 100%; object-fit: cover; display: block; }
	/* A discount stamp's place, over the picture's corner (CouponSpot). */
	.thumb-spot { position: relative; align-self: start; border-radius: 14px; }
	.item.coupon-over { outline: 3px dashed var(--info); outline-offset: 4px; }
	.info { display: flex; flex-direction: column; gap: 2px; min-width: 0; }
	.item .item-name { font-size: 28px; line-height: 1.1; }
	.item .price { font-size: 22px; }
	.desc {
		margin: 0;
		font-size: 20px;
		color: var(--muted);
		display: -webkit-box;
		-webkit-line-clamp: 2;
		-webkit-box-orient: vertical;
		overflow: hidden;
	}
	.item .card-foot { grid-column: 1 / -1; padding-top: 0; }
	.empty { grid-column: 1 / -1; }

	/* ---- Filters: the site's pill tabs, pressed when on ---- */
	.filters { display: flex; flex-direction: column; gap: 10px; }
	.filters .tabs { align-items: center; margin-bottom: 0; }
	.affordable { padding: 4px 6px; font-size: 26px; }
	.affordable input { width: 24px; height: 24px; }
	.hide { background: rgb(0 0 0 / 0.3); }
	.hide:hover { background: rgb(0 0 0 / 0.45); }
	.hide.active { background: var(--head); }
	.sort { display: flex; align-items: center; gap: 10px; margin-left: auto; font-size: 24px; }
	.sort span { color: var(--muted); white-space: nowrap; }
	.sort select { width: auto; font-size: 22px; padding: 6px 12px; }

	/* A grant: pick an amount, see what it costs, take it. */
	.grant-buy { display: grid; grid-template-columns: minmax(0, 1fr) minmax(0, 1fr); align-items: center; gap: 6px 10px; }
	.grant-buy > .btn:only-child { grid-column: 1 / -1; }
	.grant-buy > .link-btn { grid-column: 1 / -1; justify-self: start; }
	.stepper { display: grid; grid-template-columns: 40px minmax(0, 1fr) 40px; gap: 4px; }
	.step {
		display: grid;
		place-items: center;
		color: var(--text);
		background: var(--navy-deep);
		border: 0;
		border-radius: 10px;
		cursor: pointer;
		transition: background-color 0.15s ease-out;
	}
	.step svg { width: 18px; height: 18px; fill: none; stroke: currentColor; stroke-width: 2.2; stroke-linecap: round; }
	.step:hover:not(:disabled) { background: var(--navy); }
	.step:disabled { color: var(--muted); cursor: not-allowed; }
	.amount { display: flex; align-items: center; gap: 2px; padding: 0 10px; border-radius: 10px; background: var(--navy-deep); font-size: 22px; }
	.amount input { width: 100%; padding: 4px 0; font-size: 22px; background: transparent; box-shadow: none; text-align: center; font-variant-numeric: tabular-nums; appearance: textfield; -moz-appearance: textfield; }
	.amount input::-webkit-inner-spin-button, .amount input::-webkit-outer-spin-button { -webkit-appearance: none; margin: 0; }
	.cost { grid-column: 1; grid-row: 2; font-size: 17px; text-align: center; color: var(--muted); font-variant-numeric: tabular-nums; }
	.grant-buy > .btn:not(:only-child) { grid-column: 2; grid-row: 1 / span 2; align-self: stretch; }

	/* The launch sale, and discounts: a die-cut sticker slapped over the top
	   right corner of everything on sale. A white vinyl edge round a glossy red starburst, in
	   heavy type. The name and price keep clear of it. */
	.sale-note { font-size: 24px; }
	.items.on-sale { padding-top: 16px; }
	.on-sale .item-name, .on-sale .price { padding-right: 96px; }
	.sticker {
		position: absolute;
		z-index: 1;
		top: -26px;
		right: -24px;
		display: grid;
		width: 112px;
		aspect-ratio: 1;
		rotate: 12deg;
		filter: drop-shadow(0 1px 1px rgb(0 0 0 / 0.5)) drop-shadow(0 6px 8px rgb(0 0 0 / 0.35));
		pointer-events: none;
	}
	.sticker::before, .sticker::after, .sticker > span { grid-area: 1 / 1; clip-path: var(--burst); }
	.sticker::before { content: ''; background: #fbf7ee; }
	.sticker > span {
		display: flex;
		flex-direction: column;
		align-items: center;
		justify-content: center;
		margin: 5px;
		color: #fff;
		background: radial-gradient(circle at 32% 28%, #ff6a45, #e0261a 55%, #a8130b);
		font: 900 17px/0.95 'Arial Black', 'Helvetica Neue', Impact, system-ui, sans-serif;
		font-size-adjust: none;
		letter-spacing: 0.08em;
		text-transform: uppercase;
		text-shadow: 0 1px 0 rgb(0 0 0 / 0.3);
	}
	.sticker b { font-size: 34px; font-weight: 900; letter-spacing: -0.02em; }
	/* Gloss on the vinyl. */
	.sticker::after { content: ''; margin: 5px; background: linear-gradient(140deg, rgb(255 255 255 / 0.4), transparent 42%); }
	.price s, .sums s, .cost s { color: var(--muted); }

	dialog {
		width: min(560px, calc(100vw - 32px));
		padding: 24px 28px;
		color: var(--text);
		background: var(--row-bg);
		border: 0;
		border-radius: var(--radius);
		box-shadow: 0 24px 60px rgb(0 0 0 / 0.6);
	}
	dialog::backdrop { background: rgb(0 0 0 / 0.7); }
	/* Ghost buttons on the dark popup get the lighter grey outline. */
	dialog .btn.ghost { box-shadow: inset 0 0 0 2px var(--head); }
	dialog h2 { font-size: 40px; }
	.sums { display: grid; grid-template-columns: auto 1fr; gap: 6px 20px; margin: 0; font-size: 26px; }
	.sums dt { color: var(--muted); }
	.sums dd { margin: 0; text-align: right; }
	.sums b { font-weight: 400; padding: 2px 12px; background: var(--navy); border-radius: 8px; }
	.ship-label { font-size: 26px; }
	.addr { display: flex; flex-direction: column; padding: 12px 16px; font-style: normal; font-size: 23px; background: var(--navy-deep); border-radius: 10px; }
	.addr-form { display: grid; grid-template-columns: 1fr 1fr; gap: 8px; }
	.addr-form input { font-size: 22px; }
	.addr-form input:nth-child(-n + 3) { grid-column: 1 / -1; }

	/* Jollibee's price: the Billups crossing over everything, flickering on like neon. */
	.billups {
		position: fixed;
		inset: 0;
		z-index: 100;
		background: #000;
		animation: neon 0.35s steps(1, end);
	}
	.billups img { display: block; width: 100%; height: 100%; object-fit: contain; }
	@keyframes neon {
		30% { opacity: 0; }
		60% { opacity: 1; }
	}
	@media (prefers-reduced-motion: reduce) {
		.billups { animation: none; }
	}

	.visually-hidden { position: absolute; width: 1px; height: 1px; overflow: hidden; clip-path: inset(50%); white-space: nowrap; }
	.card-foot { margin-top: auto; padding-top: 8px; display: flex; }
	.card-foot .btn { width: 100%; white-space: normal; }
	@media (max-width: 820px) {
		/* Inside the page's narrow gutter. */
		.sticker { right: -10px; }
	}
</style>
