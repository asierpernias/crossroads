<script>
	import { onMount } from 'svelte';
	import { api, get } from '../api.js';
	import { date, money } from '../format.js';
	import { isSuperadmin } from '../session.svelte.js';

	// Shop orders: everything but grants. The Orders tab's grants (Grants.svelte)
	// shows grant orders with this and grants, telling it when they change.
	let { grants = false, onchange = () => {} } = $props();

	const KINDS = grants ? { grant: 'grant' } : { physical: 'physical', digital: 'digital', ticket: 'rail pass', price_lock: 'price lock' };
	const kindLabel = (k) => KINDS[k] ?? k;

	let status = $state('pending');
	let kind = $state('');
	let sort = $state('id');
	let orders = $state([]);
	let notes = $state({});
	let msg = $state(null);
	let busy = $state(false);

	// Whether grants can be sent through HCB from here (backend/api/hcbgrants.go).
	let hcb = $state(null);
	async function load() {
		try {
			[orders, hcb] = await Promise.all([get('/admin/orders' + (status ? `?status=${status}` : '')), get('/admin/hcb').catch(() => null)]);
		} catch (e) {
			msg = { tone: 'warn', text: e.message };
		}
	}
	const canSend = $derived(!!hcb?.available && !!hcb?.connected);
	onMount(load);

	// One row per order, except that a person's pending orders of one grant
	// item stack into one row, so they're sent as a single HCB card grant
	// (each item has its own card grant settings). Orders already on an HCB
	// grant that's still being sent, or needs checking, stack by that grant.
	// The stack sits where its first order would.
	const rows = $derived.by(() => {
		const out = [];
		const stacks = new Map();
		for (const o of orders) {
			if (grants !== (o.item.kind === 'grant') || (kind && o.item.kind !== kind)) continue;
			if (o.status === 'pending' && o.item.kind === 'grant') {
				const key = o.hcb_grant ? `hcb-${o.hcb_grant.id}` : `grants-${o.user.id}-${o.item.id}`;
				let row = stacks.get(key);
				if (!row) {
					row = { key, kind: 'grant', user: o.user, orders: [], grant: o.hcb_grant };
					stacks.set(key, row);
					out.push(row);
				}
				row.orders.push(o);
			} else {
				out.push({ key: `order-${o.id}`, kind: o.item.kind, user: o.user, orders: [o] });
			}
		}
		if (sort === 'kind') {
			out.sort((a, b) => kindLabel(a.kind).localeCompare(kindLabel(b.kind)) || a.orders[0].id - b.orders[0].id);
		}
		return out;
	});

	const sum = (os, f) => os.reduce((n, o) => n + (f(o) ?? 0), 0);

	async function set(row, s) {
		const os = row.orders;
		const ids = os.map((o) => `#${o.id}`).join(', ');
		const refund = os[0].status === 'fulfilled';
		const verb = refund ? 'Refund' : 'Cancel';
		// One that went out on an HCB grant: the money has to come back first,
		// and a superadmin says it has.
		const grant = os[0].hcb_grant?.status === 'sent' ? os[0].hcb_grant : null;
		if (refund && grant) {
			if (!isSuperadmin()) {
				msg = { tone: 'warn', text: `This went out as HCB card grant ${grant.hcb_id}. Cancel or withdraw it on HCB first, then ask a superadmin to refund it.` };
				return;
			}
			if (!confirm(`Order ${ids} went out as HCB card grant ${grant.hcb_id} (${money(grant.amount_cents)}, for all its orders). Has the money been recovered on HCB, by cancelling or withdrawing the grant? Only then refund it: ${row.user.name} gets ${sum(os, (o) => o.price)} tickets back.`)) return;
		} else if (s === 'cancelled' && !confirm(`${verb} order${os.length > 1 ? 's' : ''} ${ids}? ${row.user.name} gets ${sum(os, (o) => o.price)} tickets back.${refund ? ' It was already fulfilled, so get back anything that was sent first.' : ''}`)) return;
		msg = null;
		busy = true;
		let done = 0;
		try {
			for (const o of os) {
				await api('PATCH', `/admin/orders/${o.id}`, { status: s, notes: notes[row.key] || undefined, hcb_recovered: grant ? true : undefined });
				done++;
			}
			msg = { tone: 'good', text: `Order${os.length > 1 ? 's' : ''} ${ids} ${refund ? 'refunded' : s}.` };
		} catch (e) {
			msg = { tone: 'warn', text: done ? `${done} of ${os.length} orders ${s}, then: ${e.message}` : e.message };
		} finally {
			busy = false;
			await load();
			onchange();
		}
	}
	async function sendHCB(row) {
		const os = row.orders;
		const amount = money(sum(os, (o) => o.grant_cents));
		if (!confirm(`Send ${amount} to ${row.user.email} now, as an HCB card grant from ${hcb.org}? HCB takes the money out of the org and emails them straight away.`)) return;
		msg = null;
		busy = true;
		try {
			const g = await api('POST', '/admin/hcb/grants', { order_ids: os.map((o) => o.id) });
			if (g.status === 'sent') msg = { tone: 'good', text: `Sent ${amount} to ${g.email} as ${g.hcb_id}.` };
			else if (g.status === 'failed') msg = { tone: 'warn', text: `HCB turned it down, so nothing was sent: ${g.error}` };
			else msg = { tone: 'warn', text: `${g.error} Settle it under To check.` };
		} catch (e) {
			msg = { tone: 'warn', text: e.message };
		} finally {
			busy = false;
			await load();
			onchange();
		}
	}
	const address = (a) => (a ? [a.name, a.line_1, a.line_2, a.city, a.state, a.postal_code, a.country].filter(Boolean).join(', ') : '–');
