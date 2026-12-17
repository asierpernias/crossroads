<script>
	// Reviewer bonuses, under the review dashboard: the daily and weekly
	// shipments (tickets for 3 reviews in a day and 10 in a week) and first
	// place (1.1x on reviews made alone in the week's lead). From GET
	// /review/bonuses; see backend/api/reviewbonuses.go. A soft reject counts
	// as a quarter of a review, a final check (fraud check or HQ sign-off) as
	// a half.
	import { onMount } from 'svelte';
	import { get } from '#lib/api.js';
	import { reviewCount } from '#lib/format.js';
	import ShipmentBox from './ShipmentBox.svelte';

	let data = $state(null);
	let error = $state('');
	let now = $state(Date.now());
	// Play a box's opening the first time someone sees it open.
	let opening = $state({ daily: false, weekly: false });

	// The last day and week whose box was seen open, so it opens once.
	const SEEN = 'crossroads.review-bonuses-seen';
	function seen() {
		try {
			return JSON.parse(localStorage.getItem(SEEN)) ?? {};
		} catch {
			return {};
		}
	}
	function remember(periods) {
		try {
			localStorage.setItem(SEEN, JSON.stringify({ ...seen(), ...periods }));
		} catch {
			// Without storage, it opens each time: no harm.
		}
	}

	async function load() {
		try {
			data = await get('/review/bonuses');
			error = '';
		} catch (e) {
			error = e.message;
			return;
		}
		const periods = { daily: data.today, weekly: data.week_start };
		const last = seen();
		opening = { daily: data.daily.given && last.daily !== periods.daily, weekly: data.weekly.given && last.weekly !== periods.weekly };
		remember(Object.fromEntries(Object.entries(periods).filter(([kind]) => data[kind].given)));
	}

	onMount(() => {
		load();
		const tick = setInterval(() => (now = Date.now()), 1000);
		return () => clearInterval(tick);
	});

	// When the day or the week is over, start the next (once each, whatever
	// the clocks say).
	const until = (iso) => (data ? Math.max(0, new Date(iso) - now) : 0);
	let reloadedFor = '';
	$effect(() => {
		if (!data) return;
		const over = [data.day_end, data.week_end].find((t) => until(t) === 0 && reloadedFor !== t);
		if (over) {
			reloadedFor = over;
			load();
		}
	});
	// "5d 8h", "8h 46m", "12m": the minutes are enough.
	function clock(ms) {
		const m = Math.floor(ms / 60000);
		const d = Math.floor(m / 1440);
		const h = Math.floor((m % 1440) / 60);
		return d ? `${d}d ${h}h` : h ? `${h}h ${m % 60}m` : `${m % 60}m`;
	}

	const reviews = (n) => `${reviewCount(n)} review${n === 1 ? '' : 's'}`;
	const tickets = (n) => `${n} ticket${n === 1 ? '' : 's'}`;
	const multiplier = $derived(data ? `${data.lead_pct / 100}×` : '1.1×');

	const shipments = $derived([
		{ kind: 'daily', title: 'Daily shipment', period: 'today', ...(data?.daily ?? { reviews: 0, goal: 3, tickets: 3 }) },
		{ kind: 'weekly', title: 'Weekly shipment', period: 'this week', ...(data?.weekly ?? { reviews: 0, goal: 10, tickets: 8 }) }
	]);
	// Only what the bar and the box don't say already.
	const waiting = (s) => s.earned && !s.given;

	// The race for first place: the leader and you, or you and whoever's
	// second when you lead. Bars are to scale with the longer one.
	const race = $derived.by(() => {
		if (!data) return [];
		const you = { name: 'You', reviews: data.weekly.reviews, you: true };
		if (data.you_lead) return [you, data.second].filter(Boolean);
		if (data.leader) return [data.leader, you];
		if (data.tied) return [{ name: 'Tied for first', reviews: data.top_reviews }, you];
		return [];
	});
	const longest = $derived(Math.max(0.25, ...race.map((r) => r.reviews)));
	// One short line under the bars: how far ahead or behind you are.
	const standing = $derived.by(() => {
		if (!data || !race.length) return '';
		if (data.you_lead) return data.second ? `In the lead by ${reviews(data.weekly.reviews - data.second.reviews)}.` : 'In the lead.';
		return `${reviews(data.behind)} to take the lead.`;
	});
</script>

