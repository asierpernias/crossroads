<script>
	// A reviewer's invoice for their reviews, ready to print or save as a PDF
	// (GET /review/compensation/invoices/{id}). Its owner or an admin can
	// see it.
	import { page } from '$app/state';
	import { get } from '#lib/api.js';
	import { money } from '#lib/format.js';

	let inv = $state(null);
	let error = $state('');

	$effect(() => {
		const id = page.params.id;
		get(`/review/compensation/invoices/${id}`)
			.then((got) => (inv = got))
			.catch((e) => (error = e.message));
	});

	const day = (d) => new Date(d + 'T00:00:00Z').toLocaleDateString('en-US', { weekday: 'short', month: 'short', day: 'numeric', year: 'numeric', timeZone: 'UTC' });
	const issued = (t) => new Date(t).toLocaleDateString('en-US', { month: 'long', day: 'numeric', year: 'numeric' });
	const STATUS = { open: 'Due', paid: 'Paid', canceled: 'Canceled' };
</script>

<svelte:head><title>{inv ? `Invoice ${inv.number}` : 'Invoice'}</title></svelte:head>

{#if error}
	<p class="callout warn">{error}</p>
{:else if inv}
	<div class="toolbar row between">
		<a class="btn small ghost" href="/review?stage=pay">Back to Compensation</a>
		<button class="btn small primary" onclick={() => window.print()}>Print or save as PDF</button>
	</div>
	<article class="invoice">
		<header>
			<div>
				<h1>Invoice</h1>
				<p class="number">{inv.number}</p>
			</div>
			<dl>
				<div><dt>Issued</dt><dd>{issued(inv.created_at)}</dd></div>
				<div><dt>Period</dt><dd>{inv.first_day === inv.last_day ? day(inv.first_day) : `${day(inv.first_day)} – ${day(inv.last_day)}`}</dd></div>
				<div><dt>Status</dt><dd>{STATUS[inv.status]}{inv.paid_at ? `, ${issued(inv.paid_at)}` : ''}</dd></div>
			</dl>
		</header>

		<section class="parties">
			<div>
				<h2>From</h2>
				<p>{inv.reviewer_name}<br />{inv.reviewer_email}{#if inv.reviewer_slack_id}<br />Slack: {inv.reviewer_slack_id}{/if}</p>
			</div>
			<div>
				<h2>Bill to</h2>
				<p>Hack Club<br />Crossroads</p>
			</div>
		</section>

		<p class="for">Project review services for Crossroads: reviewing shipped projects, paid per review (Eastern time).</p>

		<table>
			<thead>
				<tr><th>Date</th><th>Description</th><th class="num">Qty</th><th class="num">Rate</th><th class="num">Amount</th></tr>
			</thead>
			<tbody>
				{#each inv.lines as l}
					<tr>
						<td>{day(l.day)}</td>
						<td>{l.soft_reject ? 'Soft rejects' : (l.final_check ? 'Final checks (half a review)' : 'Reviews') + (l.crunch ? ', crunch rate' : '')}{l.lead ? ', first place (1.1×)' : ''}</td>
						<td class="num">{l.reviews}</td>
						<td class="num">{money(l.cents)}</td>
						<td class="num">{money(l.amount)}</td>
					</tr>
				{/each}
			</tbody>
			<tfoot>
				<tr><td colspan="2">Total</td><td class="num">{inv.reviews}</td><td></td><td class="num total">{money(inv.cents)}</td></tr>
			</tfoot>
		</table>
		<p class="small fine">All amounts in US dollars.</p>
	</article>
{:else}
	<p class="muted" role="status">Loading…</p>
{/if}

<style>
	.toolbar { max-width: 820px; margin: 0 auto 16px; }
	.between { justify-content: space-between; }
	/* Paper: dark on light, whatever the site theme. */
	.invoice {
		max-width: 820px;
		margin: 0 auto;
		padding: 48px 56px;
		background: #fff;
		color: #1d1d1f;
		border-radius: 12px;
		font-family: system-ui, -apple-system, 'Segoe UI', sans-serif;
		line-height: 1.45;
	}
	/* The site's text shadow is for light text on the dark backdrop, not paper. */
	.invoice, .invoice :global(*) { text-shadow: none; }
	@media (max-width: 640px) { .invoice { padding: 24px 18px; } }
	header { display: flex; flex-wrap: wrap; justify-content: space-between; gap: 16px 32px; border-bottom: 2px solid #1d1d1f; padding-bottom: 16px; }
	h1 { margin: 0; font-size: 2rem; letter-spacing: 0.02em; color: #1d1d1f; }
	.number { margin: 2px 0 0; color: #555; font-variant-numeric: tabular-nums; }
	dl { margin: 0; display: grid; gap: 4px; }
	dl div { display: flex; gap: 12px; justify-content: space-between; }
	dt { color: #666; }
	dd { margin: 0; text-align: right; }
	.parties { display: grid; grid-template-columns: repeat(auto-fit, minmax(220px, 1fr)); gap: 16px 32px; margin: 24px 0 8px; }
	h2 { margin: 0 0 4px; font-size: 0.8rem; text-transform: uppercase; letter-spacing: 0.08em; color: #666; }
	.parties p { margin: 0; overflow-wrap: anywhere; }
	.for { margin: 16px 0; color: #333; }
	table { width: 100%; border-collapse: collapse; font-variant-numeric: tabular-nums; }
	th, td { padding: 8px 6px; text-align: left; border-bottom: 1px solid #e3e3e3; color: #1d1d1f; background: none; }
	th { font-size: 0.8rem; text-transform: uppercase; letter-spacing: 0.06em; color: #666; }
	.num { text-align: right; }
	tfoot td { border-bottom: 0; border-top: 2px solid #1d1d1f; font-weight: 600; }
	.total { font-size: 1.2rem; }
	.fine { margin: 16px 0 0; color: #666; }

	@media print {
		:global(body *) { visibility: hidden; }
		.invoice, .invoice :global(*) { visibility: visible; }
		.invoice { position: absolute; inset: 0 auto auto 0; width: 100%; max-width: none; padding: 0; border-radius: 0; }
		.toolbar { display: none; }
	}
</style>
