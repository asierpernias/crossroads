<script>
	import ImageDrop from '../ImageDrop.svelte';
	import { onMount } from 'svelte';
	import { api, get } from '../api.js';
	import { CATEGORIES, money } from '../format.js';
	import { session } from '../session.svelte.js';
	import RegionalPrices from './RegionalPrices.svelte';
	import ShopReview from './ShopReview.svelte';
	import { regionalPrices } from './regional-prices.js';

	let items = $state([]);
	let msg = $state(null);
	const blank = () => ({ kind: 'physical', name: '', description: '', image_url: '', price: 100, stock: '', max_per_user: '', position: 0, active: true, batch_size: '', batch_step: '', emporium: false, grant_dollars: 5, hourly: false, grant_rate: 6.5, region_rule: 'everywhere', region_countries: '', category: '', takes_coupons: true, discount_percent: '', discount_ends: '', hcb: blankHCB() });
	// How a grant's HCB card grants are set up (backend/api/hcbgrants.go).
	// Empty uses HCB's defaults; the purpose defaults to the item's name, and
	// the invite message and instructions to Crossroads' own, which the form
	// starts with. Saved unchanged, they're sent empty, so the item keeps
	// following the defaults (hcbDefaultInviteMessage and
	// hcbDefaultInstructions in backend/api/hcbgrants.go).
	const HCB_DEFAULTS = {
		invite_message: 'Thank you for participating in Crossroads!',
		instructions: "Only use this to buy the item(s) it's for, and make sure you add your receipt!"
	};
	function blankHCB() {
		return { purpose: '', merchant_lock: '', category_lock: '', keyword_lock: '', ...HCB_DEFAULTS, expiry_days: '', one_time_use: false, pre_authorization_required: false };
	}
	const unlessDefault = (h) =>
		Object.fromEntries(Object.entries(h).map(([k, v]) => [k, k in HCB_DEFAULTS && String(v).trim() === HCB_DEFAULTS[k] ? '' : v]));
	// An item's own discount (backend/api/sale.go): not for rail passes,
	// price locks or grants.
	const discountable = (kind) => kind === 'physical' || kind === 'digital';
	// Physical and digital items can become each other; nothing else changes kind once made.
	const switchable = (kind) => kind === 'physical' || kind === 'digital';
	// A grant has a set price a piece unless its hourly rate is ticked on.
	const fixedPrice = (f) => !f.hourly;
	// What price costs with percent off, as the backend does it (percentOff).
	const discounted = (price, percent) => Math.max(Math.floor((price * (100 - percent)) / 100), 1);
	const discountOver = (i) => !!i.discount_ends_at && new Date(i.discount_ends_at) <= Date.now();
	// datetime-local works in the viewer's own time.
	const local = (iso) => {
		const d = new Date(iso);
		return new Date(d.getTime() - d.getTimezoneOffset() * 60_000).toISOString().slice(0, 16);
	};
	const when = (iso) => new Date(iso).toLocaleString(undefined, { month: 'short', day: 'numeric', hour: 'numeric', minute: '2-digit' });
	// Tickets and price locks are one per person; the backend insists.
	const onePerPerson = (kind) => kind === 'ticket' || kind === 'price_lock';
	let form = $state(blank());

	// Where an item can go, by the country of someone's Hack Club address
	// (backend/api/regions.go): codes like US, IN, DE.
	const countryNames = new Intl.DisplayNames(['en'], { type: 'region' });
	const countryName = (code) => {
		try {
			const name = countryNames.of(code);
			return name && name !== code ? name : null;
		} catch {
			return null;
		}
	};
	const parseCountries = (text) => [...new Set(String(text).toUpperCase().split(/[\s,;]+/).filter(Boolean))];
	const EU = ['AT', 'BE', 'BG', 'HR', 'CY', 'CZ', 'DK', 'EE', 'FI', 'FR', 'DE', 'GR', 'HU', 'IE', 'IT', 'LV', 'LT', 'LU', 'MT', 'NL', 'PL', 'PT', 'RO', 'SK', 'SI', 'ES', 'SE'];
	const addEU = () => (form.region_countries = [...new Set([...parseCountries(form.region_countries), ...EU])].join(', '));
	const formCountries = $derived(parseCountries(form.region_countries));
	const unknownCountries = $derived(formCountries.filter((c) => !/^[A-Z]{2}$/.test(c) || !countryName(c)));
	// "Only in US, CA" or "Excluded from IN", for the items table.
	// All 27 EU countries read as "the EU"; long lists as a count (the full list is in the tooltip).
	function regionNote(r) {
		if (!r || r.rule === 'everywhere') return '';
		let names = r.countries;
		if (EU.every((c) => names.includes(c))) names = ['the EU', ...names.filter((c) => !EU.includes(c))];
		const list = names.length > 6 ? `${r.countries.length} countries` : names.join(', ');
		return `${r.rule === 'only' ? 'Only in' : 'Excluded from'} ${list}`;
	}
	let editing = $state(null); // item id
	let opened = $state(null); // the item whose regional price research is showing

	async function load() {
		try {
			items = await get('/admin/shop-items');
		} catch (e) {
			msg = { tone: 'warn', text: e.message };
		}
	}
	onMount(load);

	const num = (v) => (v === '' || v == null ? null : Number(v));

	function toBody(f) {
		return {
			kind: f.kind,
			name: f.name,
			description: f.description,
			image_url: f.image_url || null,
			price: Number(f.price),
			stock: num(f.stock),
			max_per_user: onePerPerson(f.kind) ? 1 : num(f.max_per_user),
			active: f.active,
			position: Number(f.position) || 0,
			batch_size: f.kind === 'ticket' ? num(f.batch_size) : null,
			batch_step: f.kind === 'ticket' ? num(f.batch_step) : null,
			// The box alone says whether it's in the Emporium; rail passes and
			// price locks are always in the shop.
			emporium: !onePerPerson(f.kind) && f.emporium,
			grant_cents: f.kind === 'grant' ? Math.round(Number(f.grant_dollars) * 100) : null,
			// No rate: a set price a piece.
			grant_cents_per_hour: f.kind === 'grant' && f.hourly ? Math.round(Number(f.grant_rate) * 100) : null,
			// Rail passes and price locks are for everyone.
			regions: onePerPerson(f.kind) ? undefined : f.region_rule === 'everywhere' ? { rule: 'everywhere', countries: [] } : { rule: f.region_rule, countries: parseCountries(f.region_countries) },
			// They have their own place at the top of the shop.
			category: onePerPerson(f.kind) ? null : f.category || null,
			// Discount stamps never go on them, whatever this says.
			takes_coupons: !onePerPerson(f.kind) && f.takes_coupons,
			discount_percent: discountable(f.kind) ? num(f.discount_percent) : null,
			discount_ends_at: discountable(f.kind) && num(f.discount_percent) != null && f.discount_ends ? new Date(f.discount_ends).toISOString() : null,
			hcb: f.kind === 'grant' ? { ...unlessDefault(f.hcb), expiry_days: num(f.hcb.expiry_days) } : undefined
		};
	}

	async function save(e) {
		e.preventDefault();
		msg = null;
		try {
			const body = toBody(form);
			if (editing) {
				if (!switchable(body.kind)) delete body.kind; // only physical and digital switch, after creating
				await api('PATCH', `/admin/shop-items/${editing}`, body);
			} else {
				await api('POST', '/admin/shop-items', body);
			}
			msg = { tone: 'good', text: `Saved ${form.name}.` };
			form = blank();
			editing = null;
			await load();
		} catch (err) {
			msg = { tone: 'warn', text: err.message };
		}
	}

	function edit(i) {
		editing = i.id;
		form = {
			...i,
			image_url: i.image_url ?? '',
			stock: i.stock ?? '',
			max_per_user: i.max_per_user ?? '',
			batch_size: i.batch_size ?? '',
			batch_step: i.batch_step ?? '',
			grant_dollars: i.grant_cents == null ? 5 : i.grant_cents / 100,
			hourly: i.grant_cents_per_hour != null,
			grant_rate: i.grant_cents_per_hour == null ? 6.5 : i.grant_cents_per_hour / 100,
			region_rule: i.regions?.rule ?? 'everywhere',
			region_countries: (i.regions?.countries ?? []).join(', '),
			category: i.category ?? '',
			discount_percent: i.discount_percent ?? '',
			discount_ends: i.discount_ends_at ? local(i.discount_ends_at) : '',
			hcb: Object.fromEntries(Object.entries({ ...blankHCB(), ...(i.hcb ?? {}) }).map(([k, v]) => [k, v || HCB_DEFAULTS[k] || (v ?? '')]))
		};
	}

	// "Batch 2 of 5, 4 left at 1950", for a ticket sold in batches.
	function batchNote(i) {
		const b = i.batches;
		if (!b) return '';
		if (i.stock === 0) return 'Every batch sold';
		return `Batch ${b.current + 1} of ${b.prices.length}, ${b.left_in_batch} left at ${b.prices[b.current]}`;
	}