{#if error}
	<p class="callout warn small">Couldn't load the bonuses: {error}</p>
{:else}
	<section class="bonuses" class:loading={!data} aria-label="Review bonuses">
		{#each shipments as s (s.kind)}
			<div class="part shipment" class:earned={s.earned}>
				<ShipmentBox open={!!s.given} animate={opening[s.kind]} tickets={s.tickets} label={s.title} />
				<div class="detail">
					<div class="head">
						<h2>{s.title}</h2>
						<span class="reward">{tickets(s.tickets)}</span>
					</div>
					<div
						class="bar"
						role="progressbar"
						aria-label="{s.title}: reviews {s.period}"
						aria-valuemin="0"
						aria-valuemax={s.goal}
						aria-valuenow={Math.min(s.reviews, s.goal)}
						aria-valuetext="{reviewCount(s.reviews)} of {s.goal}"
					>
						<span class="fill" style:width="{Math.min(s.reviews / s.goal, 1) * 100}%"></span>
					</div>
					<p class="count"><b>{reviewCount(s.reviews)}</b> of {s.goal} {s.period}{#if s.given}<span class="added">added</span>{/if}</p>
					{#if waiting(s)}<p class="status">Yours once an admin checks your trial reviews.</p>{/if}
				</div>
			</div>
		{/each}

		<div class="part lead" class:leading={data?.you_lead}>
			<div class="head">
				<h2 class="medal gold">First place</h2>
				<span class="reset">resets in <time datetime={data?.week_end}>{data ? clock(until(data.week_end)) : '–'}</time></span>
			</div>
			<p class="rule">Reviews you make while you lead the week pay <b>{multiplier}</b>.</p>
			{#if race.length}
				<ol class="race" aria-label="This week's lead">
					{#each race as r (r.name)}
						<li class:you={r.you}>
							<span class="who" title={r.name}>{r.name}</span>
							<span class="meter"><span class="run" style:width="{(r.reviews / longest) * 100}%"></span></span>
							<span class="n">{reviewCount(r.reviews)}</span>
						</li>
					{/each}
				</ol>
			{/if}
			{#if data && !race.length}
				<p class="standing">Nobody has reviewed yet this week.</p>
			{:else if data}
				<p class="standing">
					{standing}
					{#if data.lead_reviews}<span class="muted">{data.lead_reviews} of your reviews this week earned {multiplier}.</span>{/if}
				</p>
			{/if}
		</div>
	</section>
{/if}

<style>
	/* One surface of its own under the dashboard, built like it: parts
	   divided by rules. */
	.bonuses {
		display: grid;
		grid-template-columns: minmax(0, 1fr);
		margin-bottom: 16px;
		background: var(--row-bg);
		border-radius: var(--radius);
		overflow: hidden;
		transition: opacity 0.2s;
	}
	.loading { opacity: 0.55; }
	.part + .part { border-top: 1px solid var(--deep); }
	@media (min-width: 700px) {
		.bonuses { grid-template-columns: minmax(0, 1fr) minmax(0, 1fr); }
		.part:nth-child(2) { border-top: 0; border-left: 1px solid var(--deep); }
		.lead { grid-column: 1 / -1; }
	}
	@media (min-width: 1100px) {
		.bonuses { grid-template-columns: repeat(3, minmax(0, 1fr)); }
		.part + .part { border-top: 0; border-left: 1px solid var(--deep); }
		.lead { grid-column: auto; }
	}
	.part { display: flex; flex-direction: column; gap: 5px; padding: 10px 18px 12px; min-width: 0; }
	h2 { font-size: 24px; line-height: 1.1; }
	.head { display: flex; align-items: baseline; justify-content: space-between; gap: 4px 10px; flex-wrap: wrap; }
	p { margin: 0; }

	/* A shipment: its box, then how far along it is. */
	.shipment { flex-direction: row; align-items: center; gap: 16px; }
	.detail { flex: 1; display: flex; flex-direction: column; gap: 4px; min-width: 0; }
	.reward { font-size: 16px; color: var(--muted); white-space: nowrap; }
	.earned .reward { color: var(--good); }
	.bar { position: relative; height: 8px; margin-top: 2px; border-radius: 999px; background: var(--deep); overflow: hidden; }
	.fill { position: absolute; inset: 0 auto 0 0; border-radius: inherit; background: var(--info); transition: width 0.5s cubic-bezier(0.22, 1, 0.36, 1); }
	.earned .fill { background: var(--good); }
	.count { font-size: 16px; color: var(--muted); font-variant-numeric: tabular-nums; }
	.count b { font-size: 18px; font-weight: 400; color: var(--text); }
	.added { margin-left: 8px; color: var(--good); }
	.status { font-size: 16px; line-height: 1.25; color: var(--text); text-wrap: pretty; }

	/* First place: how it works, then the race to scale. */
	.reset { font-size: 16px; color: var(--muted); white-space: nowrap; }
	.reset time { color: var(--text); font-variant-numeric: tabular-nums; }
	.rule { font-size: 16px; line-height: 1.25; color: var(--muted); text-wrap: pretty; }
	.rule b { font-weight: 400; color: var(--text); }
	.race { list-style: none; margin: 2px 0 0; padding: 0; display: grid; grid-template-columns: minmax(0, max-content) minmax(60px, 1fr) auto; gap: 3px 10px; align-items: center; }
	.race li { display: contents; }
	.who { min-width: 0; max-width: 11em; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; font-size: 16px; color: var(--muted); }
	.meter { height: 8px; border-radius: 999px; background: var(--deep); overflow: hidden; }
	.run { display: block; height: 100%; min-width: 4px; border-radius: inherit; background: var(--head); transition: width 0.5s cubic-bezier(0.22, 1, 0.36, 1); }
	.you .run { background: var(--info); }
	.leading .you .run { background: var(--good); }
	.n { font-size: 16px; text-align: right; font-variant-numeric: tabular-nums; color: var(--muted); }
	.you .who, .you .n { color: var(--text); }
	.standing { font-size: 16px; line-height: 1.25; text-wrap: pretty; }

	@media (prefers-reduced-motion: reduce) {
		.fill, .run { transition: none; }
	}
</style>
