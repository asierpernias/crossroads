<script>
	
	import StampBox from '#lib/StampBox.svelte';
	import ProjectPostcard from '#lib/ProjectPostcard.svelte';
	import ShipPostcard from '#lib/ShipPostcard.svelte';
	import AssistantPrompt from '#lib/AssistantPrompt.svelte';
	import { onMount } from 'svelte';
	import { goto } from '$app/navigation';
	import { page } from '$app/state';
	import { api, get, peek } from '#lib/api.js';
	import { session, refresh, isReviewer } from '#lib/session.svelte.js';
	import { hours, date, projectStatus, inReview, EFFECTS } from '#lib/format.js';

	// "NOV 4" for the postmark.

	// Opened again, the page starts from what it showed last time while it asks
	// Hackatime for the new numbers, instead of emptying to "Loading…".
	// (The backend leaves `stamps` out when there are none; the page wants a list.)
	const whole = (p) => (p ? { ...p, stamps: p.stamps ?? [] } : null);
	let project = $state(whole(peek(`/projects/${page.params.id}`)));
	let stamps = $state(peek('/special-stamps') ?? []);
	let error = $state('');
	let actionError = $state('');
	let busy = $state(false);
	let notes = $state(''); // for the reviewer, sent with the next ship
	let changes = $state(''); // a re-ship's: what changed since it was last approved

	async function load() {
		error = '';
		try {
			[project, stamps] = await Promise.all([get(`/projects/${page.params.id}`), get('/special-stamps')]);
			project.stamps ??= [];
			// Open the stamp box the first time there's something in it.
			if (!boxTouched) {
				// Only where it has room beside the page: on a laptop it would
				// sit on top of the Repo link and the Edit button.
				boxOpen = inBox.length > 0 && innerWidth >= BOX_CLEAR_WIDTH;
				boxTouched = true;
			}
		} catch (e) {
			// Someone else's project, which only its owner can open here.
			if (e.status === 404 && isReviewer()) return openShip();
			error = e.message;
		}
	}
	onMount(load);

	// Reviewers see it on its latest ship's review page instead, whatever
	// stage that's at, so the project links people send always lead somewhere.
	async function openShip() {
		try {
			const { submission_id } = await get(`/review/projects/${page.params.id}`);
			goto(`/review/${submission_id}`, { replace: true });
		} catch (e) {
			error = e.message;
		}
	}

	const latest = $derived(project?.submissions[0]);
	const isPending = $derived(inReview(latest?.status));
	// Approved before, so shipping it again is a re-ship, which says what changed.
	const reship = $derived(!!project?.submissions.some((sub) => sub.status === 'approved'));
	// Its time was counted again after it shipped (POST .../recount).
	const recounted = (sub) => new Date(sub.counted_at).getTime() !== new Date(sub.submitted_at).getTime();
	const shipLabels = { pending: 'In review', final_check: 'Final check', approved: 'Approved', rejected: 'Not approved' };
	const messageFrom = { comment: 'Comment', approval: 'Reviewer', final_check: 'Final check', rejection: 'Reviewer' };
	// ---- Stamps on the project ----
	// Stamps stuck on this project are part of it, so they're drawn for anyone
	// viewing it: profiles (/people/{id}) draw the same postcard without
	// letting them move. Only the owner can stick new ones on or move them, and
	// this page is the owner's, so canEdit is always true here.
	const canEdit = true;
	// Discount stamps go on things in the shop, so they aren't in a project's
	// box; nor is a Stamp of Excellence awarded to another project, since it
	// only goes on that one.
	const inBox = $derived(
		stamps.filter(
			(st) =>
				!st.project_id && !st.submission_id && !st.shop_item_id && st.type.effect !== 'shop_discount' && (!st.awarded_project_id || st.awarded_project_id === project?.id)
		)
	);
	// The Stamp of Excellence a reviewer gave this project, if it's on it: it
	// can come off again (backend/api/featured.go).
	const placed = $derived(project?.stamps ?? []);
	const award = $derived(placed.find((st) => st.award));
	let peeling = $state(false);
	async function takeOff(st) {
		if (!confirm(`Take ${st.type.name} off ${project.name}? It goes back in your stamp box, and you can stick it on this project again any time.`)) return;
		peeling = true;
		actionError = '';
		try {
			const back = await api('DELETE', `/special-stamps/${st.id}/placement`);
			project.stamps = project.stamps.filter((x) => x.id !== st.id);
			stamps = stamps.some((x) => x.id === st.id) ? stamps.map((x) => (x.id === st.id ? back : x)) : [back, ...stamps];
		} catch (err) {
			actionError = `Couldn't take the stamp off: ${err.message}`;
		} finally {
			peeling = false;
		}
	}
	const priority = $derived(!!latest && placed.some((st) => st.type.effect === 'priority_review' && st.submission_id === latest.id));
	const spiked = $derived(placed.some((st) => st.type.effect === 'stamp_multiplier'));
	const waitingExpress = $derived(placed.some((st) => st.type.effect === 'priority_review' && !st.submission_id));

	let innerWidth = $state(1440);
	let boxOpen = $state(false);
	let boxTouched = false;
	// The content column (1162px + padding) with a 300px stamp box clear of it on
	// each side, so the open box doesn't cover the page.
	const BOX_CLEAR_WIDTH = 1900;
	let board = $state(); // the postcard stamps stick on
	let drag = $state(null); // a stamp being dragged out of the box
	let toPlace = $state(null); // { stamp, x, y } waiting for the warning popup
	let placeDialog = $state();
	let placeError = $state('');
	let placing = $state(false);

	// Where a screen point lands on the board, 0-1 each way, or null if off it.
	function boardPoint(cx, cy, clamp = false) {
		const r = board?.getBoundingClientRect();
		if (!r) return null;
		const x = (cx - r.left) / r.width;
		const y = (cy - r.top) / r.height;
		if (clamp) return { x: Math.min(Math.max(x, 0), 1), y: Math.min(Math.max(y, 0), 1) };
		return x < 0 || x > 1 || y < 0 || y > 1 ? null : { x, y };
	}

	// Dragging a stamp out of the box: a copy follows the pointer, and letting
	// go over the card asks before sticking it on. A press without a drag is
	// a click, which StampBox turns into onpick.
	function startBoxDrag(stamp, e) {
		if (e.button !== 0) return;
		const el = e.currentTarget;
		el.setPointerCapture(e.pointerId);
		drag = { stamp, cx: e.clientX, cy: e.clientY, sx: e.clientX, sy: e.clientY, moved: false, over: false };
		const move = (ev) => {
			drag.cx = ev.clientX;
			drag.cy = ev.clientY;
			if (Math.hypot(ev.clientX - drag.sx, ev.clientY - drag.sy) > 6) drag.moved = true;
			drag.over = !!boardPoint(ev.clientX, ev.clientY);
		};
		const up = (ev) => {
			el.removeEventListener('pointermove', move);
			el.removeEventListener('pointerup', up);
			el.removeEventListener('pointercancel', up);
			const d = drag;
			drag = null;
			if (!d?.moved) return;
			el.dataset.dragged = '1';
			const at = ev.type === 'pointerup' ? boardPoint(ev.clientX, ev.clientY) : null;
			if (at) askToPlace(d.stamp, at.x, at.y);
		};
		el.addEventListener('pointermove', move);
		el.addEventListener('pointerup', up);
		el.addEventListener('pointercancel', up);
	}

	// Clicking (or Enter on) a stamp in the box: same popup, at a free-ish spot.
	const pickStamp = (stamp) => askToPlace(stamp, 0.15 + Math.random() * 0.7, 0.15 + Math.random() * 0.55);

	function askToPlace(stamp, x, y) {
		placeError = '';
		toPlace = { stamp, x, y }; // it goes on at its own tilt
		placeDialog.showModal();
	}

	async function confirmPlace(e) {
		e.preventDefault();
		placing = true;
		placeError = '';
		try {
			const { stamp, x, y } = toPlace;
			const stuck = await api('POST', `/special-stamps/${stamp.id}/placement`, { project_id: project.id, x, y });
			project.stamps = [...project.stamps, stuck];
			stamps = stamps.map((st) => (st.id === stamp.id ? { ...st, project_id: project.id, submission_id: stuck.submission_id } : st));
			placeDialog.close();
		} catch (err) {
			placeError = err.message;
		} finally {
			placing = false;
		}
	}

	// Moving a stamp that's already on the card, by pointer or arrow keys.
	function startMove(st, e) {
		if (!canEdit || e.button !== 0) return;
		const el = e.currentTarget;
		el.setPointerCapture(e.pointerId);
		const from = { x: st.x, y: st.y };
		let moved = false;
		const move = (ev) => {
			const at = boardPoint(ev.clientX, ev.clientY, true);
			if (!at) return;
			moved = true;
			st.x = at.x;
			st.y = at.y;
		};
		const up = () => {
			el.removeEventListener('pointermove', move);
			el.removeEventListener('pointerup', up);
			el.removeEventListener('pointercancel', up);
			if (moved && (st.x !== from.x || st.y !== from.y)) saveSpot(st, from);
		};
		el.addEventListener('pointermove', move);
		el.addEventListener('pointerup', up);
		el.addEventListener('pointercancel', up);
	}

	let nudgeTimer;
	function nudge(st, e) {
		if (st.award && (e.key === 'Delete' || e.key === 'Backspace')) {
			e.preventDefault();
			return takeOff(st);
		}
		const step = e.shiftKey ? 0.08 : 0.02;
		const d = { ArrowLeft: [-step, 0], ArrowRight: [step, 0], ArrowUp: [0, -step], ArrowDown: [0, step] }[e.key];
		if (!d) return;
		e.preventDefault();
		const from = { x: st.x, y: st.y };
		st.x = Math.min(Math.max(st.x + d[0], 0), 1);
		st.y = Math.min(Math.max(st.y + d[1], 0), 1);
		clearTimeout(nudgeTimer);
		nudgeTimer = setTimeout(() => saveSpot(st, from), 400);
	}

	async function saveSpot(st, from) {
		try {
			await api('POST', `/special-stamps/${st.id}/placement`, { project_id: project.id, x: st.x, y: st.y });
		} catch (err) {
			st.x = from.x;
			st.y = from.y;
			actionError = `Couldn't move the stamp: ${err.message}`;
		}
	}
	const missing = $derived(
		project
			? [
					!project.description && 'a description',
					!project.repo_url && 'a repo link',
					!project.demo_url && 'a demo link',
					!project.screenshot_url && 'a screenshot',
					!project.category && !project.hardware && 'a category',
					!project.hackatime_projects.length && 'a Hackatime project'
				].filter(Boolean)
			: []
	);

	async function ship() {
		actionError = '';
		busy = true;
		try {
			await api('POST', `/projects/${project.id}/submissions`, { notes_for_reviewers: notes, changes });
			notes = changes = '';
			await load();
		} catch (e) {
			actionError = e.message;
			if (e.status === 409) await load();
		} finally {
			busy = false;
		}
	}

	// Adds the time tracked since shipping to the ship waiting for review. It
	// keeps its place in the queue.
	async function recount() {
		actionError = '';
		busy = true;
		try {
			await api('POST', `/projects/${project.id}/submissions/${latest.id}/recount`);
			await load();
		} catch (e) {
			actionError = e.message;
			if (e.status === 409) await load();
		} finally {
			busy = false;
		}
	}

	async function remove() {
		if (!confirm(`Delete ${project.name}? This can't be undone.`)) return;
		try {
			await api('DELETE', `/projects/${project.id}`);
			await refresh();
			goto('/home');
		} catch (e) {
			actionError = e.message;
		}
	}
