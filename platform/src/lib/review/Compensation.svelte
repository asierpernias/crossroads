<script>
	// The review page's Compensation tab: what the viewer's reviews have
	// earned, a calendar of them (days turn green once they're paid), how
	// they're paid, and, for contractors paid in dollars, invoices.
	// GET /review/compensation, backend/api/compensation.go. With userId, an
	// admin sees that reviewer's tab as they see it, read only.
	// onload gets each answer (the admin view uses it for the name).
	let { userId = null, onload } = $props();
	const readOnly = $derived(userId != null);
	import { goto } from '$app/navigation';
	import { api, get } from '#lib/api.js';
	import { dayRange, money } from '#lib/format.js';

	// Where reviewers ask to be set up as contractors.
	const RAILYARD = 'https://hackclub.slack.com/app_redirect?channel=crossroads-railyard';

	let data = $state(null);
	let error = $state('');
	let busy = $state(false);
	let methodNote = $state(''); // why changing it didn't work
	let tip = $state(null); // { day, x, y, below, side } for the calendar's tooltip
	let pinned = $state(null); // a day whose details stay open (clicked or tapped)
	let focusDay = $state(null); // the day the keyboard is on: the calendar is one tab stop

	async function load() {
		error = '';
		try {
			data = await get(readOnly ? `/admin/reviewer-pay/reviewers/${userId}/compensation` : '/review/compensation');
			onload?.(data);
		} catch (e) {
			error = e.message;
		}
	}
	load();

	const usd = $derived(data?.method === 'usd');
	const tickets = (n) => `${n.toLocaleString()} ticket${n === 1 ? '' : 's'}`;

	async function setMethod(method) {
		methodNote = '';
		busy = true;
		try {
			await api('PUT', '/review/compensation/method', { method });
			await load();
		} catch (e) {
			methodNote = e.message;
		} finally {
			busy = false;
		}
	}

	async function invoice() {
		busy = true;
		error = '';
		try {
			const inv = await api('POST', '/review/compensation/invoices');
			// Same tab: a new window opened after a wait gets popup-blocked.
			await goto(`/review/invoices/${inv.id}`);
		} catch (e) {
			error = e.message;
		} finally {
			busy = false;
		}
	}

	async function cancel(inv) {
		if (!confirm(`Cancel invoice ${inv.number}? Its reviews go back to not paid yet, so they can go on your next invoice.`)) return;
		busy = true;
		try {
			await api('POST', `/review/compensation/invoices/${inv.id}/cancel`);
			await load();
		} catch (e) {
			error = e.message;
		} finally {
			busy = false;
		}
	}

	// ---- The calendar: a column a week, Sunday at the top, like GitHub's. ----
	const DAY = 86_400_000;
	const iso = (ms) => new Date(ms).toISOString().slice(0, 10);
	const ms = (day) => Date.parse(day + 'T00:00:00Z');
	const todayET = new Date().toLocaleDateString('en-CA', { timeZone: 'America/New_York' });

	const byDay = $derived(new Map((data?.days ?? []).map((d) => [d.day, d])));
	const weeks = $derived.by(() => {
		if (!data) return [];
		const end = ms(todayET);
		// At least 12 weeks, and back to the first review. It opens on today.
		let start = Math.min(end - 12 * 7 * DAY, data.days.length ? ms(data.days[0].day) : end);
		start -= new Date(start).getUTCDay() * DAY; // back to Sunday
		const out = [];
		for (let w = start; w <= end; w += 7 * DAY) {
			out.push(Array.from({ length: 7 }, (_, i) => {
				const at = w + i * DAY;
				return at > end ? null : iso(at);
			}));
		}
		return out;
	});
	const firstDay = $derived(weeks[0]?.[0]);
	// Month labels over the week a month starts in.
	const months = $derived(
		weeks.map((week, i) => {
			const first = week.find((d) => d && d.endsWith('-01')) ?? (i === 0 ? week[0] : null);
			return first ? new Date(first + 'T00:00:00Z').toLocaleDateString(undefined, { month: 'short', timeZone: 'UTC' }) : '';
		})
	);

	// A day's state: not paid yet wins, then on an invoice, then waiting, then
	// paid. A day only shows as paid once all of it is.
	const stateOf = (d) => (!d ? 'none' : d.owed ? 'owed' : d.invoiced ? 'invoiced' : d.held || d.trial ? 'held' : 'paid');
	const levelOf = (n) => (n >= 11 ? 4 : n >= 6 ? 3 : n >= 3 ? 2 : 1);
	const STATES = [
		['paid', 'Paid'],
		['owed', 'Not paid yet'],
		['invoiced', 'On an invoice'],
		['held', 'Waiting (trial or HQ check)']
	];
	const plural = (n, word) => `${n} ${word}${n === 1 ? '' : 's'}`;

	// Crunch periods a day overlaps (Eastern days, so near enough by date).
	const crunchOn = (day) =>
		(data?.rates.crunches ?? []).filter((c) => {
			const from = new Date(c.starts_at).toLocaleDateString('en-CA', { timeZone: 'America/New_York' });
			const to = new Date(c.ends_at).toLocaleDateString('en-CA', { timeZone: 'America/New_York' });
			return day >= from && day <= to;
		});

	const longDay = (day) => new Date(day + 'T00:00:00Z').toLocaleDateString(undefined, { weekday: 'short', month: 'short', day: 'numeric', timeZone: 'UTC' });
	// What a day is, in words: the tooltip, and what a screen reader hears.
	function lines(day) {
		const d = byDay.get(day);
		if (!d) return [];
		const out = [[plural(d.reviews, 'review'), d.soft_rejects && plural(d.soft_rejects, 'soft reject'), d.final_checks && plural(d.final_checks, 'final check')].filter(Boolean).join(', ')];
		out.push([d.paid && `${d.paid} paid`, d.owed && `${d.owed} not paid yet`, d.invoiced && `${d.invoiced} on an invoice`,
			d.held && `${d.held} waiting for an HQ check`, d.trial && `${d.trial} trial`].filter(Boolean).join(', '));
		const worth = [d.tickets && tickets(d.tickets), d.cents && money(d.cents)].filter(Boolean).join(' + ');
		if (worth) out.push(worth);
		if (d.lead) out.push(`${d.lead} in first place, at ${data.rates.lead_pct / 100}×`);
		for (const c of crunchOn(day)) out.push(`${c.name}: crunch rate`);
		return out;
	}
	const describe = (day) => `${longDay(day)}: ${byDay.get(day) ? lines(day).join('. ') : 'no reviews'}.`;

	// The tooltip sits outside the scrolling grid, so it's never cut off:
	// above the day, or below it for the top rows, and kept inside the card.
	let wrap;
	function show(el, day, row) {
		const cell = el.getBoundingClientRect();
		const box = wrap.getBoundingClientRect();
		const x = cell.left - box.left + cell.width / 2;
		tip = { day, x, below: row < 3, y: row < 3 ? cell.bottom - box.top : cell.top - box.top,
			side: x < 120 ? 'left' : x > box.width - 120 ? 'right' : 'mid' };
	}
	const hide = () => {
		tip = pinned ? tip : null;
	};
	function pin(el, day, row) {
		pinned = pinned === day ? null : day;
		if (pinned) show(el, day, row);
		else tip = null;
	}

	// One tab stop; arrows move a day or a week, Home and End to the ends.
	const shift = (day, n) => iso(ms(day) + n * DAY);
	function onKey(e) {
		const step = { ArrowUp: -1, ArrowDown: 1, ArrowLeft: -7, ArrowRight: 7 }[e.key];
		let next = step ? shift(focusDay, step) : e.key === 'Home' ? firstDay : e.key === 'End' ? todayET : e.key === 'Escape' ? null : undefined;
		if (e.key === 'Escape') {
			pinned = tip = null;
			return;
		}
		if (next === undefined) return;
		e.preventDefault();
		if (next < firstDay || next > todayET) return;
		focusDay = next;
		wrap.querySelector(`[data-day="${next}"]`)?.focus();
	}
	// Opens on today, the end that matters; the past scrolls in from the left.
	function toToday(node) {
		node.scrollLeft = node.scrollWidth;
	}
	const totals = $derived(
		(data?.days ?? []).reduce((t, d) => ({ reviews: t.reviews + d.reviews, paid: t.paid + d.paid, owed: t.owed + d.owed,
			invoiced: t.invoiced + d.invoiced, held: t.held + d.held + d.trial }), { reviews: 0, paid: 0, owed: 0, invoiced: 0, held: 0 })
	);

	const crunchNow = $derived((data?.rates.crunches ?? []).filter((c) => Date.parse(c.ends_at) > Date.now()));
	const when = (t) => new Date(t).toLocaleString(undefined, { weekday: 'short', month: 'short', day: 'numeric', hour: 'numeric', minute: '2-digit' });
