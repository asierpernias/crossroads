<script>
	// The admin page's Review stats: what's waiting in each queue now and how
	// long it's waited (WaitingNow, from GET /review/insights), how many
	// reviews each person made in a period, for paying reviewers (GET /admin/reviewer-stats and
	// /admin/reviews), then how they use the platform (Usage.svelte). A review is one decision
	// on a ship; see backend/db/queries/reviewstats.sql. Days run midnight to
	// midnight Eastern, and a finished period's counts never change.
	import { onMount } from 'svelte';
	import { get } from '../api.js';
	import { monday, today, dayLabel } from '../review/period.js';
	import PeriodPicker from '../review/PeriodPicker.svelte';
	import ReviewerCounts from '../review/ReviewerCounts.svelte';
	import WaitingNow from '../review/WaitingNow.svelte';
	import Usage from './Usage.svelte';

	let from = $state(monday(today()));
	let to = $state(today());
	let data = $state(null);
	let loading = $state(false);
	let error = $state('');
	// The queues now: the same whatever the period, so loaded once.
	let waiting = $state(null);
	let waitingError = $state('');

	const query = $derived(`from=${from}&to=${to}`);

	async function load() {
		loading = true;
		error = '';
		try {
			data = await get(`/admin/reviewer-stats?${query}`);
		} catch (e) {
			error = e.message;
		} finally {
			loading = false;
		}
	}
	onMount(load);
	onMount(async () => {
		try {
			waiting = (await get('/review/insights')).waiting;
		} catch (e) {
			waitingError = e.message;
		}
	});
</script>

<div class="stack">
	<section class="card waiting" aria-label="Waiting now">
		<div class="head">
			<h2>Waiting now</h2>
			<span class="small muted">Waits count from when a ship reached its queue. More on the review page's <a href="/review?stage=stats">Review stats</a>.</span>
		</div>
		{#if waitingError}
			<p class="callout warn">{waitingError}</p>
		{:else if waiting}
			<WaitingNow {waiting} />
		{:else}
			<p class="small muted">Loading…</p>
		{/if}
	</section>

	<PeriodPicker bind:from bind:to onchange={load} />

	<p class="small muted">
		A review is one decision on a ship: approving or rejecting it at the first review, passing or rejecting it at the fraud
		check, signing off or rejecting at HQ, or sending it back. Comments, notes and edits don't count, and Sidekick decisions
		count the same. Days run midnight to midnight Eastern time, and once a period is over its counts never change.
	</p>

	{#if error}<p class="callout warn">{error}</p>{/if}

	{#if data}
		<div class="card table-wrap" class:loading>
			<div class="summary">
				<div>
					<strong>{data.reviews.toLocaleString()}</strong> review{data.reviews === 1 ? '' : 's'} by
					<strong>{data.reviewers.length}</strong> {data.reviewers.length === 1 ? 'person' : 'people'},
					{dayLabel(data.from)}{data.from === data.to ? '' : ` to ${dayLabel(data.to)}`}
				</div>
				<div class="downloads">
					<a class="btn small ghost" href="/api/admin/reviewer-stats?{query}&format=csv" download>Counts (CSV)</a>
					<a class="btn small ghost" href="/api/admin/reviews?{query}&format=csv" download>Every review (CSV)</a>
				</div>
			</div>
			<ReviewerCounts reviewers={data.reviewers} {query} base="/admin" />
		</div>
	{/if}

	<!-- How reviewers use the platform, for the same days. -->
	<Usage {from} {to} />
</div>

<style>
	.waiting { display: flex; flex-direction: column; gap: 12px; padding: 14px 18px 16px; }
	.waiting h2 { font-size: 24px; line-height: 1.1; margin: 0; }
	.head { display: flex; align-items: baseline; justify-content: space-between; gap: 4px 10px; flex-wrap: wrap; }
	.loading { opacity: 0.55; transition: opacity 0.2s; }

	.summary { display: flex; flex-wrap: wrap; align-items: center; justify-content: space-between; gap: 10px; padding: 14px 16px; }
	.downloads { display: flex; flex-wrap: wrap; gap: 8px; }
</style>