</script>

<svelte:window bind:innerWidth />

{#if error}
	<p class="callout warn">{error}</p>
	<p><a href="/home">Back home</a></p>
{:else if !project}
	<!-- The postcard's place and shape while it loads (it asks Hackatime, so it
	     can take a moment), so the page doesn't start as one line of text. -->
	<div class="ghost-card" role="status"><span>Loading your project…</span></div>
{:else}
	{@const s = projectStatus(project)}
	<div class="stack-lg">
		<div class="stack">
			<!-- The project as a postcard (lib/ProjectPostcard.svelte). Special
			     stamps stick anywhere on it, and are moved by dragging them. -->
			<ProjectPostcard
				{project}
				status={s}
				stamps={placed}
				heading="h1"
				headingId="project-name"
				editable={canEdit}
				onstampdown={startMove}
				onstampkey={nudge}
				receiving={drag?.moved}
				over={drag?.over}
				bind:board
			/>
			<div class="row card-actions">
				{#if award}<button class="btn ghost" disabled={peeling} onclick={() => takeOff(award)}>Take off the {award.type.name}</button>{/if}
				<a class="btn ghost" href="/projects/{project.id}/edit">Edit project</a>
				{#if !project.submissions.length}<button class="btn danger" onclick={remove}>Delete</button>{/if}
			</div>

			<div class="grid-halves">
				<section class="panel">
					<div class="panel-head">Ship it</div>
					<div class="panel-body compact">
						<span class="small muted">A reviewer tries your project and approves the new hours you tracked on it. Approved hours pay tickets.</span>
						{#if latest?.status === 'final_check'}
							<p class="callout info small">A reviewer approved {hours(latest.approved_seconds)}. It's waiting for a final check; your tickets are paid once it's signed off. You can ship again after that.</p>
						{:else if isPending}
							<p class="callout info small">Waiting for review since {date(latest.submitted_at)}{priority ? ', with priority review from your Express stamp' : ''}. The result shows up below.</p>
							{#if latest.status === 'pending' && project.unsubmitted_seconds}
								<p>You've tracked <span class="big">{hours(project.unsubmitted_seconds)}</span> more since you shipped. Add it to this ship and it keeps its place in the queue.</p>
								<div class="row"><button class="btn primary" disabled={busy} onclick={recount}>{busy ? 'Adding…' : `Add ${hours(project.unsubmitted_seconds)}`}</button></div>
							{/if}
						{:else if project.resubmit_blocked}
							<p class="callout warn small">Sorry, this project was rejected and can't be shipped again :( The reason is on its last ship below. If you think that's a mistake, ask an organizer.</p>
						{:else if missing.length}
							<p class="callout warn small">Before you can ship, add {missing.join(', ')}. <a href="/projects/{project.id}/edit">Edit project</a></p>
						{:else if project.hackatime_error}
							<p class="callout warn small">{project.hackatime_error}</p>
						{:else if !project.unsubmitted_seconds}
							<p class="callout info small">No new time to ship. Keep building, then ship again.</p>
						{:else}
							<p><span class="big">{hours(project.unsubmitted_seconds)}</span> of new time goes to review.</p>
							{#if waitingExpress}<p class="small">Your Express stamp gives this ship priority review.</p>{/if}
							{#if reship}
								<label class="field notes">
									<span>What changed since it was last approved?</span>
									<textarea maxlength="500" required bind:value={changes} placeholder="A few lines on what you added or fixed, so the reviewer knows what to look at."></textarea>
								</label>
							{/if}
							<label class="field notes">
								<span>Notes for reviewers <em>optional</em></span>
								<textarea maxlength="2000" bind:value={notes} placeholder="Anything that helps them try it: a test login, what to look at."></textarea>
							</label>
							<div class="row"><button class="btn primary" disabled={busy || (reship && !changes.trim())} onclick={ship}>{busy ? 'Shipping…' : reship ? 'Re-ship' : project.submissions.length ? 'Ship again' : 'Ship'}</button></div>
						{/if}
						{#if !isPending && !project.resubmit_blocked && session.me?.assistants}<AssistantPrompt kind="ship_project" projectId={project.id} compact />{/if}
						{#if spiked}<p class="small">Golden Spike: approved ships of this project earn 10% more tickets.</p>{/if}
						{#if actionError}<p class="callout warn small">{actionError}</p>{/if}
					</div>
				</section>

				<section class="panel">
					<div class="panel-head">Hours</div>
					<div class="panel-body">
						<div class="grid-halves" style="gap: 12px">
							<div class="tile"><span class="label">Tracked</span><span class="value">{hours(project.hackatime_seconds ?? 0)}</span></div>
							<div class="tile"><span class="label">Approved</span><span class="value">{hours(project.approved_seconds)}</span></div>
						</div>
						{#if project.unsubmitted_seconds != null && !project.resubmit_blocked}<span class="small">{hours(project.unsubmitted_seconds)} not shipped yet.</span>{/if}
						<div class="pill-row">
							{#each project.hackatime_projects as h}<span class="badge">{h}</span>{:else}<span class="small muted">No Hackatime projects linked. <a href="/projects/{project.id}/edit">Link some</a></span>{/each}
						</div>
						<button class="link-btn small muted" onclick={load}>Refresh from Hackatime</button>
					</div>
				</section>
			</div>
		</div>

		<section class="stack ships">
			<h2>Ships</h2>
			{#each project.submissions as sub, i}
				{@const label = shipLabels[sub.status] ?? sub.status}
				<!-- The reviewer's note on the message side. -->
				<ShipPostcard id={sub.id} number={project.submissions.length - i} status={sub.status} {label} hours={hours(sub.approved_seconds ?? sub.new_seconds)} when={sub.reviewed_at ?? sub.submitted_at} stuck={!!(sub.notes_for_reviewers || sub.changes)}>
					{#if sub.status === 'final_check'}
						<p class="note">A reviewer approved {hours(sub.approved_seconds)}. A final check comes next, then your tickets are paid.</p>
					{/if}
					{#if sub.messages?.length}
						{#each sub.messages as m}
							<p class="note">“{m.message}”</p>
							<span class="sign">{messageFrom[m.kind] ?? 'Reviewer'} · {date(m.created_at)}</span>
						{/each}
					{:else if sub.feedback}
						<p class="note">“{sub.feedback}”</p>
						<span class="sign">Your reviewer</span>
					{:else if sub.status === 'final_check'}
						<!-- said above -->
					{:else if sub.status === 'pending'}
						<p class="note">A reviewer will try your project soon. Keep building while you wait.</p>
					{:else if sub.status === 'approved'}
						<p class="note">Approved. The reviewer left no notes.</p>
					{:else}
						<p class="note">Not approved this time. You can ship this time again.</p>
					{/if}
					{#snippet lines()}
						<div><dt>Status</dt><dd>{label}</dd></div>
						<div><dt>Claimed</dt><dd>{hours(sub.new_seconds)}</dd></div>
						{#if sub.approved_seconds != null}<div><dt>Approved</dt><dd>{hours(sub.approved_seconds)}</dd></div>{/if}
						<div><dt>Hackatime</dt><dd>{sub.hackatime_projects.join(', ')}</dd></div>
						<div><dt>Shipped</dt><dd>{date(sub.submitted_at)}</dd></div>
						{#if recounted(sub)}<div><dt>Time added</dt><dd>{date(sub.counted_at)}</dd></div>{/if}
					{/snippet}
					{#snippet sticky()}
						<!-- What they wrote for the reviewer, stuck on the card's bottom-left corner. -->
						{#if sub.changes}
							<span class="sticky-for">What changed</span>
							<p>{sub.changes}</p>
						{/if}
						{#if sub.notes_for_reviewers}
							<span class="sticky-for">For your reviewer</span>
							<p>{sub.notes_for_reviewers}</p>
						{/if}
					{/snippet}
				</ShipPostcard>
			{:else}
				<p class="muted">Not shipped yet.</p>
			{/each}
		</section>
	</div>

	{#if canEdit}
		<StampBox stamps={inBox} bind:open={boxOpen} ondragstart={startBoxDrag} onpick={pickStamp} />
	{/if}

	<!-- The stamp following the pointer while it's dragged out of the box. -->
	{#if drag?.moved && drag.stamp.type.image_url}
		<img class="drag-ghost" class:over={drag.over} src={drag.stamp.type.image_url} alt="" style="left: {drag.cx}px; top: {drag.cy}px" />
	{/if}

	<dialog bind:this={placeDialog} class="place-dialog" aria-labelledby="place-title" onclose={() => (toPlace = null)}>
		{#if toPlace}
			<form class="stack" method="dialog" onsubmit={confirmPlace}>
				<div class="place-head">
					{#if toPlace.stamp.type.image_url}<img src={toPlace.stamp.type.image_url} alt="" />{/if}
					<div class="stack-sm">
						<h2 id="place-title">Stick {toPlace.stamp.type.name} on {project.name}?</h2>
						<p>{EFFECTS[toPlace.stamp.type.effect]?.long ?? ''}</p>
					</div>
				</div>
				{#if toPlace.stamp.awarded_project_id}
					<p class="callout info">A reviewer awarded this stamp to {project.name}. You can move it around, take it off and stick it back on, but only ever on this project.</p>
				{:else}
					<p class="callout warn">Once a stamp is on a project, it stays there. You can move it around this project, but you can't take it off or move it to a different project.</p>
				{/if}
				{#if placeError}<p class="callout warn" role="alert">{placeError}</p>{/if}
				<div class="row" style="justify-content: flex-end">
					<button type="button" class="btn ghost" onclick={() => placeDialog.close()}>Cancel</button>
					<button class="btn primary" disabled={placing}>{placing ? 'Sticking…' : 'Stick it on'}</button>
				</div>
			</form>
		{/if}
	</dialog>
{/if}

<style>
	.ghost-card { display: grid; place-items: center; aspect-ratio: var(--postcard-ratio); border-radius: 4px; background: rgb(240 232 215 / 0.14); color: var(--muted); }

	.card-actions { justify-content: flex-end; }
	.card-actions .btn.ghost { box-shadow: inset 0 0 0 2px var(--head); }

	/* ---- Ships as postcards ---- */
	.notes textarea { min-height: 100px; }
	.ships { align-items: center; }
	/* ---- A stamp dragged out of the box ---- */
	.drag-ghost {
		position: fixed;
		z-index: 40;
		height: 110px;
		width: auto;
		translate: -50% -50%;
		rotate: -6deg;
		pointer-events: none;
		opacity: 0.85;
		filter: drop-shadow(0 10px 18px rgb(0 0 0 / 0.6));
	}
	.drag-ghost.over { opacity: 1; rotate: 0deg; }

	.place-dialog {
		width: min(560px, calc(100vw - 32px));
		padding: 24px 28px;
		color: var(--text);
		background: var(--row-bg);
		border: 0;
		border-radius: var(--radius);
		box-shadow: 0 24px 60px rgb(0 0 0 / 0.6);
		text-shadow: none;
	}
	.place-dialog::backdrop { background: rgb(0 0 0 / 0.7); }
	.place-dialog .btn.ghost { box-shadow: inset 0 0 0 2px var(--head); }
	.place-head { display: flex; align-items: center; gap: 18px; }
	.place-head img { height: 110px; width: auto; flex: none; rotate: -4deg; filter: drop-shadow(0 4px 8px rgb(0 0 0 / 0.5)); }
	.place-head h2 { font-size: 34px; }
</style>