</script>

<div class="stack">
	<div class="row">
		<select bind:value={status} onchange={load} style="max-width: 180px" aria-label="Status">
			<option value="pending">Pending</option><option value="fulfilled">Fulfilled</option><option value="cancelled">Cancelled</option><option value="">All</option>
		</select>
		{#if !grants}
			<select bind:value={kind} style="max-width: 180px" aria-label="Type">
				<option value="">All types</option>
				{#each Object.entries(KINDS) as [k, label]}<option value={k}>{label}</option>{/each}
			</select>
			<select bind:value={sort} style="max-width: 180px" aria-label="Sort">
				<option value="id">Sort by order #</option><option value="kind">Sort by type</option>
			</select>
		{/if}
	</div>
	{#if msg}<p class="callout {msg.tone} small">{msg.text}</p>{/if}
	{#if rows.length}
		<div class="card table-wrap">
			<table>
				<thead><tr><th>#</th><th>Who</th>{#if !grants}<th>Type</th>{/if}<th>Item</th><th>Paid</th><th>Ordered</th>{#if !grants}<th>Ship to</th>{/if}<th>Status</th><th></th></tr></thead>
				<tbody>
					{#each rows as row (row.key)}
						{@const o = row.orders[0]}
						{@const stacked = row.orders.length > 1}
						<tr>
							<td class="small">{row.orders.map((x) => x.id).join(', ')}</td>
							<td class="small">{row.user.name}<br /><span class="muted">{row.user.email}</span></td>
							{#if !grants}<td class="small">{kindLabel(row.kind)}</td>{/if}
							<td>
								{#if stacked}
									{row.orders.length} grants · {money(sum(row.orders, (x) => x.grant_cents))} in all
									<div class="small muted">
										{#each row.orders as x}<div>#{x.id} {x.item.name}: {money(x.grant_cents)}</div>{/each}
									</div>
								{:else}
									{o.item.name}{#if o.grant_cents}<div class="small muted">{money(o.grant_cents)}</div>{/if}
								{/if}
							</td>
							<td>{sum(row.orders, (x) => x.price)}</td>
							<td class="small">{date(o.created_at)}{stacked ? ` – ${date(row.orders.at(-1).created_at)}` : ''}</td>
							{#if !grants}<td class="small">{address(o.shipping_address)}</td>{/if}
							<td class="small">{o.status}{o.notes ? ` · ${o.notes}` : ''}{#if o.hcb_grant}<div class="muted">HCB grant #{o.hcb_grant.id}: {o.hcb_grant.hcb_id ?? o.hcb_grant.status}</div>{/if}</td>
							<td>
								{#if row.grant && o.status === 'pending'}
									<p class="small muted">HCB grant #{row.grant.id} is {row.grant.status}.{row.grant.needs_checking ? ' Check HCB and settle it under To check.' : ''}</p>
								{:else if o.status === 'pending'}
									<div class="stack-sm">
										<input class="small" placeholder="Notes" bind:value={notes[row.key]} style="padding: 3px 6px" />
										<div class="row">
											{#if row.kind === 'grant' && canSend}
												<button class="btn small primary" disabled={busy} onclick={() => sendHCB(row)}>Send {money(sum(row.orders, (x) => x.grant_cents))} via HCB</button>
											{/if}
											<button class="btn small {row.kind === 'grant' && canSend ? 'ghost' : 'primary'}" disabled={busy} onclick={() => set(row, 'fulfilled')} title={row.kind === 'grant' ? 'Mark fulfilled without sending anything, if it was sent some other way' : ''}>{row.kind === 'grant' && canSend ? 'Mark fulfilled' : stacked ? `Fulfill all ${row.orders.length}` : 'Fulfilled'}</button>
											<button class="btn small ghost" disabled={busy} onclick={() => set(row, 'cancelled')}>{stacked ? 'Cancel all + refund' : 'Cancel + refund'}</button>
										</div>
									</div>
								{:else if o.status === 'fulfilled'}
									<div class="stack-sm">
										<input class="small" placeholder="Why refund?" bind:value={notes[row.key]} style="padding: 3px 6px" />
										<button class="btn small ghost" disabled={busy} onclick={() => set(row, 'cancelled')}>Refund</button>
									</div>
								{/if}
							</td>
						</tr>
					{/each}
				</tbody>
			</table>
		</div>
	{:else}
		<p class="muted small">{grants ? 'No grant orders.' : 'No orders.'}</p>
	{/if}
</div>