</script>

<div class="stack">
	{#if error}<p class="callout warn small" role="alert">{error}</p>{/if}

	{#if data?.state === 'locked'}
		<section class="card locked">
			<h2>Do your trial reviews first</h2>
			<p>
				Your first {data.trial.needed} reviews are trial reviews. When you've done them, an admin looks them over and you get
				<b>{tickets(data.trial.tickets)}</b> for them. After that, you can see your pay here.
			</p>
			<div class="progress" role="progressbar" aria-valuemin="0" aria-valuemax={data.trial.needed} aria-valuenow={data.trial.done} aria-label="Trial reviews done">
				<span style="width: {(data.trial.done / data.trial.needed) * 100}%"></span>
			</div>
			<div class="row between">
				<p class="small muted">{data.trial.done} of {data.trial.needed} done.</p>
				{#if !readOnly}<a class="btn primary small" href="/review?stage=review">Go to the review queue</a>{/if}
			</div>
		</section>
	{:else if data}
		<section class="card pay">
			<div class="summary">
				<div class="headline">
					{#if data.state === 'trial_check'}
						<h2>You've finished your {data.trial.needed} trial reviews.</h2>
						<p>
							An admin will look them over. Then you get <b>{tickets(data.trial.tickets)}</b> for them{#if data.held_for_trial}, and the
								{plural(data.held_for_trial, 'review')} you've done since are paid too{/if}. Keep reviewing in the meantime.
						</p>
					{:else if usd}
						{#if data.owed.cents}
							<h2>You've earned <b>{money(data.owed.cents)}</b> that you haven't invoiced yet.</h2>
							<p class="muted">For {plural(data.owed.reviews, 'review')}. Make an invoice to get paid.</p>
						{:else}
							<h2>Nothing to invoice right now.</h2>
							<p class="muted">New reviews show up here as you make them.</p>
						{/if}
					{:else if data.owed.tickets}
						<h2>You've earned <b>{tickets(data.owed.tickets)}</b> that haven't been paid yet.</h2>
						<p class="muted">
							For {plural(data.owed.reviews, 'review')}.
							{data.auto_pay_tickets ? 'Tickets are paid automatically after each day ends (Eastern time).' : 'An admin pays tickets out; the days turn green when they do.'}
						</p>
					{:else}
						<h2>You're all paid up.</h2>
						<p class="muted">New reviews show up here as you make them.</p>
					{/if}
				</div>
				{#if usd && data.owed.cents && data.state === 'open' && !readOnly}
					<button class="btn primary" disabled={busy} onclick={invoice}>Invoice for {money(data.owed.cents)}</button>
				{/if}
				<dl class="facts">
					{#if data.invoiced_cents}<div><dt>On an open invoice</dt><dd>{money(data.invoiced_cents)}</dd></div>{/if}
					{#if data.held_for_check}
						<div><dt>Waiting for an HQ check</dt><dd>{plural(data.held_for_check, 'hard reject')}, paid as {data.held_for_check === 1 ? 'a full review' : 'full reviews'} if HQ agrees</dd></div>
					{/if}
					<div><dt>Paid so far</dt><dd>{[data.paid_tickets && tickets(data.paid_tickets), data.paid_cents && money(data.paid_cents)].filter(Boolean).join(' + ') || 'Nothing yet'}</dd></div>
				</dl>
			</div>

			<div class="cal" bind:this={wrap}>
				<div class="cal-scroll" use:toToday>
					<!-- svelte-ignore a11y_interactive_supports_focus -->
					<div class="grid" style="--weeks: {weeks.length}" role="group" aria-label="Your reviews by day. Use the arrow keys to move between days." onkeydown={onKey} onmouseleave={hide}>
						{#each months as m, i}<span class="month" style="grid-column: {i + 2}" aria-hidden="true">{m}</span>{/each}
						{#each ['', 'Mon', '', 'Wed', '', 'Fri', ''] as label, row}<span class="wd" style="grid-row: {row + 2}" aria-hidden="true">{label}</span>{/each}
						{#each weeks as week, w}
							{#each week as day, row}
								{#if day}
									{@const d = byDay.get(day)}
									<button
										type="button"
										data-day={day}
										class="cell {stateOf(d)} l{d ? levelOf(d.reviews) : 0}"
										class:pinned={pinned === day}
										style="grid-column: {w + 2}; grid-row: {row + 2}"
										tabindex={day === (focusDay ?? todayET) ? 0 : -1}
										aria-label={describe(day)}
										aria-pressed={pinned === day}
										onmouseenter={(e) => !pinned && show(e.currentTarget, day, row)}
										onfocus={(e) => {
											focusDay = day;
											show(e.currentTarget, day, row);
										}}
										onblur={hide}
										onclick={(e) => pin(e.currentTarget, day, row)}
									></button>
								{/if}
							{/each}
						{/each}
					</div>
				</div>
				{#if tip}
					<div class="tip {tip.side}" class:below={tip.below} style="left: {tip.x}px; top: {tip.y}px" aria-hidden="true">
						<b>{longDay(tip.day)}</b>
						{#if byDay.get(tip.day)}
							{#each lines(tip.day) as line, i}<span class:muted={i === 1}>{line}</span>{/each}
						{:else}
							<span class="muted">No reviews</span>
						{/if}
					</div>
				{/if}
				<div class="key">
				<div class="legend small muted">
					{#each STATES as [state, label]}<span><i class="cell {state} l2" aria-hidden="true"></i>{label}</span>{/each}
					<span class="scale" aria-label="Brighter means more reviews that day">Fewer {#each [1, 2, 3, 4] as l}<i class="cell paid l{l}" aria-hidden="true"></i>{/each} More</span>
				</div>
				{#if totals.reviews}
					<p class="small cal-sum">
						{plural(totals.reviews, 'review')} in all: {[totals.paid && `${totals.paid} paid`, totals.owed && `${totals.owed} not paid yet`,
							totals.invoiced && `${totals.invoiced} on an invoice`, totals.held && `${totals.held} waiting`].filter(Boolean).join(', ')}.
						<span class="muted">Click a day to keep its details open.</span>
					</p>
				{/if}
				</div>
			</div>

			<div class="split">
				<div class="stack-sm">
					<h3>How you're paid</h3>
					<div class="row" role="radiogroup" aria-label="How you're paid">
						<label class="check"><input type="radio" name="method" checked={data.method === 'tickets'} disabled={busy || readOnly} onchange={() => setMethod('tickets')} /> Tickets</label>
						<label class="check" class:unavailable={!data.usd_enabled}>
							<input type="radio" name="method" checked={data.method === 'usd'} disabled={busy || readOnly || !data.usd_enabled} aria-describedby={data.usd_enabled ? undefined : 'usd-hint'} onchange={() => setMethod('usd')} /> Dollars
						</label>
					</div>
					{#if methodNote}<p class="callout warn small" role="alert">{methodNote}</p>{/if}
					{#if !data.usd_enabled}
						<p id="usd-hint" class="small muted">Dollars are only for reviewers set up as contractors. To be set up, ask in <a href={RAILYARD} target="_blank" rel="noreferrer">#crossroads-railyard</a>.</p>
					{:else if usd}
						<p class="small muted">As a contractor, you invoice for what you've earned. An invoice locks in its reviews and amount. When it's paid, its days turn green.</p>
					{:else}
						<p class="small muted">Tickets go straight into your balance{data.auto_pay_tickets ? ', automatically after each day ends' : ' when an admin pays them'}.</p>
					{/if}
				</div>
				<div class="stack-sm">
					<h3>Rates</h3>
					<p class="small">
						A review: <b>{tickets(data.rates.tickets)}</b> or <b>{money(data.rates.cents)}</b>.
						A soft reject (the maker can fix the project and ship it again): {tickets(data.rates.soft_tickets)} or {money(data.rates.soft_cents)}.
						A hard reject (for fraud: the project can't be shipped again) is paid as a full review once HQ or an admin agrees with it.
						A final check (a decision at the fraud check or HQ sign-off) is half a review.
						A review made while you're alone in first place for the week pays <b>{data.rates.lead_pct / 100}×</b>; each day's pay is rounded once.
						Each review keeps the rate it was made at.
					</p>
					{#each crunchNow as c (c.id)}
						<p class="small crunch">
							<b>{c.name}</b>: {tickets(c.tickets_per_review)} or {money(c.cents_per_review)} a review, {when(c.starts_at)} to {when(c.ends_at)}.
						</p>
					{/each}
				</div>
			</div>

			{#if usd || data.invoices.length}
				<div class="invoices stack-sm">
					<div class="row between">
						<h3>Invoices</h3>
					</div>
					{#if data.invoices.length}
						<div class="table-wrap">
						<table>
							<thead><tr><th>Invoice</th><th>Days</th><th class="num">Reviews</th><th class="num">Amount</th><th>Status</th><th></th></tr></thead>
							<tbody>
								{#each data.invoices as inv (inv.id)}
									<tr>
										<td class="nowrap"><a href="/review/invoices/{inv.id}" target="_blank" rel="noopener">{inv.number}</a></td>
										<td class="small nowrap">{dayRange(inv.first_day, inv.last_day)}</td>
										<td class="num">{inv.reviews}</td>
										<td class="num">{money(inv.cents)}</td>
										<td><span class="badge nowrap {inv.status === 'paid' ? 'good' : inv.status === 'open' ? 'info' : ''}">{inv.status === 'open' ? 'Waiting to be paid' : inv.status === 'paid' ? 'Paid' : 'Canceled'}</span></td>
										<td>{#if inv.status === 'open' && !readOnly}<button class="link-btn small" disabled={busy} onclick={() => cancel(inv)}>Cancel</button>{/if}</td>
									</tr>
								{/each}
							</tbody>
						</table>
						</div>
					{:else}
						<p class="small muted">No invoices yet. Make one for what you're owed; it opens ready to print or save as a PDF.</p>
					{/if}
				</div>
			{/if}
		</section>
	{:else if !error}
		<p class="muted" role="status">Loading…</p>
	{/if}
</div>

<style>
	.locked { display: flex; flex-direction: column; gap: 10px; max-width: 640px; }
	.locked h2, .locked p { margin: 0; }
	.locked .between { justify-content: space-between; align-items: center; gap: 12px; }
	.progress { height: 10px; border-radius: 999px; background: var(--deep); overflow: hidden; }
	.progress span { display: block; height: 100%; background: var(--good); border-radius: inherit; }

	/* One surface, sections divided by rules. */
	.pay { display: flex; flex-direction: column; gap: 0; padding: 0; }
	.pay > * { padding: 18px 22px; }
	.pay > * + * { border-top: 1px solid var(--line, rgb(255 255 255 / 0.12)); }
	h3 { margin: 0; font-size: 1rem; }

	.summary { display: grid; grid-template-columns: minmax(0, 1fr) auto; align-items: center; gap: 14px 32px; }
	@media (max-width: 640px) { .summary { grid-template-columns: minmax(0, 1fr); } }
	.headline { display: flex; flex-direction: column; gap: 4px; max-width: 62ch; }
	.headline h2 { margin: 0; font-size: 1.5rem; line-height: 1.25; font-weight: 400; text-wrap: balance; }
	.headline h2 b { font-weight: 700; font-variant-numeric: tabular-nums; white-space: nowrap; }
	.headline p { margin: 0; }
	.facts { grid-column: 1 / -1; display: flex; flex-wrap: wrap; gap: 10px 28px; margin: 0; }
	.facts div { display: flex; flex-direction: column; }
	.facts dt { color: var(--muted); font-size: 0.8rem; }
	.facts dd { margin: 0; font-variant-numeric: tabular-nums; }

	/* The grid, and beside it on wide screens what it means. */
	.cal { position: relative; display: grid; grid-template-columns: minmax(0, 1fr); gap: 12px 40px; align-items: start; }
	@media (min-width: 900px) {
		.cal { grid-template-columns: auto minmax(0, 1fr); }
		.key .legend { flex-direction: column; align-items: flex-start; margin-top: 1.6em; }
		.key .legend .scale { margin-left: 0; }
	}
	.cal-scroll { overflow-x: auto; padding-bottom: 4px; scrollbar-width: thin; scrollbar-color: var(--deep) transparent; }
	.grid {
		display: grid;
		grid-template-columns: 2.2em repeat(var(--weeks), 16px);
		grid-template-rows: 1.4em repeat(7, 16px);
		gap: 3px;
		width: max-content;
	}
	.month { grid-row: 1; font-size: 0.72rem; color: var(--muted); white-space: nowrap; }
	.wd { grid-column: 1; font-size: 0.68rem; color: var(--muted); line-height: 16px; }
	/* A day: its state is the colour, at 3:1 or more against the card, and
	   brighter for more reviews (this is a dark page). On an invoice also has a
	   hollow centre, and waiting stripes. */
	.cell {
		--c: var(--deep);
		position: relative;
		display: inline-block;
		width: 16px;
		height: 16px;
		padding: 0;
		border: 0;
		border-radius: 3px;
		background: var(--c);
		cursor: pointer;
		vertical-align: middle;
	}
	.cell.none { background: color-mix(in srgb, var(--text) 11%, transparent); cursor: default; }
	.cell.paid { --c: var(--good); }
	.cell.owed { --c: var(--warn); }
	.cell.invoiced { --c: var(--info); }
	.cell.held { --c: var(--faint); }
	.cell.l1 { background: color-mix(in srgb, var(--c) 85%, var(--deep)); }
	.cell.l2 { background: var(--c); }
	.cell.l3 { background: color-mix(in srgb, var(--c) 78%, var(--text)); }
	.cell.l4 { background: color-mix(in srgb, var(--c) 58%, var(--text)); }
	.cell.invoiced::after {
		content: '';
		position: absolute;
		inset: 3px;
		border-radius: 1px;
		background: rgb(0 0 0 / 0.45);
	}
	.cell.held { background-image: repeating-linear-gradient(135deg, rgb(0 0 0 / 0.35) 0 2px, transparent 2px 4px); }
	.cell:focus-visible, .cell.pinned { outline: 2px solid var(--text); outline-offset: 1px; }
	.tip {
		position: absolute;
		z-index: 3;
		transform: translate(-50%, calc(-100% - 8px));
		display: flex;
		flex-direction: column;
		gap: 2px;
		padding: 8px 10px;
		border-radius: 10px;
		background: var(--navy);
		box-shadow: 0 6px 20px rgb(0 0 0 / 0.35);
		font-size: 0.8rem;
		white-space: nowrap;
		pointer-events: none;
	}
	.tip.left { transform: translate(-14px, calc(-100% - 8px)); }
	.tip.right { transform: translate(calc(-100% + 14px), calc(-100% - 8px)); }
	.tip.below { transform: translate(-50%, 8px); }
	.tip.left.below { transform: translate(-14px, 8px); }
	.tip.right.below { transform: translate(calc(-100% + 14px), 8px); }
	.legend { display: flex; flex-wrap: wrap; align-items: center; gap: 6px 16px; }
	.legend .cell { width: 14px; height: 14px; }
	.legend > span { display: inline-flex; align-items: center; gap: 6px; }
	.legend .cell { cursor: default; }
	.legend .scale { gap: 3px; margin-left: auto; }
	.cal-sum { margin: 12px 0 0; max-width: 46ch; }

	.split { display: grid; grid-template-columns: repeat(auto-fit, minmax(260px, 1fr)); gap: 18px 32px; }
	.split p { margin: 0; }
	.crunch { color: var(--warn); }
	.unavailable { color: var(--muted); cursor: not-allowed; }

	.invoices table { width: 100%; }
	.nowrap { white-space: nowrap; }
	.num { text-align: right; font-variant-numeric: tabular-nums; }
	.between { justify-content: space-between; align-items: center; }
</style>
