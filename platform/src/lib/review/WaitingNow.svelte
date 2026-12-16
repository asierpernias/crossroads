<script>
	// What's waiting in each queue now, from GET /review/insights: how many,
	// how long the oldest has waited (and which ship it is), and the median
	// and average wait. Software and hardware ships are separate rows, though
	// both are the first review. On the review page's Review stats tab and the
	// admin page's.
	import { STAGES } from '#lib/review.js';
	import { duration } from './period.js';

	let { waiting } = $props();
</script>

<ul class="queue">
	{#each waiting as w (w.stage)}
		<li>
			<a class="stage" href="/review?stage={w.stage}">{STAGES[w.stage].label}</a>
			<strong>{w.waiting}</strong>
			<span class="small muted">
				{#if w.waiting}
					Oldest {duration(w.oldest_wait_seconds)}: <a href="/review/{w.oldest_id}">{w.oldest_project}</a>.
					Median wait {duration(w.median_wait_seconds)}, average {duration(w.average_wait_seconds)}.
				{:else}
					Nothing waiting.
				{/if}
			</span>
		</li>
	{/each}
</ul>

<style>
	/* A row per queue, the count beside its name. */
	.queue { list-style: none; margin: 0; padding: 0; display: flex; flex-direction: column; gap: 10px; }
	.queue li { display: grid; grid-template-columns: minmax(0, 1fr) auto; gap: 0 12px; align-items: baseline; }
	.queue .stage { font-size: 20px; }
	.queue strong { font-size: 28px; font-weight: 400; line-height: 1; font-variant-numeric: tabular-nums; }
	.queue .small { grid-column: 1 / -1; overflow-wrap: anywhere; }
</style>