</script>

<div class="stack">
	{#if msg}<p class="callout {msg.tone} small">{msg.text}</p>{/if}
	<ShopReview {items} onapplied={load} />
	<div class="card table-wrap">
		<table>
			<thead><tr><th>Order</th><th>Name</th><th>Kind</th><th>Price</th><th>Stock</th><th>Per person</th><th>Active</th><th>Regional prices</th><th></th></tr></thead>
			<tbody>
				{#each items as i}
					{@const info = regionalPrices(i, session.me.stamps_per_hour)}
					<tr class:open={opened === i.id}>
						<td>{i.position}</td>
						<td>{i.name}{#if i.emporium} <span class="badge warn">Emporium</span>{/if}{#if !i.takes_coupons && !onePerPerson(i.kind)} <span class="badge">No discount stamps</span>{/if}{#if regionNote(i.regions)}<div class="small muted" title={i.regions.countries.map((c) => countryName(c) ?? c).join(', ')}>{regionNote(i.regions)}</div>{/if}</td>
						<td>{i.kind === 'ticket' ? 'rail pass' : i.kind}{i.grant_cents ? ` (${money(i.grant_cents)} pieces${i.grant_cents_per_hour == null ? '' : ` at ${money(i.grant_cents_per_hour)}/h`})` : ''}{#if i.category}<div class="small muted">{CATEGORIES[i.category] ?? i.category}</div>{/if}</td>
						<td>{i.price}{i.batch_step ? ` (+${i.batch_step} a batch)` : ''}{#if i.batches}<br /><span class="small muted">{batchNote(i)}</span>{/if}{#if i.discount_percent}<div class="small muted">{#if discountOver(i)}{i.discount_percent}% off ended {when(i.discount_ends_at)}{:else}<span class="badge good">{i.discount_percent}% off</span> {discounted(i.price, i.discount_percent)}{i.discount_ends_at ? ` until ${when(i.discount_ends_at)}` : ''}{/if}</div>{/if}</td>
						<td>{i.stock ?? '∞'}</td>
						<td>{i.max_per_user ?? '∞'}</td>
						<td>{i.active ? 'Yes' : 'No'}</td>
						<td>
							{#if info}
								<button class="btn small ghost prices-btn" aria-expanded={opened === i.id} onclick={() => (opened = opened === i.id ? null : i.id)}>
									{info.grant != null ? 'Same everywhere' : info.rows.length ? 'See prices' : 'Not priced'}
									<span aria-hidden="true">{opened === i.id ? '▴' : '▾'}</span>
								</button>
							{/if}
						</td>
						<td><button class="btn small ghost" onclick={() => edit(i)}>Edit</button></td>
					</tr>
					{#if opened === i.id && info}
						<tr class="prices-row"><td colspan="9"><RegionalPrices item={i} {info} /></td></tr>
					{/if}
				{:else}
					<tr><td colspan="9" class="muted">No items yet. Start with the rail pass (kind rail pass, price 1800, stock 30, 6 per batch, 150 more a batch), then a price lock (150).</td></tr>
				{/each}
			</tbody>
		</table>
	</div>

	<form class="card" onsubmit={save}>
		<h2>{editing ? `Edit ${form.name}` : 'New item'}</h2>
		<div class="grid-halves">
			<label class="field"><span>Kind</span>
				<select bind:value={form.kind} disabled={!!editing && !switchable(form.kind)}>{#if !editing || !switchable(form.kind)}<option value="ticket">rail pass</option><option value="price_lock">price lock</option>{/if}<option>physical</option><option value="digital">digital (emailed, no address)</option>{#if !editing || !switchable(form.kind)}<option>grant</option>{/if}</select>
			</label>
			<label class="field"><span>Name</span><input required bind:value={form.name} /></label>
			{#if form.kind === 'grant'}
				<label class="field"><span>Amount ($) <em>a piece; people can take several</em></span><input type="number" min="0.01" step="0.01" required bind:value={form.grant_dollars} /></label>
				{#if form.hourly}
					<label class="field"><span>Per approved hour ($) <em>sets the price</em></span><input type="number" min="0.01" step="0.01" required bind:value={form.grant_rate} /></label>
				{:else}
					<label class="field"><span>Price (tickets) <em>a piece</em></span><input type="number" min="1" required bind:value={form.price} /></label>
				{/if}
				<label class="check hourly"><input type="checkbox" bind:checked={form.hourly} /> Hourly rate: price it by the approved hours it's worth</label>
			{:else}
				<label class="field"><span>Price (tickets) {#if form.kind === 'ticket'}<em>the first batch</em>{:else if discountable(form.kind)}<em>before any discount</em>{/if}</span><input type="number" min="0" required bind:value={form.price} /></label>
			{/if}
			{#if discountable(form.kind)}
				<label class="field"><span>Discount (%) <em>empty = none{num(form.discount_percent) ? `; ${discounted(Number(form.price), Number(form.discount_percent))} tickets with it` : ''}</em></span><input type="number" min="1" max="99" step="1" bind:value={form.discount_percent} /></label>
				{#if num(form.discount_percent) != null}
					<label class="field"><span>Discount ends <em>empty = until you take it off</em></span><input type="datetime-local" bind:value={form.discount_ends} /></label>
				{/if}
			{/if}
			<label class="field"><span>Stock <em>{form.kind === 'grant' ? 'in pieces: the budget; empty = unlimited' : 'empty = unlimited'}</em></span><input type="number" min="0" bind:value={form.stock} /></label>
			{#if form.kind === 'ticket'}
				<label class="field"><span>Passes per batch <em>empty = one price</em></span><input type="number" min="1" bind:value={form.batch_size} /></label>
				<label class="field"><span>Each batch costs more by <em>tickets</em></span><input type="number" min="1" required={num(form.batch_size) != null} bind:value={form.batch_step} /></label>
			{/if}
			{#if !onePerPerson(form.kind) && form.kind !== 'grant'}
				<label class="field"><span>Max per person <em>empty = unlimited</em></span><input type="number" min="1" bind:value={form.max_per_user} /></label>
			{/if}
			<label class="field"><span>Order in shop <em>lower shows first</em></span><input type="number" step="1" bind:value={form.position} /></label>
			{#if !onePerPerson(form.kind)}
				<label class="field"><span>Category <em>for the shop's filters</em></span>
					<select bind:value={form.category}>
						<option value="">None</option>
						{#each Object.entries(CATEGORIES) as [key, label]}<option value={key}>{label}</option>{/each}
					</select>
				</label>
			{/if}
		</div>
		<div class="field">
			<span>Image <em>optional</em></span>
			<ImageDrop id="item-image" label="Drop an image here" bind:value={form.image_url} />
			<input type="url" aria-label="Image link" placeholder="or paste an image link" bind:value={form.image_url} />
		</div>
		<label class="field"><span>Description</span><textarea bind:value={form.description}></textarea></label>
		{#if !onePerPerson(form.kind)}
			<fieldset class="where">
				<legend>Where it can go <em>by the country of someone's Hack Club address</em></legend>
				<div class="where-row">
					<select bind:value={form.region_rule} aria-label="Where it can go">
						<option value="everywhere">Everywhere</option>
						<option value="only">Only available in…</option>
						<option value="except">Excluded from…</option>
					</select>
					{#if form.region_rule !== 'everywhere'}
						<input type="text" required aria-label="Countries" placeholder="Country codes, like US, CA" bind:value={form.region_countries} />
						<button type="button" class="btn small ghost" onclick={addEU}>Add the EU</button>
					{/if}
				</div>
				{#if form.region_rule !== 'everywhere'}
					{#if formCountries.length}
						<p class="small">
							{form.region_rule === 'only' ? 'Only people in' : 'Hidden from people in'}
							{formCountries.map((c) => countryName(c) ?? c).join(', ')}{form.region_rule === 'only' ? ' see it.' : '.'}
						</p>
					{/if}
					{#if unknownCountries.length}<p class="small callout warn">Not country codes: {unknownCountries.join(', ')}. Use two letters, like US, IN or DE.</p>{/if}
					<p class="small muted">People with no address from Hack Club Auth still see it. A physical item also can't be sent to an address typed at checkout whose country is a code it can't go to.</p>
				{/if}
			</fieldset>
		{/if}
		<label class="check"><input type="checkbox" bind:checked={form.active} /> In the shop (active)</label>
		{#if !onePerPerson(form.kind)}
			<label class="check"><input type="checkbox" bind:checked={form.emporium} /> Emporium: only sold in the Smugglers' Emporium, not the shop</label>
			<label class="check"><input type="checkbox" bind:checked={form.takes_coupons} /> Discount stamps work on it (10% off)</label>
		{/if}
		{#if form.kind === 'grant'}
			<fieldset class="where">
				<legend>HCB card grant <em>how it's sent from HCB; empty uses HCB's defaults</em></legend>
				<div class="grid-halves">
					<label class="field"><span>Purpose <em>30 characters; empty = the item's name</em></span><input maxlength="30" bind:value={form.hcb.purpose} /></label>
					<label class="field"><span>Expires after (days) <em>from when it's sent, up to 730; empty = HCB's default</em></span><input type="number" min="1" max="730" bind:value={form.hcb.expiry_days} /></label>
					<label class="field"><span>Merchant lock <em>HCB merchant IDs, comma-separated</em></span><input bind:value={form.hcb.merchant_lock} /></label>
					<label class="field"><span>Category lock <em>merchant categories, comma-separated</em></span><input placeholder="e.g. computer_software_stores" bind:value={form.hcb.category_lock} /></label>
					<label class="field"><span>Keyword lock <em>comma-separated</em></span><input bind:value={form.hcb.keyword_lock} /></label>
				</div>
				<label class="field"><span>Invite message <em>in HCB's email to them; empty = the default</em></span><textarea rows="2" bind:value={form.hcb.invite_message}></textarea></label>
				<label class="field"><span>Instructions <em>shown with the card; empty = the default</em></span><textarea rows="2" bind:value={form.hcb.instructions}></textarea></label>
				<label class="check"><input type="checkbox" bind:checked={form.hcb.one_time_use} /> One-time use: the card closes after its first purchase</label>
				<label class="check"><input type="checkbox" bind:checked={form.hcb.pre_authorization_required} /> They upload a screenshot of what they'll buy before the card works</label>
			</fieldset>
			<p class="small muted">People choose how many pieces; {fixedPrice(form) ? `a piece costs ${Number(form.price) || '–'} tickets` : `at ${session.me.stamps_per_hour} tickets an hour a piece costs ${Math.ceil((Number(form.grant_dollars) * session.me.stamps_per_hour) / Number(form.grant_rate)) || '–'} tickets`}. Grants aren't in the launch sale.</p>
		{/if}
		<div class="row">
			<button class="btn primary">{editing ? 'Save' : 'Create item'}</button>
			{#if editing}<button type="button" class="btn ghost" onclick={() => { editing = null; form = blank(); }}>Cancel</button>{/if}
		</div>
	</form>
</div>

<style>
	/* The grant pricing switch gets its own row in the form's grid. */
	.hourly { grid-column: 1 / -1; }
	.prices-btn { white-space: nowrap; }
	tr.open > td, .prices-row > td { background: var(--deep); }
	.prices-row > td { padding: 0 16px 12px; }
	.where { border: 0; padding: 0; margin: 0; display: flex; flex-direction: column; gap: 8px; }
	.where legend { padding: 0; margin-bottom: 6px; }
	.where legend em { color: var(--muted); font-style: normal; font-size: 0.85em; }
	.where-row { display: flex; flex-wrap: wrap; align-items: center; gap: 8px; }
	.where-row select { width: auto; }
	.where-row input { flex: 1 1 14em; width: auto; }
	.where p { margin: 0; }
</style>
