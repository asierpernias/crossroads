# Crossroads API routes

Every route the backend serves, what it takes and what it returns. For how to call these from a frontend (same-origin setup, sign-in, error handling, typical flows), see [INTEGRATING.md](INTEGRATING.md). For how they're implemented, see [INTERNALS.md](INTERNALS.md).

The code is the source of truth. Routes are registered in `backend/main.go`, `backend/auth/auth.go` (`Routes`) and `backend/api/api.go` (`Routes`). If this file and the code disagree, the code wins. Please fix this file.

## Conventions

- **Sign-in.** Everything under `/api` needs a signed-in session (the `crossroads_session` cookie), except `GET /api/riders`, the routes Sidekick and the prereview script sign with their own secrets, and `POST /api/mcp`, which takes only an access token (see [MCP.md](MCP.md)). Without one: `401 {"error": "Sign in first."}`.
- **Roles.** People are `participant`, `reviewer`, `admin` or `superadmin`. `/api/review/*` needs reviewer or admin, `/api/admin/*` needs admin, `/api/superadmin/*` needs superadmin. Otherwise: `403 {"error": "You don't have access to this."}`. Admins can do everything reviewers can, and superadmins everything admins can. Superadmins are a fixed list of Slack IDs in `backend/main.go` (`superadmins`, plus `devSuperadmins` everywhere but the real site), set at startup and every sign-in; no route can grant or remove it.
- **Bodies** are JSON. Unknown fields are rejected with `400`, so typos don't fail silently. An empty body counts as `{}`.
- **Errors** are always `{"error": "..."}`, written to be shown to people as is. Server errors are `500 {"error": "Something went wrong on our end."}`; the details only go to the server log.
- **IDs in paths** that aren't numbers give `404 {"error": "That doesn't exist."}`. So does anything that belongs to someone else: participants can't tell someone else's project from a missing one.
- **Units.** Time is always whole **seconds** (`approved_seconds`, `new_seconds`, …). Stamps are whole numbers. Timestamps are RFC 3339 strings with an offset. Money for stipends is in **cents**.
- **PATCH** changes only the fields you send. For fields marked *nullable*, sending `null` clears them.

Status codes used across the API:

| Code | Meaning |
|---|---|
| 200 | OK, body is the result |
| 201 | Created, body is the new thing |
| 204 | Done, no body |
| 400 | The request couldn't be read (bad JSON, unknown field) |
| 401 | Not signed in |
| 403 | Signed in but not allowed (role, verification, flagged by Hackatime, own submission) |
| 404 | Doesn't exist, or isn't yours |
| 409 | Conflicts with the current state (already pending, sold out, already reviewed, …) |
| 422 | Understood, but invalid or not possible (missing fields, not enough stamps, Hackatime problems) |
| 502 | An outside service (Hack Club Auth) couldn't be reached |

## Shapes

TypeScript definitions of everything the API returns. Copy them into the frontend.

```ts
type Role = "participant" | "reviewer" | "admin" | "superadmin";
// What participants see. Reviewer routes show the real stage instead
// (ReviewStatus, below): "final_check" is "fraud_check" or "awaiting_hq".
type SubmissionStatus = "pending" | "final_check" | "approved" | "rejected";
type ReviewStatus = "pending" | "fraud_check" | "awaiting_hq" | "approved" | "rejected";
type Rarity = "common" | "uncommon" | "rare" | "epic" | "legendary";
type Effect = "none" | "priority_review" | "stamp_multiplier" | "shop_discount";
type ShopItemKind = "ticket" | "price_lock" | "physical" | "digital" | "grant"; // "stipend" is gone: migration 74 made them grants
type OrderStatus = "pending" | "fulfilled" | "cancelled";

interface Me {
  id: number;
  name: string;
  email: string;
  slack_id: string | null;
  role: Role;
  stamps: number; // current balance; can be negative after an admin clawback
  verification_status: string; // "needs_submission" | "pending" | "verified" | "ineligible"
  ysws_eligible: boolean;
  address: Address | null; // from Hack Club Auth; where physical items ship by default
  stamps_per_hour: number; // stamps paid per approved hour, for showing prices in hours
  // Which review stages they can decide: all for admins, none for participants.
  can_review: boolean;
  can_fraud_review: boolean;
  can_hq_review: boolean;
  // Whether the review pages show pre-reviews: the fraud check, HQ and
  // admins, and base reviewers when prereviews_for_reviewers is on.
  can_prereview: boolean;
  // Their settings (PATCH /api/me): Tickets, Please's DMs, on until turned
  // off, and riding the landing page's trains, null until they've answered.
  dms_enabled: boolean;
  on_landing_page: boolean | null;
}

interface Project {
  id: number;
  name: string;
  description: string;
  repo_url: string | null;
  demo_url: string | null;
  screenshot_url: string | null;
  category: 'website' | 'webapp' | 'game' | 'cli' | 'api' | 'other' | 'cad' | null; // null until its maker picks one; needed to ship software
  repo_language: string | null; // its repo's main language, as GitHub said when it last shipped ("TypeScript"); null if unknown
  hardware: boolean;            // reviewed in the hardware queue; its category is 'cad' if its repo is only CAD, or else null
  hackatime_projects: string[]; // linked Hackatime project names, sorted
  approved_seconds: number;     // total approved across its submissions
  created_at: string;
  updated_at: string;
  // Only on GET /api/projects/{id}, and only if it has Hackatime projects linked:
  hackatime_seconds?: number;   // its Hackatime time since the event started, right now
  unsubmitted_seconds?: number; // how much a submission right now would claim (with a ship in review, the time since it; 0 if hard-rejected)
  owner_unsubmitted_seconds?: number; // the most they have unsubmitted across all their projects together
  hackatime_error?: string;     // set instead of the three above if Hackatime couldn't be asked
  submissions: Submission[];    // newest first
}

interface Submission {
  id: number;
  status: SubmissionStatus;
  hackatime_projects: string[]; // what it counted, as of submitting
  hackatime_seconds: number;    // the project's Hackatime total when submitted
  new_seconds: number;          // what this submission claims
  approved_seconds: number | null; // what it pays (or will, in final_check) once signed off
  feedback: string | null;      // the latest decision's message to them
  notes_for_reviewers: string | null; // what they wrote for reviewers when shipping
  changes: string | null;       // a re-ship's: what changed since the project was last approved
  submitted_at: string;         // when it was shipped; its place in the queue
  counted_at: string;           // when its time was last counted: submitted_at, or later if they added time while it waited
  reviewed_at: string | null;   // when the first reviewer decided
  // Only on GET /api/projects/{id}: what reviewers said to them about this ship.
  messages?: { kind: string; message: string; created_at: string }[];
  // Reviewer routes only (and status is a ReviewStatus there):
  internal_notes?: string | null;
  reviewer_id?: number | null;
  checks?: Check[];             // the automatic checks when the reviewer decided
  fraud_reasons?: string[];     // why it went to the fraud check: check IDs, "manual", "everything"
  override_reason?: string;     // why it's approved for more than Hackatime tracked
  fraud_reviewer_id?: number;
  fraud_reviewed_at?: string;
  hq_reviewer_id?: number;
  hq_reviewed_at?: string;
}

interface HackatimeProject {
  name: string;
  seconds: number;          // since the event started
  project_id: number | null; // the Crossroads project it counts toward, if any
}

interface SpecialStampType {
  id: number;
  name: string;
  description: string;
  image_url: string | null;
  rarity: Rarity;
  effect: Effect; // "none" means it's only a collectible
}

interface SpecialStamp {
  id: number;
  type: SpecialStampType;
  box_id: number | null;        // null if an admin gave it or it was claimed
  submission_id: number | null; // set once it's been used
  acquired_at: string;
  seen_at: string | null;       // null for one an admin gave that its owner hasn't opened on Home yet
  // Discount stamps (see "Discount stamps"): the shop item it's stuck on, and
  // the order that used it up. Both null while it's in the box.
  shop_item_id: number | null;
  order_id: number | null;
}

interface Box {
  id: number;
  box_type_id: number;
  milestone_id: number | null;      // null if an admin gave it
  project_id: number | null;        // the project it came with, from a per-project milestone
  granted_at: string;
  opened_at: string | null;         // null until opened
  special_stamp_id: number | null;  // what it dropped, once opened
}

interface BoxType {
  id: number;
  name: string;
  description: string;
  image_url: string | null;
  // What can drop right now. Types that have run out are left out, so the
  // chances (0 to 1) always add up to 1.
  odds: { special_stamp_type: SpecialStampType; chance: number }[];
}

interface ShopItem {
  id: number;
  kind: ShopItemKind;
  name: string;
  description: string;
  image_url: string | null;
  price: number;                // stamps; in GET /api/shop/items, what they'd pay now: a ticket's batch (see below), the sale price, less a discount stamp
  stipend_cents: number | null; // always null since migration 74
  stock: number | null;         // left in stock; null is unlimited
  max_per_user: number | null;  // null is unlimited; tickets and price locks are always 1
  active: boolean;
  position: number;             // order in the shop: lower first, ties cheapest first
  batch_size: number | null;    // tickets sold in batches: how many in each
  batch_step: number | null;    // and how many stamps more each batch costs than the one before
  batches: Batches | null;      // tickets sold in batches only
  bought: number;               // how many the signed-in person has (0 on admin routes)
  locked_price: number | null;  // tickets: the price they locked in with a price lock (null on admin routes)
  sale: Sale | null;            // while it's on sale (null on admin routes, which show the full price)
  regions: {                    // where it can go, by the country of the buyer's Hack Club address
    rule: 'everywhere' | 'only' | 'except';
    countries: string[];        // ISO 3166-1 alpha-2 codes, upper case; empty for everywhere
  };
  category: 'peripherals' | 'everyday' | 'games' | 'hardware' | null; // for the shop's filters; never on a ticket or price lock
  takes_coupons: boolean;       // whether discount stamps go on it: never a rail pass or price lock
  coupon: Coupon | null;        // the discount stamp they stuck on it (null on admin routes)
}

interface Sale {
  full_price: number;    // what it costs once the sale's over
  percent: number;       // how much is off: 10
  ends_at: string;       // when the sale ends
}

interface Coupon {
  stamp_id: number;
  type: SpecialStampType;
  rotation: number;      // degrees, set when it's stuck on
  full_price: number;    // what it costs them without it (the sale price, if there's a sale); a grant's is one piece's
  percent: number;       // how much it takes off: 10
}

interface Batches {
  size: number;          // tickets in each batch
  prices: number[];      // each batch's price, first to last
  current: number;       // the batch on sale, as an index into prices; the last once sold out
  left_in_batch: number; // how many are left at the current price
}

interface Address {
  name: string;
  line_1: string;
  line_2: string;
  city: string;
  state: string;
  postal_code: string;
  country: string;
}

interface Order {
  id: number;
  item: ShopItem;   // the item as it is now; price below is what was paid
  price: number;
  status: OrderStatus;
  shipping_address: Address | null; // physical items only
  locked_price: number | null;       // price locks only: the ticket price it locked in
  created_at: string;
  updated_at: string;
}
```

Reviewer and admin shapes are listed with their routes below.

## Route index

| Method | Path | Who | What |
|---|---|---|---|
| GET | `/healthz` | anyone | Is the server up and the database reachable |
| GET | `/auth/login?next=/path` | anyone | Start signing in (full-page navigation) |
| GET | `/auth/hcacallback` | Hack Club Auth | Where sign-in comes back to |
| POST | `/auth/logout` | anyone | Sign out |
| GET | `/api/riders` | anyone | A few participants for the landing page's trains |
| GET | `/api/me` | signed in | The signed-in person |
| GET | `/api/hackatime/projects` | signed in | Their Hackatime projects, for linking |
| GET | `/api/access-tokens` | signed in | Their AI assistant access tokens (never the tokens themselves) |
| POST | `/api/access-tokens` | signed in | Make one; the answer is the only time the token is shown |
| DELETE | `/api/access-tokens/{tokenID}` | signed in | Revoke one |
| GET | `/api/assistant-prompts/{name}` | signed in | A prompt to copy into an AI assistant: `create_project`, or `ship_project` with `?project=` |
| POST | `/api/mcp` | access token | The MCP server for people's own AI assistants ([MCP.md](MCP.md)) |
| GET | `/api/community` | signed in | The community goal: hours shipped by everyone so far |
| GET | `/api/event-poll` | signed in | The departure-date poll: the dates, votes for each, and yours |
| PUT | `/api/event-poll/vote` | signed in | Vote for a departure date, or change your vote |
| GET | `/api/projects` | signed in | Their projects |
| POST | `/api/projects` | signed in | Create a project |
| GET | `/api/projects/{id}` | owner | One project, with live Hackatime numbers |
| PATCH | `/api/projects/{id}` | owner | Edit a project |
| DELETE | `/api/projects/{id}` | owner | Delete a never-submitted project |
| POST | `/api/projects/{id}/submissions` | owner | Submit for review |
| POST | `/api/projects/{id}/submissions/{sid}/recount` | owner | Add the time tracked since shipping to a ship waiting for review |
| POST | `/api/uploads` | signed in | Upload a screenshot image |
| GET | `/uploads/{file}` | anyone | An uploaded image |
| GET | `/api/people?q=` | admin | People with projects to show, or those named q (admins only for now) |
| GET | `/api/people/{id}` | signed in | Someone's profile: their projects as other people see them |
| GET | `/api/boxes` | signed in | Their boxes |
| POST | `/api/boxes/{id}/open` | owner | Open a box |
| GET | `/api/derby` | signed in | This week's review derby, their pick and the last results |
| POST | `/api/derby/pick` | participant who's shipped | Pick a reviewer for the week |
| PUT | `/api/derby/tagline` | reviewer in the derby | Write their own tagline |
| GET | `/api/box-types` | signed in | Box types and their current odds |
| GET | `/api/special-stamps` | signed in | Their special stamps |
| POST | `/api/special-stamps/{id}/placement` | owner | Stick a special stamp on a project, or move it there |
| POST | `/api/special-stamps/{id}/shop-item` | owner | Stick a discount stamp on a shop item, or move it there |
| DELETE | `/api/special-stamps/{id}/shop-item` | owner | Peel a discount stamp off its shop item |
| POST | `/api/special-stamps/{id}/seen` | owner | Mark a stamp an admin gave as seen, once it's opened on Home |
| POST | `/api/special-stamps/claims` | signed in | Claim a stamp with a claim link's code |
| GET | `/api/shop/items` | signed in | What's in the shop |
| POST | `/api/shop/items/{id}/orders` | signed in, verified | Buy something |
| GET | `/api/orders` | signed in | Their orders |
| GET | `/api/review/queue?stage=` | reviewer | One review queue, and how many are in each |
| POST | `/api/review/next` | reviewer | Claim the next ship in a queue |
| GET | `/api/review/submissions/{id}` | reviewer | Everything about one ship |
| POST | `/api/review/submissions/{id}` | reviewer | Decide it at its stage: approve, reject or send back |
| POST | `/api/review/submissions/{id}/claim` | reviewer | Claim it (or keep it longer) |
| DELETE | `/api/review/submissions/{id}/claim` | reviewer | Let go of it |
| POST | `/api/review/submissions/{id}/skip` | reviewer | Let go, and don't get it from Next for 3 hours |
| POST | `/api/review/submissions/{id}/comments` | reviewer | Comment, for the participant or reviewers only |
| POST | `/api/review/submissions/{id}/reopen` | HQ, admin | Undo a rejection: back in the review queue |
| GET | `/api/review/past?scope=&status=` | reviewer | Decided ships, the latest first |
| GET | `/api/review/insights?from=&to=` | reviewer | The Review stats tabs (review and admin pages): the queues now, rejection rates, the funnel |
| GET | `/api/review/reviewer-stats?from=&to=` | reviewer | Everyone's review counts, without emails |
| GET | `/api/review/reviews?from=&to=` | reviewer | Your own reviews (admins: anyone's, with `&reviewer=`) |
| PUT | `/api/review/projects/{id}/resubmit-block` | HQ, admin | Stop a project being shipped again, or allow it |
| GET | `/api/review/projects/{id}` | reviewer | A project's latest ship, at any stage |
| PATCH | `/api/review/projects/{id}` | reviewer | Fix a shipped project's demo link or screenshot |
| GET | `/api/review/prereviews/prompt?limit=&all=` | reviewer | One prompt for pre-reviews of ships without one |
| GET | `/api/review/prereviews/batch?limit=&all=` | reviewer | The same ships for `scripts/prereview.mjs` |
| POST | `/api/review/prereviews` | reviewer | Save pre-reviews from Claude's answer |
| GET, POST | `/api/prereviews` | `PREREVIEW_TOKEN` | The batch and saving, for the script without a session |
| PUT | `/api/review/users/{id}/note` | reviewer | The reviewers-only note on a person |
| GET | `/api/review/templates` | reviewer | Feedback templates |
| POST | `/api/review/templates` | reviewer | Add one |
| PATCH | `/api/review/templates/{id}` | reviewer | Change one |
| DELETE | `/api/review/templates/{id}` | reviewer | Delete one |
| POST | `/api/sidekick` | Sidekick (shared secret) | Sidekick's protocol; see "Sidekick" below |
| POST | `/api/robert/webhook` | Robert (signed) | Robert, Hack Club's Fraud Squad, saying it decided something; see "Robert" below |
| GET | `/api/admin/activity?days=&min_minutes=` | admin | Participants on the platform and working on projects, per day |
| GET | `/api/admin/users?q=` | admin | Find people |
| PATCH | `/api/admin/users/{id}` | admin | Change someone's role, review stages and Emporium access |
| GET | `/api/admin/review-settings` | admin | Fraud check settings |
| PATCH | `/api/admin/review-settings` | admin | Change them |
| POST | `/api/admin/users/{id}/stamp-adjustments` | admin | Add or take away stamps |
| POST | `/api/admin/users/{id}/boxes` | admin | Give someone a box |
| GET | `/api/admin/derby` | admin | The review derby's settings and who's opted in |
| PUT | `/api/admin/derby` | admin | Set them |
| POST | `/api/admin/users/{id}/special-stamps` | admin | Give someone a special stamp |
| GET | `/api/admin/role-invites` | admin | Roles waiting for people who haven't signed in yet |
| PUT | `/api/admin/roles-by-email` | admin | Set someone's role by email, now or when they first sign in |
| DELETE | `/api/admin/role-invites/{id}` | admin | Take back a role invite |
| GET | `/api/admin/special-stamp-types` | admin | Stamp types with supply numbers |
| POST | `/api/admin/special-stamp-types` | admin | Create a stamp type |
| PATCH | `/api/admin/special-stamp-types/{id}` | admin | Edit a stamp type, including its supply cap and claim code |
| GET | `/api/admin/box-types` | admin | Box types with their full drop tables |
| POST | `/api/admin/box-types` | admin | Create a box type |
| PATCH | `/api/admin/box-types/{id}` | admin | Edit a box type |
| PUT | `/api/admin/box-types/{id}/drops` | admin | Replace a box type's drop table |
| GET | `/api/admin/milestones` | admin | Milestones |
| POST | `/api/admin/milestones` | admin | Create a milestone (`per_project: true` counts each project's own hours) |
| GET | `/api/admin/shop-items` | admin | Every shop item, including inactive |
| POST | `/api/admin/shop-items` | admin | Create a shop item |
| PATCH | `/api/admin/shop-items/{id}` | admin | Edit a shop item |
| GET | `/api/admin/orders?status=` | admin | Orders to fulfill |
| PATCH | `/api/admin/orders/{id}` | admin | Fulfill or cancel an order |
| GET | `/api/superadmin/audit-log?kind=&user=&before=&limit=` | superadmin | Everything that's happened on the platform |
| GET | `/api/superadmin/announcements` | superadmin | Slack announcements, and where they post |
| POST | `/api/superadmin/announcements` | superadmin | Save a new draft |
| POST | `/api/superadmin/announcements/test` | superadmin | Send a message to your own DMs |
| GET | `/api/superadmin/announcements/{id}` | superadmin | An announcement and how it's doing |
| PATCH | `/api/superadmin/announcements/{id}` | superadmin | Edit a draft, or a posted message in Slack |
| DELETE | `/api/superadmin/announcements/{id}` | superadmin | Delete a draft, or a posted message from Slack |
| POST | `/api/superadmin/announcements/{id}/post` | superadmin | Post a draft to the station channel |
| POST | `/slack/clicks` | the Slack bot | Record a click on a Slack announcement's button |

---

## Health

### `GET /healthz`

`204` if the server is up and can reach Postgres, `503` (plain text) if it can't reach the database. Not under `/api`, so no sign-in needed.

## Signing in (`/auth`)

These are browser routes, not JSON APIs: navigate to them, don't `fetch` them. Errors here are plain text pages.

### `GET /auth/login?next=/path`

Redirects (`302`) to Hack Club Auth. `next` is where to land afterwards, and has to be a path on this site (`/shop?tab=stickers` works; `https://…` or `//…` fall back to `/`). Sets a short-lived `crossroads_oauth_state` cookie (10 minutes) to guard against forged sign-ins.

### `GET /auth/hcacallback`

Hack Club Auth sends people here with `?code=…&state=…`. The backend checks the state, trades the code for the person's identity, creates or updates their user, starts a 30-day session (the `crossroads_session` cookie, `HttpOnly`, `SameSite=Lax`) and redirects (`302`) to `next`.

Name, email, Slack ID, birthday, phone, primary mailing address, verification status and YSWS eligibility are refreshed from Hack Club Auth on every sign-in. Signing in also makes the people in `superadmins` (`backend/main.go`) superadmins and any other superadmin an admin, and adds a `sign_in` to the audit log.

| Status | When |
|---|---|
| 302 | Signed in, redirecting to `next` |
| 400 | State missing, expired or forged ("Sign-in timed out. Please try again.") |
| 403 | They cancelled on Hack Club Auth's side |
| 502 | Hack Club Auth couldn't be reached or rejected the code |

### `POST /auth/logout`

Ends the session and clears the cookie. `204`. Safe to call when already signed out.

## The signed-in person

### `GET /api/me`

`200` → `Me`. Use it to find out whether someone is signed in: `401` means they aren't.

## Hackatime

### `GET /api/hackatime/projects`

`200` → `HackatimeProject[]`: every Hackatime project they've worked on since Hackatime time started counting (Aug 1 2026, midnight UTC), with which Crossroads project each counts toward. Use it to build the project-linking picker.

| Status | When |
|---|---|
| 422 | No Slack linked to their Hack Club account; no Hackatime account for their Slack; their Hackatime stats are private; or Hackatime couldn't be reached. The `error` says which and what to do. |

## Projects

### `GET /api/projects`

`200` → `Project[]`, newest first, each with all its submissions. No live Hackatime numbers (use `GET /api/projects/{id}` for those).

### `POST /api/projects`

```json
{
  "name": "Crossroads Racer",
  "description": "A racing game",
  "repo_url": "https://github.com/heidi/racer",
  "demo_url": "https://heidi.github.io/racer",
  "screenshot_url": "https://cdn.example.com/racer.png",
  "category": "game",
  "hackatime_projects": ["racer-client", "racer-server"]
}
```

Only `name` is required. Everything else can be filled in later, but submitting needs it all. URLs have to be `http(s)://`. `category` is one of `website`, `webapp`, `game`, `cli` (a command-line tool), `api` or `other`; the review queue filters by it. `"hardware": true` makes it a hardware project (PCBs, CAD, builds), reviewed in a queue of its own: it ships without a category and can't be given one (`422`). Its category is set when it ships: `cad` if its repo has CAD files (or its demo is on a CAD site like Onshape or Printables) and nothing else besides docs and pictures, and otherwise none (`backend/api/cad.go`). Switching between software and hardware clears the category. `repo_language` can't be set: shipping asks GitHub for it. Hackatime project names are trimmed, deduplicated and sorted; at most 20, no commas.

`201` → `Project`.

| Status | When |
|---|---|
| 422 | Missing or too-long name (100 characters max), a bad URL, a description over 5,000 characters, an unknown category, or bad Hackatime project names |
| 409 | One of the Hackatime projects already counts toward another of their projects. Nothing is created. |

### `GET /api/projects/{id}`

`200` → `Project`, including `hackatime_seconds`, `unsubmitted_seconds` and `owner_unsubmitted_seconds` (or `hackatime_error`) if it has Hackatime projects linked. `unsubmitted_seconds` is exactly what submitting now would claim, after both double-counting limits (see INTERNALS.md); while a ship is in review, its time isn't in it, and a project that can't be shipped again (a hard reject) has none. `owner_unsubmitted_seconds` is the person's limit on its own. Time that counted toward two projects at once is unsubmitted on both, so a total of every project's `unsubmitted_seconds` should stop at `owner_unsubmitted_seconds`. Asking Hackatime makes this slower than the list.

`404` if it's not theirs.

### `PATCH /api/projects/{id}`

Any of the fields from `POST`. Left-out fields don't change. A URL or `category` set to `""` is cleared. `hackatime_projects` replaces the whole list.

`200` → `Project`.

| Status | When |
|---|---|
| 409 | It's waiting for review ("can't be changed until that's done") |
| 409 | Trying to unlink a Hackatime project that's already been paid out on this project |
| 409 | A new Hackatime project already counts toward another of their projects |
| 422 | Same validation as `POST` |

### `DELETE /api/projects/{id}`

`204`. Only for projects that have never been submitted; otherwise `409`.

### `POST /api/projects/{id}/submissions`

Sends the project for review. The body is optional:

```json
{ "special_stamp_id": 12, "notes_for_reviewers": "Log in with demo / demo.", "changes": "Added a level editor." }
```

- `special_stamp_id` uses a special stamp on it (one with an effect, like priority review, that hasn't been used yet).
- `notes_for_reviewers` is anything that helps reviewers try it: a test login, what to look at. Only they and reviewers see it, and the pre-review reads it. It's trimmed, and blank is none.
- `changes` is what changed since the project was last approved, up to 500 characters. Shipping a project that has an approved ship is a **re-ship**, and needs it; on a first ship it's ignored. Reviewers see it at the top of the ship and as a **Re-ship** tag in the queue (Sidekick too), the pre-review reads it, and the Airtable sync adds it to "Override Duplicate Justification". The queue order is the same as any ship's.

The submission claims the project's Hackatime time that nobody has claimed yet. See INTERNALS.md, "Hours accounting". Shipping also asks GitHub for the repo's main language (`repo_language`), alongside Hackatime; if GitHub can't say, the ship goes ahead and the backend asks again every 30 minutes while it waits in review.

`201` → `Submission` (status `pending`).

| Status | When |
|---|---|
| 422 | Missing a description, repo link, demo link, screenshot, category (software only) or Hackatime project. The `error` lists them all. |
| 422 | Notes for reviewers over 2,000 characters |
| 422 | A re-ship without `changes`, or `changes` over 500 characters |
| 422 | A Hackatime problem (no Slack, no account, private stats, unreachable) |
| 403 | Hackatime has flagged them as a cheater |
| 409 | It's already waiting for review |
| 409 | Their Hackatime links changed mid-request; try again |
| 422 | No new time since its last approval, or its new time was already claimed by another of their projects (the two cases have different messages) |
| 404 | The special stamp isn't theirs |
| 409 | The special stamp has already been used |
| 422 | The special stamp has no effect (it's only a collectible) |

### `POST /api/projects/{id}/submissions/{sid}/recount`

Adds the time they've tracked since shipping to their ship waiting for review. No body. It counts the time exactly as shipping would, with this ship's own time taken back out of both limits first (see INTERNALS.md, "Hours accounting"), and sets the ship's `new_seconds`, `hackatime_seconds` and `counted_at`. `submitted_at` doesn't change, so the ship keeps its place in the queue, and any priority review stays on it. It adds a `time_updated` event (`seconds`: what it claims now) to the timeline, which isn't a review and isn't paid. The project page offers it while `unsubmitted_seconds` is above 0.

`200` → `Submission`.

| Status | When |
|---|---|
| 404 | Not their project, or not that project's ship |
| 409 | A reviewer has it claimed right now; a hard reject of it waiting for its check gets the same answer, so its owner can't tell |
| 409 | It isn't waiting for its first review (a reviewer has decided it) |
| 422 | No new time since it was shipped, or the new time was already claimed by another of their projects |
| 422 | A Hackatime problem (no Slack, no account, private stats, unreachable) |
| 403 | Hackatime has flagged them as a cheater |

## Uploads

### `POST /api/uploads`

A `multipart/form-data` body with one image in a field called `file`: PNG, JPEG, GIF or WebP, up to 5 MB. The type is judged from the file's bytes, not its name.

`201` → `{"url": "https://…/uploads/<sha256>.png"}`. Put the URL in a project's `screenshot_url`. Uploading the same image twice gives the same URL.

| Status | When |
|---|---|
| 400 | No `file` field |
| 413 | Over 5 MB |
| 422 | Not a PNG, JPEG, GIF or WebP |

### `GET /uploads/{file}`

Serves an uploaded image, cached for a year (names are content hashes). Mounted outside `/api`, so the frontend's proxy has to route `/uploads` to the backend too. Files live in `UPLOADS_DIR` (default `data/uploads`), and URLs are built from `PUBLIC_URL` (default: the origin of `HCA_REDIRECT_URL`).

## Profiles

Anyone signed in can see anyone's profile if they have its link (`backend/api/people.go`). The list of everyone is only for admins for now, so there's no way to browse profiles yet. It shows only what's meant for other people: the name they go by (the one they chose, or else just their first name), their Slack ID for their picture, and each project's postcard with the special stamps on it. No ships, feedback, reviewers' notes or Hackatime. Hard-rejected projects aren't shown, and a project's status is `approved` once any ship of it was, `in_review` while one is, and `building` otherwise: never whether a ship was rejected.

### `GET /api/people?q=`

Admins only for now. → `200 [{id, name, slack_id, projects, approved_seconds}]`: up to 60 people with a project to show, the most approved hours first. `q` searches the name profiles show, so nobody's found by a last name nobody sees.

### `GET /api/people/{id}`

→ `200 {id, name, slack_id, joined_at, approved_seconds, mine, projects: [{id, name, description, repo_url, demo_url, screenshot_url, category, hardware, status, approved_seconds, stamps: PlacedStamp[], created_at}]}`, newest project first. `mine` is the viewer's own. `404` for nobody.

## Boxes and special stamps

### `GET /api/boxes`

`200` → `Box[]`, newest first. Unopened boxes have `opened_at: null`.

People get boxes when their approved hours pass a milestone (granted during review), from an admin, or by picking the week's top reviewer in the review derby; those have `derby_week`, the Monday of the week (`"2026-12-14"`), where the others have `null`.

### `GET /api/derby`

The review derby: each week (Monday to Sunday, Eastern), every participant who's shipped a project picks one of the reviewers who've opted in, and whoever picked the reviewer with the most reviews gets a box.

`200` →

```ts
{
  running: boolean;           // false when it's off or hasn't started: everything below but first_week is empty
  first_week: string | null;  // when the first week starts
  week_start: string | null;
  week_end: string | null;
  reveal_at: string | null;   // when this week's results come out: 9 AM Eastern the Monday after
  can_pick: boolean;          // they're a participant who's shipped a project and hasn't picked this week
  reviewers: Reviewer[];      // who can be picked, never themselves
  pick: {                     // null until they've picked
    reviewer: Reviewer;
    picked_at: string;
    reviews: number; points: number; first_reviews: number; seconds_first_reviewed: number; // this week so far
    rank: number;             // 1 is the most points, ties share a rank; 0 if they've since opted out
    of: number;               // how many reviewers are ranked
    next_points: number | null; // the points of the nearest reviewer ahead of them; null when nobody is
  } | null;
  last: {                     // the latest week whose results are out; null before the first
    week_start: string; week_end: string;
    winners: { id: number; name: string; slack_id: string | null; points: number; underdog: boolean }[]; // everyone tied for the most; empty if nobody reviewed
    pick: Reviewer | null;    // who they picked that week
    won: boolean;
    box_id: number | null;    // the box it won them
  } | null;
  my_tagline: string | null;  // for a reviewer who's in the derby: the tagline they wrote, "" if none; null for everyone else
}

type Reviewer = {
  id: number;
  name: string;
  slack_id: string | null;    // for their picture
  tagline: string;            // the line under their name
  tagline_set: boolean;       // false while it's a stock one, because they haven't written theirs
  underdog: boolean | null;
};
```

Picks are blind: `reviewers` has no counts, and `pick` only says how their own pick is doing. `points` is what the reviewers' dashboard counts (a soft reject is 0.25, a final check 0.5, redos don't count), less first reviews that were sent back. `underdog` is whether the reviewer won none of the three weeks before, which makes the box for picking them the underdog box; it's `null` from Monday midnight until last week's results come out at 9 AM, since it would give them away.

A reviewer who hasn't written a tagline gets one of four stock ones ("in it to win it", "big fan of bugs and mice", "reviewer extraordinaire", "born to review"), always the same one for the same reviewer.

### `POST /api/derby/pick`

`{"reviewer_id": 12}` → `200`, the same as `GET /api/derby`. One pick a week, and it can't be changed. `403` if they haven't shipped a project or they're a reviewer or admin (who see the week's leaderboard, so don't pick), `409` if they've already picked this week or the derby isn't running, `422` for themselves or someone who isn't in it.

### `PUT /api/derby/tagline`

`{"tagline": "i like bugs and mice"}` → `200`, the same as `GET /api/derby`. A reviewer's own tagline, one line of up to 60 characters; `""` goes back to a stock one. `403` for anyone who isn't a reviewer in the derby, `422` if it's too long.

### `POST /api/boxes/{id}/open`

Rolls a special stamp from the box's type, among the stamp types that still have supply left, weighted by the drop table. `200` → `SpecialStamp` (what dropped).

| Status | When |
|---|---|
| 404 | Not their box |
| 409 | Already opened |
| 409 | Nothing left to drop (shouldn't happen: admins can't leave a box without an unlimited stamp) |

### `GET /api/box-types`

`200` → `BoxType[]` with live odds. Show these to people before they open anything.

### `GET /api/special-stamps`

`200` → `SpecialStamp[]`, newest first. Ones they can use on a submission have `type.effect !== "none"` and `submission_id === null`.

### `POST /api/special-stamps/{id}/seen`

A stamp an admin gave comes with `seen_at: null`, and Home opens with it in a box until it's opened there. Opening it calls this. `200` → `SpecialStamp` with `seen_at` set; calling it again changes nothing. `404` if it isn't theirs. Stamps from a box or a claim link are seen as they're made.

### `POST /api/special-stamps/claims`

```json
{ "code": "heard-it-first" }
```

Claims a stamp of the type with that claim code (the platform's `/claim/{code}` page does this as it opens). Each person gets one per type. → `201 { special_stamp: SpecialStamp, already_claimed: false }`, or `200` with `already_claimed: true` and the stamp they claimed before. `404` for a code no type has, `409` if the type's supply has run out.

## Shop

### `GET /api/shop/items`

`200` → `ShopItem[]`: active items only, by `position` then cheapest first, each with how many they've `bought`. The event ticket is the item with `kind: "ticket"`.

**Ticket batches.** A ticket with `batches` sells in batches: the first `batch_size` cost the first price, and each batch after costs `batch_step` more. The next batch goes on sale when one sells out, and `stock` counts what's left across all of them. The ticket's `price` here is what the signed-in person would pay now: the batch on sale, or their `locked_price` if that's lower.

**The launch sale.** Until 11:59 PM EST on November 18, 2026, when the community goal closes (`saleEnd` in `main.go`), everything except tickets and price locks is 10% off, rounded down but never below 1 stamp. Those items have a `sale`, and their `price` is the sale price, which is what buying charges. Prices go back to full when it ends, so a page showing sale prices should reload them at `ends_at`.

**Discount stamps.** A discount stamp stuck on an item (see "Discount stamps") takes another 10% off what they'd pay, rounded down the same way. The item has a `coupon`, its `price` is the price with it off, and buying it uses the stamp up.

**Price locks.** The item with `kind: "price_lock"` fixes their ticket at the price of the batch on sale when they buy it, for whenever they buy the ticket. It's on top of the ticket's price, it doesn't hold a ticket, and it's one per person. If the tickets sell out before they buy one, the lock is cancelled and its stamps refunded automatically.

### `PATCH /api/me`

Changes any of `name`, `dms_enabled` and `on_landing_page`, all at once or none (a bad name changes nothing). Answers like `GET /api/me`; `422` if the body has none of them.

`{"name": "Max"}` changes the name the site shows (people click their name in the top bar). It's trimmed, inner runs of spaces become one, and it has to be 1 to 50 characters with nothing invisible in it. Signing in then leaves it alone; `{"name": null}` goes back to the name on their Hack Club account. `/api/me`'s `name_customized` says which it is. Their legal `first_name` and `last_name` don't change: the Unified YSWS DB and Airtable orders use those.

The settings page's two choices are `true` or `false`:

- `dms_enabled`: whether Tickets, Please DMs them on Slack about their projects. On until they turn it off; DMs waiting to go out when they do aren't sent.
- `on_landing_page`: whether their Slack picture can ride the landing page's trains (`GET /api/riders`). `/api/me` has it `null` until they've answered, and the platform asks anyone who hasn't. Saying no takes them off straight away.

### The Smugglers' Emporium

A second shop, hidden from everyone but reviewers, admins, and people an admin let in for a project worth rewarding (`emporium` on `/api/me` says who). An item is in it when its `emporium` is true, and that's the only thing that decides: any kind can be, except rail passes and price locks, and grants can be in either. `GET /api/emporium/items` lists it the way `GET /api/shop/items` lists the shop, and answers 404 to anyone else; its items aren't in the shop's list, and buying one without access answers 404 as if it didn't exist. The launch sale doesn't apply in the Emporium.

**Regions**: an item can go everywhere (the default), `only` to some countries, or everywhere `except` some, set with `"regions": {"rule": "except", "countries": ["IN"]}` when creating or editing it. Codes are ISO 3166-1 alpha-2, in any case. The shop and the Emporium leave out items that can't go to the country of the person's Hack Club address, and buying one is a `422`; so is sending a physical item to a typed address whose country is a code it can't go to. With no address, or a country that isn't a code, everything shows. `422` for an unknown rule, a non-code, `only`/`except` without countries, or a rule on a rail pass or price lock.

**Grants** (kind `grant`, in the shop or the Emporium by `emporium`, which is false unless set) are money for a project, sold in pieces: `grant_cents` a piece (default $5), each costing `price`, unless the grant has an hourly rate. With `grant_cents_per_hour` set (null unless given), a piece instead costs the stamps for the approved hours it's worth, rounded up, so at $6.50 an hour with `STAMPS_PER_HOUR=30` a $5 piece is 24 stamps and $50 is 231. Travel stipends became set-price grants in migration 74, each piece the whole stipend, at the price it had. Pending orders of one grant item go out together as an HCB card grant whose purpose is the item's name (cut to 30 characters), unless its HCB settings give one. Buy them with `{"quantity": 10}` (1 to 200 pieces). `stock` counts pieces, so it caps the whole budget. The order's `grant_cents` is what it's worth; Airtable gets it in Stipend. Grants aren't in the launch sale. Migration 44 dropped the rule that kept them in the Emporium.

Admins let someone in with `PATCH /api/admin/users/{id}` `{"emporium_access": true, "emporium_note": "for Tiny Compiler"}`, and out with `false`, from the People tab or a ship's review page.

### `POST /api/shop/items/{id}/orders`

Buys one. For physical items, the body can give a shipping address. Digital items (kind `digital`: games, software and the like, sent by email) are sold just like physical ones, but take no address:

```json
{
  "shipping_address": {
    "name": "Heidi Trashworth", "line_1": "15 Falls Rd", "line_2": "",
    "city": "Shelburne", "state": "VT", "postal_code": "05482", "country": "US"
  }
}
```

If it's left out, the address they gave Hack Club Auth is used. Name, `line_1`, city and country are required. Tickets take no body.

Buying needs a verified identity that Hack Club Auth says is eligible for YSWS programs. If what was saved at sign-in doesn't say that, the backend asks Hack Club Auth again first.

`201` → `Order` (status `pending`; a price lock is `fulfilled` straight away, with its `locked_price`). Their stamps go down by `price` straight away. A discount stamp they stuck on the item takes 10% off, and the order uses it up.

| Status | When |
|---|---|
| 403 | Not verified yet, verification still pending, or not eligible. The `error` says which. |
| 502 | Hack Club Auth couldn't be reached to check |
| 404 | No such item, or it's inactive |
| 422 | A physical item with no address (and none on file), an incomplete address, or an address on a non-physical item |
| 409 | Already have a ticket, already have `max_per_user` of it, or sold out |
| 409 | Price locks: already have one, already have a ticket, the ticket's price doesn't change, the tickets are sold out, or the last batch is on sale (the price can't go up) |
| 422 | Not enough stamps ("That costs 1800 stamps and you have 1500, so you need 300 more.") |

### `GET /api/orders`

`200` → `Order[]`, newest first. Their ticket is an order whose `item.kind` is `"ticket"` and whose status isn't `"cancelled"`.

## Reviewing (`/api/review`, reviewers and admins)

A ship goes through up to three stages before it counts. See [REVIEW_FLOW.md](REVIEW_FLOW.md) for why, and `backend/api/stages.go` for the rules.

| Stage (queue) | Status | Who decides | Approving it… |
|---|---|---|---|
| `review` | `pending` | `can_review` | decides the hours. Goes to `fraud_check` if anything flagged it, else to `awaiting_hq`, or straight to `approved` if the reviewer can also sign off. |
| `fraud` | `fraud_check` | `can_fraud_review` | passes it, maybe cutting hours (never adding). Goes to `awaiting_hq`. |
| `hq` | `awaiting_hq` | `can_hq_review` | signs it off at any hours up to `new_seconds`: `approved`, stamps and boxes paid, sent to Unified YSWS. |

Admins can decide every stage. Reviewers can see every queue, but only decide the stages they have a flag for. Nobody can decide their own project. At every stage a ship can be **rejected** (feedback required), and at the fraud and HQ stages it can be **sent back** to `pending` (a note saying what to change required), which clears every decision on it; the timeline keeps them. It goes back to the reviewer who approved it (`returned_to`), with their technical features and justification kept to start from: it's in a "Changes requested" list at the top of the review queue, and only they get it from Next, though anyone can open it. Deciding it at the first stage again clears `returned_to`.

A ship goes to the fraud check when a fraud check fails or can't run (`fraud: true` below), when the reviewer ticks `send_to_fraud`, or when an admin has switched on `fraud_check_everything`.

```ts
interface Check {
  id: "hackatime_flagged" | "hackatime_dropped" | "shared_links" | "large_ship" | "long_day" | "identity";
  name: string;
  status: "pass" | "fail" | "inconclusive";
  severity: "info" | "warn" | "fail" | "critical"; // how bad it is when it doesn't pass
  summary?: string; // why, when it doesn't pass
  fraud: boolean;   // a fraud signal: failing or inconclusive sends it to the fraud check
}
interface Claim { user_id: number; name: string; expires_at: string }
```

### `GET /api/review/queue?stage=review|hardware|fraud|hq`

`stage` defaults to `review`. `review` and `hardware` both hold ships waiting for their first review: software ones and hardware ones. The fraud check and HQ hold both. `200` →

```ts
interface Queue {
  counts: { review: number; hardware: number; fraud: number; hq: number };
  items: {
    id: number;            // submission ID
    project_id: number; project_name: string;
    category: string | null;      // the project's (see Project)
    repo_language: string | null; // the project's (see Project)
    hardware: boolean;            // the project's (see Project)
    user_id: number; user_name: string; slack_id: string | null;
    status: ReviewStatus;
    hackatime_projects: string[];
    new_seconds: number;
    approved_seconds: number | null; // the reviewer's number, at the later stages
    submitted_at: string; reviewed_at: string | null;
    reviewer_name: string | null;
    fraud_reasons: string[];
    override_reason: string | null; // approved for more than Hackatime tracked
    priority: boolean;     // a priority review (Express) stamp is on it
    reship: boolean;       // the project was approved before
    changes: string | null; // a re-ship's: what changed since then
    claim: Claim | null;   // who's on it right now
    skipped_by_me: boolean;
    mine: boolean;         // their own project
    // Sent back by the fraud check or HQ to the reviewer who approved it:
    // who to, who by, from which stage, and the note saying what to change.
    returned?: { to: { id: number; name: string }; by: string; from: 'fraud' | 'hq'; note: string; to_me: boolean };
  }[];
}
```

Priority review first, then oldest first. `422` for an unknown stage. `POST /api/review/next` gives a reviewer the ships sent back to them first, and never someone else's.

### `GET /api/review/stats`

The dashboard at the top of the queue: this week's leaderboard and the all-time one, and how the queue is doing. A **review** is one decision on a ship, its timeline event: approving or rejecting at the first review, passing or rejecting at the fraud check, signing off or rejecting at HQ, or sending back. Comments, notes and edits aren't reviews, and Sidekick decisions count the same. The admin's pay view below counts the same way. Weeks run Monday 12:00 AM to Monday 12:00 AM Eastern.

The dashboard shows **points** instead, which the bonuses count too: a soft reject (a hard one its check softened included) is a quarter of a review, a final check (any other decision at the fraud check or HQ sign-off, made since `review_settings.final_checks_half_from`, migration 73) is half of one, and redos don't count. `reviews` stays the plain count.

```ts
{
  week_start: string; week_end: string;
  today: string;                       // YYYY-MM-DD, Eastern
  days: { day: string; reviews: number; points: number }[]; // this week, Monday first: by everyone
  week: Leader[]; all_time: Leader[]; // most points first; names only
  pace: {
    reviewed: number;              // reviews this week, by everyone
    shipped: number;               // ships submitted this week
    seconds_approved: number;      // hours signed off this week
    waiting: number;               // ships waiting for a first review now
    oldest_wait_seconds: number | null;
    median_wait_seconds: number | null; // for a first review, over the last 7 days
  };
}
Leader = { id; name; reviews; points; first_reviews; fraud_checks; hq_decisions; seconds_first_reviewed; last_review_at }
```

### `GET /api/review/bonuses`

The bonuses under the dashboard, for the viewer (`backend/api/reviewbonuses.go`). Counted in points, as above; days and weeks are Eastern.

- **Daily shipment:** 3 tickets for 3 reviews in a day. **Weekly shipment:** 8 tickets for 10 in a week. Tickets whatever the reviewer is paid in, straight onto their balance as a `review_bonus` entry, once per day or week (`review_bonuses`). They wait for the reviewer's trial to pass, then come at once. A background job gives them every minute; this route gives the viewer's first.
- **First place:** a review that leaves its reviewer with more points that week than anyone else (a tie isn't a lead) pays 1.1x. It's settled when the review is made and kept with it (`review_pay`, below).

Both count from `review_settings.bonuses_from` (when migration 52 ran); the day and week it falls in count whole.

```ts
{
  today: string; day_end: string; week_start: string; week_end: string; // the ends: when they reset
  trial_passed: boolean;
  daily: Shipment; weekly: Shipment;
  lead_pct: number;                       // 110
  leader: { id; name; reviews } | null;   // null: nobody yet, or a tie
  second: { id; name; reviews } | null;   // the next one down; in a tie, the other at the top
  tied: boolean; top_reviews: number;
  you_lead: boolean;
  behind: number;                         // points until they'd be alone in the lead
  lead_reviews: number;                   // their reviews this week that earned the multiplier
}
Shipment = { reviews: number; goal: number; tickets: number; earned: boolean; given: boolean; counting: boolean }
```

### `POST /api/review/usage`

How reviewers and admins use the platform (`backend/api/usage.go`, `platform/src/lib/usage.js`). Reviewer and admin pages send batches of `{events: [{kind, target, page, submission_id?, ms?}]}`, up to 100 at once → `204`. Participants get `403`: they're never tracked. `kind` is `page` (a page or tab), `link` (a resource opened from a ship: demo, repo, Telescreen, a GitHub commit…), `panel` (a tab clicked to), `view` (a part of the review page on screen, `ms` its total time), `edit` (a field changed, once per ship) or `action` (a button, a feedback template). `target` and `page` are slugs set in the frontend (`data-track` names), never typed text; malformed events are dropped, not refused.

### `POST /api/review/next`

`{"stage": "review"}` claims the next ship in that queue for 30 minutes and answers `200 {submission_id, claim}`: their own live claim if they have one, otherwise the first ship (priority first, then oldest) that nobody's holding, isn't theirs, and they haven't skipped in the last 3 hours. `204` when there's nothing left. `403` for a stage they can't decide. Two reviewers asking at once never get the same ship.

`"stage": "hardware"` claims from the hardware queue, and `"review"` only software ships. `"categories": ["game", "website"]` and `"languages": ["Rust"]` (both optional) keep it to ships whose project is in one of those categories (`cad` included) and one of those languages; `""` in either matches none (uncategorized, or no language known). Their own claim and ships sent back to them still come first, whatever queue or category they're in. `422` for an unknown category. The queue page keeps a reviewer's picks in their browser, the hardware queue's apart from the others', and sends them from the ship page's Next as well.

### Claims

- **`POST /api/review/submissions/{id}/claim`** → `200 Claim`. Claims it, or renews their claim, for 30 minutes. `409` if someone else holds it ("Ana is reviewing this right now (until 14:05 UTC).") or it's been decided. `403` for their own project or a stage they can't decide.
- **`DELETE /api/review/submissions/{id}/claim`** → `204`. Lets go of their claim; admins can clear anyone's.
- **`POST /api/review/submissions/{id}/skip`** → `204`. Lets go, and Next won't give it to them for 3 hours.

Claims are advisory but enforced at decision time: nobody can decide a ship someone else holds. Deciding drops the claim. Opening the review page doesn't claim.

### `GET /api/review/submissions/{id}`

With `?evidence=0` it answers from the database alone, without asking Hackatime, GitHub, the links or the Unified YSWS DB: `checks`, `projects_sharing_links`, `hackatime`, `github`, `unified_records`, `unified_person`, `days`, `commit_seconds` and `after_last_commit_seconds` come back empty or null, and `window_start` and `telescreen_hackatime_url` aren't set. The review page shows the ship from that, then asks without it for the rest. Without `?evidence=0`, the response has a `Server-Timing` header with how long each of those services took.

`200` →

```ts
interface ReviewDetail {
  submission: Submission;  // with the reviewer-only fields; status is a ReviewStatus
  stage: "review" | "fraud" | "hq" | ""; // "" once decided
  project: Project;        // its submissions have the reviewer-only fields too
  user: {
    id: number; name: string; email: string; slack_id: string | null;
    verification_status: string; ysws_eligible: boolean;
    reviewer_note: string | null; // see PUT /api/review/users/{id}/note
  };
  events: ShipEvent[];     // the project's whole timeline, oldest first
  checks: Check[];         // run just now
  projects_sharing_links: { id: number; name: string; repo_url: string | null; demo_url: string | null; user_id: number; user_name: string }[];
  hackatime: { seconds: number; projects: { name: string; seconds: number; project_id: null }[]; convicted: boolean; ai_seconds: number | null } | null; // ai_seconds: the part of seconds Hackatime logged as AI coding, null if it couldn't say
  hackatime_error?: string;
  claim: Claim | null;
  can_decide: boolean;     // whether the viewer can decide it right now
  cant_decide_reason?: string;
}

interface ShipEvent {
  id: number;
  submission_id: number;
  kind: "comment" | "internal_comment" | "flagged" | "approval" | "fraud_pass" | "sent_back" | "final_approval" | "rejection" | "reopened" | "time_updated";
  stage: ReviewStatus;     // the ship's status when it happened
  actor: { id: number; name: string } | null; // null for "flagged", which the checks did; the maker for "time_updated"
  seconds: number | null;  // approvals: the hours from then on; time_updated: what the ship claims now
  message: string | null;  // what the participant sees
  internal: string | null; // reviewers only: justification, notes, reasons
  by_admin: boolean;       // the actor is an admin or superadmin now; the review page shows their internal comments in gold on black
  created_at: string;
  edited_at: string | null;
}
```

`404` if there's no such submission.

### `POST /api/review/submissions/{id}`

```json
{
  "action": "approve",
  "stage": "pending",
  "approved_seconds": 7200,
  "feedback": "Great work!",
  "internal_notes": "Hackatime matches the commits.",
  "send_to_fraud": false,
  "override_reason": "3 hours soldering the board, which Hackatime can't track."
}
```

- `action`: `approve`, `reject` or `send_back`. What approving means depends on the stage (table above).
- `stage`: optional, the status the reviewer was looking at. If the ship has moved on since, `409` instead of applying the decision to a stage they didn't mean. The review pages always send it.
- `new_seconds`: optional, what the ship claimed when the reviewer looked. If its maker has added time since (`recount`), `409`, so nobody approves or cuts hours they didn't see. The review pages always send it.
- `approved_seconds`: approvals only. Defaults to all of `new_seconds` at the first stage and to the current `approved_seconds` after that. The fraud check can only lower it; HQ can set anything up to `new_seconds`.
- `feedback`: shown to the participant. Required to reject.
- `internal_notes`: reviewers only. Required to send back. On a fraud-check pass, it's what the fraud reviewer checked: HQ sees it and it goes into the Unified YSWS justification.
- `justification`: HQ sign-off only. The first reviewer's justification, as HQ edited it (empty clears it). With `technical_features`, HQ can rewrite the first review as it signs off; the ship's copies change (which is what goes to the Unified YSWS DB), and an `internal_comment` by HQ keeps the old text on the timeline. Technical features sent at the fraud check are ignored.
- `send_to_fraud`: first-stage approvals only.
- `override_reason`: approving more than Hackatime tracked (`new_seconds`) needs a reason, at the first stage or at HQ. At HQ the reviewer's reason carries over, so it's only needed for a new one. The fraud check can't go over. An approval over Hackatime always waits for HQ sign-off, even from someone who could sign off themselves. The reason isn't shown to the participant; it goes to HQ, the timeline and the Unified YSWS justification.

Signing off pays stamps for the approved time and grants a box for every milestone the person's approved total has now reached, all at once. Nothing is paid before that.

`200` →

```ts
interface ReviewResult {
  submission: Submission; // with the reviewer-only fields
  stamps_paid: number;    // 0 unless this signed it off
  stamps_forfeited: number; // what a hard reject took back from the project, else 0
  boxes_granted: Box[];
}
```

| Status | When |
|---|---|
| 422 | Bad action, missing feedback or reason, hours out of range, or more than Hackatime tracked without an `override_reason` |
| 404 | No such submission |
| 403 | Their own project, or a stage they can't decide |
| 409 | Already decided, moved on from `stage`, someone else holds it, or sending back a ship that's already pending |

### Comments, notes and templates

- **`POST /api/review/submissions/{id}/comments`** `{"message": "Can you add a README?", "internal": false}` → `201 ShipEvent`. Not internal: the participant sees it on their project. `422` for an empty or 5,000+ character message, `403` on their own project.
- **`POST /api/review/submissions/{id}`** with `"action": "reject", "block_resubmit": true` is a hard reject: the project can't be shipped again (`403` from `POST /api/projects/{id}/submissions`, `409` for changing its Hackatime projects) until HQ or an admin allows it, and every ticket its ships were paid is taken back (`stamps_forfeited`; see INTERNALS.md). Needs `internal_notes`; any reviewer who can decide the ship's stage can do it. From someone without HQ powers it doesn't take effect yet: the ship goes to `reject_check`, and its owner sees it exactly as before (`pending`, or `final_check` with its approved hours if it was rejected at the fraud check or HQ), with no feedback and no DM until HQ or an admin checks it (below). HQ's and admins' own take effect at once. Projects say `resubmit_blocked`; the review page says who blocked it, why, and what it took (`resubmit_block: {at, by, reason, forfeited_stamps}`), and the event `blocks_resubmit`.
- **`GET /api/review/past?scope=mine|all&status=approved|rejected`** → `200 {all, items}`: decided ships, the latest decided first, at most 200. Each item: `{id, project_id, project_name, user_id, user_name, status, new_seconds, approved_seconds, submitted_at, decided_at, decided_by, feedback, resubmit_blocked, forfeited_stamps, shipped_again}` (`forfeited_stamps` is 0 unless the project is hard-rejected). Reviewers get the ships they made a decision on whatever `scope` says; HQ and admins get everyone's unless `scope=mine`.
- **`GET /api/review/prereviews/prompt?limit=10&all=1`** → `200 {prompt, ship_ids, waiting}`: the instructions and up to `limit` (default 10, at most 25) ships in review without a pre-review, oldest first (`all=1`: with one too). `waiting` is how many have none. The fraud check, HQ and admins; reviewers with only Review when `prereviews_for_reviewers` is on (`403` otherwise, for all three of these). The ship detail's `prereviews_visible` says the same, and `prereview` is null when it's false.
- **`GET /api/review/prereviews/batch`** (or `GET /api/prereviews` with `Authorization: Bearer $PREREVIEW_TOKEN`) → `200 {instructions, ships: [{id, name, repo_url, demo_url, context}]}`: the same ships, with instructions for one cloned repo, for `scripts/prereview.mjs`.
- **`POST /api/review/prereviews`** (or `POST /api/prereviews` with the token) `{"text": "<Claude's answer as pasted>"}` or `{"prereviews": [{ship_id, summary, scale, features, ai_usage: {level, evidence}, readme, demo, contributions: [{name, commits, areas}], notes}], "model": "sonnet", "source": "script"}` → `200 {saved: [ids], failed: [{ship_id, error}]}`. Each is saved or refused on its own: no ship_id, a level that isn't none/low/medium/high, a ship that's been decided. `422` if there's no JSON or no pre-reviews in it. The review page's ship detail has it as `prereview` (null without one), with `source`, `model`, `by` and `created_at`. Never a ship event, never paid.
- **`GET /api/review/projects/{id}`** → `200 {submission_id}`: the project's latest ship, at any stage, so a link to someone else's project (`/projects/{id}`, which only its owner can open) takes a reviewer to its review page. `404` if there's no such project, or it's never been shipped.
- **`PATCH /api/review/projects/{id}`** `{"demo_url": "https://...", "screenshot_url": "https://...", "category": "game", "hardware": true}` → `200 Project`: anyone who can review fixes a shipped project's demo link, screenshot or category, or moves it to the other queue (`hardware`), even while it's in review, instead of rejecting it for a wrong one. Fields left out aren't changed and none can be emptied (`422`, and for an unknown category or a category on a hardware project). Moving it clears its category: one moved to hardware gets `cad` if its repo is only CAD, and one moved to software has none until a reviewer picks one (in the same request, or after). Each change is a comment on the latest ship that the maker sees ("A reviewer changed the demo link to … (it was …)", "A reviewer changed the category to Game (it was Webapp).", "A reviewer changed the project to Hardware (it was Software)."); comments aren't reviews, so it isn't paid. `403` on their own project, `409` if it was never shipped.
- **`PUT /api/review/projects/{id}/resubmit-block`** `{"blocked": false}` or `{"blocked": true, "reason": "..."}` → `200 {resubmit_blocked, resubmit_block}`. HQ and admins only; not on their own project. Blocking takes back the project's tickets like a hard reject, and is `409` while it has a ship in review (hard-reject that ship instead). Allowing it with `"restore_stamps": true` gives back what was taken; without it they stay taken.
- **`GET /api/review/hard-rejects`** → hard rejects waiting for their check, the oldest first: `{submission_id, project_id, project_name, owner_name, reviewer_name, stage, feedback, reason, new_seconds, rejected_at, held, forfeited_stamps, shipped_again}`. HQ and admins only. `held: false` is one from before checks existed (migration 46), which already took effect.
- **`POST /api/review/submissions/{id}/hard-reject-check`** `{"verdict": "uphold" | "soften" | "requeue", "note": "...", "restore_stamps": false}` → `204`. HQ and admins only; not on their own project. `uphold`: it takes effect (blocked, tickets taken back, the `rejected` DM). `soften`: it goes out as a soft reject. `requeue` (needs `note`): back to the review queue, its owner told nothing. On one that already took effect, `soften` lets the project back in and `requeue` undoes it like `reopen`; letting a project back in or undoing its rejection any other way counts as not upholding. `409` if nothing's waiting. Reviewer pay pays a hard reject in full only once upheld. The review page shows HQ and admins this as **Hard reject check**.
- **`POST /api/review/submissions/{id}/reopen`** `{"reason": "...", "restore_stamps": false}` → `204`: undoes a rejection. HQ and admins only. `409` if it isn't rejected, the project has been shipped again since, its Hackatime projects have changed, or another of their ships has claimed its time since (see INTERNALS.md, "Hours accounting"). Not a review: it doesn't count toward pay. `restore_stamps: true` gives back the tickets a hard reject took.
- **`PUT /api/review/users/{id}/note`** `{"note": "Hackatime was broken until Nov 5"}` → `200 {note}`. A note about the person that reviewers see on all their ships. `""` clears it.
- **`GET /api/review/templates`** → `200 FeedbackTemplate[]` (`{id, title, body, created_by, updated_at}`), by title. **`POST`** `{title, body}` → `201`, **`PATCH /{id}`** `{title, body}` → `200`, **`DELETE /{id}`** → `204`. Shared by everyone who reviews. `422` for an empty title or body.

## Robert (`POST /api/robert/webhook`)

Robert's outcome webhook (`backend/api/robert.go`), there only when `ROBERT_WEBHOOK_SECRET` is set. `X-Robert-Signature` has to be `sha256=` and the hex HMAC-SHA256 of `<X-Robert-Timestamp>.<raw body>` with the secret, and the timestamp within 5 minutes, or it's `401`. For `outcome.set` and `outcome.cleared` it marks the project to be read from Robert on the next pass (within a minute); what the payload says isn't used beyond its `projectId`. `204`, for those, `ping` and anything else.

## Sidekick (`POST /api/sidekick`)

The master endpoint for [Sidekick](https://github.com/hackclub/sidekick), Hack Club's review platform, following its `docs/PROTOCOL.md`. It's only there when `SIDEKICK_SECRET` is set, and every request needs `Authorization: Bearer <SIDEKICK_SECRET>`. Errors are `{"error": "NOT_FOUND" | "CONFLICT" | "FORBIDDEN" | "VALIDATION_ERROR" | "INVALID_ACTION" | "UNAUTHORIZED", "message": "..."}`.

Supported actions: `HEALTH_CHECK`, `GET_PROGRAM_STATS`, `FETCH_PROJECTS`, `FETCH_PROJECT_DETAIL`, `FETCH_PROJECT_TIMELINE`, `FETCH_AUTHOR_PROJECTS`, `FETCH_USER_NOTE`, `UPDATE_USER_NOTE`, `SUBMIT_REVIEW_ACTION`, `UPDATE_REVIEW_ACTION`. The shop actions answer `INVALID_ACTION`: orders are fulfilled through Airtable.

How Crossroads maps onto it is in [REVIEW_FLOW.md](REVIEW_FLOW.md#sidekick). The short version: `fraud_check` and `awaiting_hq` both look like `pending_hq`, Sidekick decisions go through the same rules as the review pages, and the reviewer has to have signed in to Crossroads once.

## Admin (`/api/admin`, admins only)

Admin user shape, used by several routes below:

```ts
interface AdminUser {
  id: number; name: string; email: string; slack_id: string | null;
  role: Role; stamps: number; verification_status: string; ysws_eligible: boolean;
  can_review: boolean; can_fraud_review: boolean; can_hq_review: boolean; // review stages; admins can do all
}
```

### People

**`GET /api/admin/users?q=heidi`** → `200 AdminUser[]`. Matches part of a name or email, or a whole Slack ID. Without `q`, the newest 50 people.

**`PATCH /api/admin/users/{id}`** with any of `{"role": "reviewer", "can_review": true, "can_fraud_review": false, "can_hq_review": false}` → `200 AdminUser`. Fields left out don't change. `422` for an unknown role, making someone a superadmin or changing a superadmin's role (both are only set in `backend/main.go`), an admin removing their own admin role, or review stages on a participant. `404` for no such user. Changes apply on the person's next request.

### Reviewer stats (what reviewers are paid by)

`GET /api/admin/reviewer-stats?from=2026-11-09&to=2026-11-15` counts each person's reviews (as defined under `GET /api/review/stats`) for those days, both included, midnight to midnight Eastern. Without `from` and `to` it's this week. Each row has `name`, `email`, `slack_id`, `reviews` (the total), `first_reviews` with `first_approvals` and `first_rejections`, `fraud_checks`, `hq_decisions`, `later_sent_back` (first reviews whose approval was later sent back; they still count), `seconds_first_reviewed` and `last_review_at`. Ships can't be deleted and events never are, so a finished period's counts never change.

`GET /api/admin/reviews?from=&to=[&reviewer=ID]` lists the reviews behind the counts, oldest first. Add `&format=csv` to either for a spreadsheet; cells a spreadsheet would read as a formula get a leading apostrophe. The admin page shows these as **Review stats**.

`GET /api/admin/usage?from=&to=[&reviewer=ID]` (admin page, under **Review stats**) reads them back for those days (Eastern, both included; this week without them): `targets` (`{kind, target, uses, people, ships, median_ms, total_ms}`, everyone's or one person's), `people` (per person: `ships_opened, links, panels, edits, pages, view_ms`, and from their decisions, redos left out: `reviews, approvals, soft_rejects, hard_rejects, sent_back, hard_rejects_softened, approvals_sent_back, seconds_approved, seconds_claimed, deflated, over_hackatime, median_feedback_chars, timed, median_seconds`, the last two being time from first opening the ship, within 6 hours, to deciding), and `heatmap` (`{weekday, hour, reviews}`, Eastern, 1 is Monday).

### Reviewer pay

Each review is worth 4 tickets or 60¢, or a crunch period's rate if it was made in one (the highest if two overlap); a soft reject 1 ticket or 15¢ (before Nov 25, 2026 at 10:30 AM Eastern it was a full review); a final check (any other decision at the fraud check or HQ sign-off) half a full review's rate, since `review_settings.final_checks_half_from` (migration 73, when it was deployed; earlier ones were full reviews); a hard reject a full review once its check upholds it, and a soft reject if the check doesn't. A review is what the review stats count, except redos (a reviewer changing a review sent back to them, migration 39). A reviewer's first 10 reviews are a trial, worth 45 tickets together, paid when an admin passes it after looking them over; nothing else of theirs is paid until then. Everyone with more than 10 reviews when this began passed (migration 47), and anyone some of whose first 10 were paid the old way has no trial. Each review's pay is fixed when it's made (`review_pay`, migration 52): the full and soft-reject rates at the time, and the 1.1x first-place multiplier if it earned it. Its worth is the rate for what it turned out to be, times the multiplier. Each day's unpaid reviews are rounded once, half up, and shared out over them (3 at 4.4 tickets make 13), so a payment or invoice adds up exactly. Adding, changing or removing a crunch period reprices the unpaid, uninvoiced reviews in its time; otherwise rates never change once a review is made. What each review was paid is kept with it (`review_payment_events.amount`). Days are Eastern. Code: `backend/api/compensation.go`.

**Reviewers** (`/api/review/...`, anyone who can review):

- **`GET /api/review/compensation`** → `{state, trial, method, asked, usd_enabled, rates, days, owed, held_for_check, held_for_trial, invoiced_cents, paid_tickets, paid_cents, invoices}`. `state` is `locked` until their 10 trial reviews are done (`days` is empty), `trial_check` until an admin passes the trial, then `open`. `days` is `{day, reviews, soft_rejects, paid, invoiced, owed, held, trial, lead, tickets, cents}` (`lead`: reviews at the first-place multiplier), oldest first; `tickets`/`cents` are what the day's reviews came to (paid, in what they were paid in) or come to (in how they're paid). `owed` is `{reviews, tickets, cents}`, what can be paid now. `rates` is `{tickets, cents, soft_tickets, soft_cents, lead_pct, crunches}`.
- **`PUT /api/review/compensation/method`** `{"method": "tickets" | "usd"}`. Dollars are `403` ("ask in #crossroads-railyard") until an admin sets them up as a contractor.
- **`POST /api/review/compensation/invoices`** → `201` invoice: contractors paid in dollars, once the trial passed. It takes every review they're owed for, with its amount, and no other invoice can take them unless it's canceled. `409` if nothing's owed.
- **`GET /api/review/compensation/invoices/{id}`** → the invoice (`number` like `CR-0007`, `status` open, paid or canceled) with `lines` (`{day, soft_reject, crunch, lead, reviews, cents, amount}`) and the reviewer's name, email and Slack ID. Their own, or any for an admin; `404` otherwise. `/review/invoices/{id}` shows it ready to print.
- **`POST /api/review/compensation/invoices/{id}/cancel`**: an open invoice, by its reviewer or an admin. `409` if it's paid or canceled.

**Admins** (`403` for anyone else):

- **`GET /api/admin/reviewer-pay`** → `{reviewers, invoices, rates, payments, auto_pay_tickets}`. Each reviewer: `method`, `asked`, `usd_enabled`, `reviews`, `trial` (`{done, needed, tickets, applies, passed, paid, owed}`), `trial_reviews` (their first 10, while the trial waits to be passed), `owed_reviews`, `owed_tickets` (what paying them tickets now comes to, the trial included), `owed_cents`, `held_for_check`, `held_for_trial`, `invoiced_cents`, `paid_tickets`, `paid_cents`.
- **`POST /api/admin/reviewer-pay/reviewers/{id}/trial`**: passes the trial and pays its 45 tickets. `409` before 10 reviews or if already passed.
- **`PATCH /api/admin/reviewer-pay/reviewers/{id}`** `{"usd_enabled": true}`: a contractor, who can be paid in dollars. Turning it off moves them back to tickets.
- **`POST /api/admin/reviewer-pay/tickets`** `{"payments": [{"reviewer_id": 3, "tickets": 52}]}`: pays each reviewer everything they're owed in tickets (the trial if it's due, their reviews if they're paid in tickets) as a stamp adjustment. `tickets` is what the admin saw: if it's different now, `409` and nothing's paid. All or nothing.
- **`POST /api/admin/review-invoices/{id}/paid`**: the money's been sent; pays the invoice's reviews (currency `usd`, only recorded).
- **`POST /api/admin/crunch-periods`**, **`PATCH /api/admin/crunch-periods/{id}`** `{name, starts_at, ends_at, tickets_per_review, cents_per_review}`, **`DELETE /api/admin/crunch-periods/{id}`**.
- **`PATCH /api/admin/reviewer-pay/settings`** `{"auto_pay_tickets": true}`: every 10 minutes, pay the tickets owed for days that are over, and trials that passed unpaid, as the admin who switched it on (whose own reviews wait for someone else).

Nobody can pay themselves, pass their own trial or change their own contractor status (`403`). Every payment is in the audit log as `review_pay.tickets` or `review_pay.usd`, and payments can't be changed afterwards. The admin page shows this to admins as **Reviewer pay**; the review page's **Compensation** tab is the reviewer's.

The review page's **Review stats** tab has reviewer versions of both. `GET /api/review/reviewer-stats` is the same counts for everyone, but `email` and `slack_id` are left out unless you're an admin, and its CSV is admins only (`403`). `GET /api/review/reviews` lists only your own reviews, CSV included; asking for someone else's with `&reviewer=` is a `403` unless you're an admin.

### `GET /api/review/insights?from=&to=`

The rest of the Review stats tab, for Eastern days `from` to `to` (this week without them; `422` like reviewer-stats):

```ts
{
  from: string; to: string;
  // Every queue now, waiting or not: the first review is software (review)
  // and hardware. A ship's wait starts when it reached its stage (its last
  // approval, pass, send-back, reopening or flag).
  waiting: { stage: 'review' | 'hardware' | 'fraud' | 'hq'; waiting: number; median_wait_seconds: number | null;
    average_wait_seconds: number | null; oldest_id: number | null; oldest_project: string | null; oldest_wait_seconds: number | null }[];
  // Decisions in the period, per stage: passed = approved, passed or signed off.
  decisions: { stage: 'review' | 'fraud' | 'hq'; passed: number; rejected: number; sent_back: number }[];
  reviewers: number;           // people who made a review
  seconds_signed_off: number;  // hours HQ signed off
  // The ships shipped in the period, counted at every step they ever reached.
  funnel: { shipped: number; first_reviewed: number; passed_first_review: number; fraud_checked: number;
    reached_hq: number; signed_off: number; rejected: number; in_review: number };
  median_first_review_seconds: number | null; // shipping to the first decision
  median_sign_off_seconds: number | null;     // shipping to HQ's sign-off
  days: { day: string; reviews: number }[];   // each day of the period up to today
}
```

### Review settings

**`GET /api/admin/review-settings`** → `200`, and **`PATCH`** with any of the fields → `200`:

```ts
interface ReviewSettings {
  fraud_check_everything: boolean; // every approved ship goes through the fraud check
  large_ship_seconds: number;      // ships claiming more than this get a fraud check (default 20h)
  long_day_seconds: number;        // so do ships with a UTC day over this on the project (default 14h)
  prereviews_for_reviewers: boolean; // reviewers with only Review see pre-reviews (default off)
  updated_at: string;
}
```

`422` unless `large_ship_seconds` is over 0 and `long_day_seconds` is 1 to 86,400. Changes apply to approvals from then on.

**`POST /api/admin/users/{id}/stamp-adjustments`** with `{"amount": -300, "note": "clawback: copied project"}` → `201 AdminUser` (with their new balance). The amount can be negative, and can take them below zero. A note is required (1,000 characters max). `422` for a zero amount or no note, `404` for no such user.

**`POST /api/admin/users/{id}/boxes`** with `{"box_type_id": 1}` → `201 Box`. `404` for no such user, `422` for no such box type.

**`POST /api/admin/users/{id}/special-stamps`** with `{"special_stamp_type_id": 1}` → `201 SpecialStamp`. Comes out of the type's supply: `409` if it's run out. It takes over their Home until they've opened it (`seen_at` is null until then). `404` for no such user, `422` for no such type.

### Role invites

For giving someone a role before they've ever signed in.

```ts
interface RoleInvite {
  id: number; email: string; role: "reviewer" | "admin";
  invited_by_name: string | null; // null if that admin's account is gone
  created_at: string;
}
```

**`GET /api/admin/role-invites`** → `200 RoleInvite[]`, newest first.

**`PUT /api/admin/roles-by-email`** with `{"email": "orpheus@hackclub.com", "role": "reviewer"}` (`participant`, `reviewer` or `admin`) sets the role of whoever has that Hack Club Auth email, ignoring case. If they've signed in, it changes now: `200 {"applied": "now", "user": AdminUser}`, and any role waiting for that email is dropped. If not, it waits: `201 {"applied": "on_sign_in", "invite": RoleInvite}`, and the first time they sign in they get it and the invite is used up, so a later change sticks. Setting the same email again replaces the role waiting; `participant` for someone who hasn't signed in drops it (`200 {"applied": "cleared"}`). Back to participant clears someone's review stages; a new reviewer starts on first reviews unless stages are set too (the same goes for `PATCH /api/admin/users/{id}`), and an admin ticks the fraud check and HQ sign-off. `422` for something that isn't a bare email address, an unknown role, an admin's own email with a role below admin, `superadmin`, or a superadmin's email (superadmins are set in main.go).

**`DELETE /api/admin/role-invites/{id}`** → `204`. `404` if it doesn't exist, including once it's been used.

### Special stamp types

```ts
interface AdminSpecialStampType extends SpecialStampType {
  supply_cap: number | null; // null is unlimited
  issued_count: number;      // how many exist
  applied_count: number;     // how many have been used on submissions (list only; 0 elsewhere)
  claim_code: string | null; // anyone signed in can claim one at /claim/{code}; null if not
}
```

**`GET /api/admin/special-stamp-types`** → `200 AdminSpecialStampType[]`.

**`POST /api/admin/special-stamp-types`**:

```json
{ "name": "Express", "description": "Skip the line", "image_url": null,
  "rarity": "rare", "effect": "priority_review", "supply_cap": 25 }
```

`name` and `rarity` are required. `effect` defaults to `"none"`. `supply_cap` is *nullable* (null or left out = unlimited). `claim_code` is lowercased, can only have letters, numbers and dashes, and has to be unique (`409` if another type has it); null or `""` means it can't be claimed. → `201 AdminSpecialStampType`. `422` for invalid fields.

**`PATCH /api/admin/special-stamp-types/{id}`**: any of the same fields. → `200`. Lowering `supply_cap` below `issued_count` just stops further drops; nobody loses theirs. `409` if capping it would leave a box type with no unlimited stamp type, since that box could then come up empty. `404` for no such type.

### Box types

```ts
interface AdminBoxType {
  id: number; name: string; description: string; image_url: string | null;
  drops: { special_stamp_type_id: number; weight: number }[]; // including types that have run out
}
```

**`GET /api/admin/box-types`** → `200 AdminBoxType[]`.

**`POST /api/admin/box-types`** with `{"name": "Starter box", "description": "", "image_url": null}` → `201 AdminBoxType` with no drops. Set its drops before handing any out.

**`PATCH /api/admin/box-types/{id}`**: name, description, image_url (*nullable*). → `200`.

**`PUT /api/admin/box-types/{id}/drops`** replaces the whole drop table:

```json
[ { "special_stamp_type_id": 1, "weight": 90 },
  { "special_stamp_type_id": 2, "weight": 10 } ]
```

A type's chance is its weight over the total weight of types that still have supply. → `200 AdminBoxType`. `422` if a weight isn't above 0, a type is listed twice or doesn't exist, or none of the types is unlimited.

### Milestones

```ts
interface Milestone { id: number; name: string; approved_seconds: number; box_type_id: number }
```

**`GET /api/admin/milestones`** → `200 Milestone[]`, lowest first.

**`GET /api/admin/derby`** → `200 {"first_week": "2026-12-14" | null, "box_type_id": number | null, "underdog_box_type_id": number | null, "reviewers": {id, name, opted_in_at}[]}`.

**`PUT /api/admin/derby`** with `{"first_week": "2026-12-14", "box_type_id": 1, "underdog_box_type_id": 2, "reviewer_ids": [3, 4]}`: all of the settings at once, and everyone who's opted in. → `200`, the same as the `GET`. A `null` `first_week` turns the derby off. `422` if `first_week` isn't a Monday or comes without both box types, for no such box type, or if a reviewer doesn't exist or is a superadmin (they're never in it); `409` for moving `first_week` once a week has been settled.

**`POST /api/admin/milestones`** with `{"name": "First 10 hours", "approved_seconds": 36000, "box_type_id": 1}` → `201 {"milestone": Milestone, "boxes_granted": number}`. Everyone already past it gets the box straight away; `boxes_granted` says how many did. `409` if there's already a milestone at that many seconds, `422` for a bad name, non-positive seconds or no such box type.

### Shop items

**`GET /api/admin/shop-items`** → `200 ShopItem[]`, including inactive ones, in shop order.

**`POST /api/admin/shop-items`**:

```json
{ "kind": "ticket", "name": "Crossroads ticket", "description": "", "image_url": null,
  "price": 1800, "stipend_cents": null, "stock": null, "max_per_user": 1, "active": true }
```

`kind`, `name` and `price` are required; `price` is at most 2,147,483,647 (`422` above that). Stipends are grants now: `kind: "stipend"` is refused. Grants need `grant_cents` (default $5); `price` is what a piece costs, unless `grant_cents_per_hour` is set, which works the price out from it. Tickets and price locks are always one per person (`max_per_user` defaults to 1 for them, and anything else is rejected). A ticket can sell in batches with `batch_size` and `batch_step` (both or neither, both above 0); its `price` is then the first batch's, and it needs a `stock`, the total across every batch. For Crossroads: price 1800, stock 30, `batch_size` 6, `batch_step` 150, which is 60 hours up to 80. The price lock is `{"kind": "price_lock", "name": "Price lock", "price": 150}`. `category` is one of `peripherals`, `everyday` (everyday items), `games` (games and consoles) or `hardware` (hardware supplies), or null; rail passes and price locks can't have one (`422`). `stock`, `max_per_user`, `image_url` and `category` are *nullable* (null = unlimited / none). `active` defaults to true and `position` to 0. → `201 ShopItem`.

**`PATCH /api/admin/shop-items/{id}`**: any of the same fields. → `200`. Price changes don't affect existing orders. Set `active: false` to take something out of the shop. `takes_coupons` (default true) says whether discount stamps go on it; it's ignored for rail passes and price locks, which never take them, and migration 54 unticked travel stipends. Discount stamps stuck on an item go back in their owners' boxes when it's taken out, unticked, made a rail pass or price lock, or moved in or out of the Emporium or given different regions. `kind` can only change between `physical` and `digital` (`422` otherwise).

### Orders

```ts
interface AdminOrder extends Order {
  user: AdminUser;
  notes: string | null; // admin notes
}
```

**`GET /api/admin/orders?status=pending`** → `200 AdminOrder[]`, oldest first. `status` is optional.

**`PATCH /api/admin/orders/{id}`** with `{"status": "fulfilled" | "cancelled", "notes": "shipped 11/10"}` → `200 Order`. Only pending orders can change (`409` otherwise). Cancelling refunds the stamps, puts the item back in stock, and puts a discount stamp the order used back in its owner's box. Orders can also be fulfilled by ticking **Fulfilled** in the Shop Orders table in Airtable (see INTERNALS.md, "Airtable sync").

### Activity

**`GET /api/admin/activity?days=30&min_minutes=0`** → `200`:

```ts
interface Activity {
  days: {
    day: string;                 // "2026-11-06", a UTC day; the last one is today
    active_participants: number; // participants whose projects got at least min_minutes between them
    active_projects: number;     // projects with any time, participants' only
    seconds: number;             // participants' total project time
    visitors: number;            // participants who made a signed-in request
    sign_ups: number;            // participants who signed up
    participants: number;        // participants signed up by the end of the day
    shipped_seconds: number;     // hours participants shipped, whatever became of them
  }[];
  range: {                       // each participant counted once over all the days returned
    visitors: number;            // used the platform on at least one of them
    active_participants: number; // active (min_minutes) on at least one of them
  };
  // How far participants have got, all time: how many ever reached each
  // step. keys: signed_up, made_project, linked_hackatime, logged_time,
  // shipped, approved (a ship signed off), reached_goal (60 approved hours),
  // rail_pass (an order for it, not cancelled).
  people: { key: string; label: string; people: number }[];
  // Where every hour participants logged has gone, all time (not just these
  // days), as a Sankey like Stardance's hour funnel: columns left to right,
  // links carrying hours and ships. kind is kept (flows on), held (waiting on
  // someone) or lost. A soft-rejected ship that was shipped again is left
  // out: the newer ship claims its hours. Partial nodes (cut, added) move
  // hours but not ships; their ships is how many they affect.
  hours: {
    nodes: { key: string; label: string; note: string; column: number; kind: 'kept' | 'held' | 'lost';
      seconds: number; ships: number; partial: boolean }[];
    // keys: logged, shipped, not_shipped, signed_off, review, fraud, hq, soft_rejected,
    // hard_rejected, added, approved, cut, unified, waiting_unified
    links: { source: string; target: string; seconds: number; ships: number }[];
  };
  min_minutes: number;
  updated_at: string | null; // when the poller last recorded anything
}
```

Project numbers count Hackatime time on the Hackatime projects linked to a project, recorded per UTC day by the activity poller. Visitors are recorded on each person's first signed-in request of the UTC day (see INTERNALS.md, "Activity"). `min_minutes` only affects the project numbers. Reviewers and admins aren't counted, and nor is time on Hackatime projects nobody has linked. `days` is 1 to 366 (default 30) and doesn't go back before Hackatime time starts counting; `min_minutes` is 0 to 1440 (default 0, any time). `422` for anything else.

## Placed stamps

Special stamps leave the owner's **stamp box** by being stuck on one of their projects. Once on a project they stay there for good: the owner can move them around that project, but can't take them off or move them to another project. (Deleting a never-shipped project puts its stamps back in the box.)

```ts
interface PlacedStamp {
  id: number;
  type: SpecialStampType;
  x: number;        // 0-1 across the project's stamp board (its screenshot card)
  y: number;        // 0-1 down it
  rotation: number; // degrees, set when it's stuck on
  submission_id: number | null; // the ship an Express stamp gave priority to
  placed_at: string;
}
```

`SpecialStamp` (from `GET /api/special-stamps`) also has `project_id: number | null`: null means it's in the stamp box. `GET /api/projects/{id}` returns the project's `stamps: PlacedStamp[]`. Nothing in `PlacedStamp` is private, so it's meant to be shown to anyone viewing the project once project pages are public.

**`POST /api/special-stamps/{id}/placement`** with `{"project_id": 3, "x": 0.4, "y": 0.2, "rotation": -6}` → `200 PlacedStamp`. The first call sticks it on (x and y are clamped to 0-1, rotation to ±45 and only taken then). Later calls with the same `project_id` move it. `404` if it isn't their stamp or project, `409` if it's on another project or was used on a ship before placement existed, `422` for a discount stamp, which goes on shop items instead.

Effects, from when the stamp goes on:
- **priority_review** (Express): the project's ship in review gets priority review; if nothing is in review, the next ship does. One Express per ship.
- **stamp_multiplier** (Golden Spike): every approved ship of the project pays 10% more stamps (rounded), as a separate `bonus` ledger entry and included in `stamps_paid`. More than one spike is still 10%.
- **none**: a collectible; it's only shown on the project.
- **shop_discount** (discount stamps) go on shop items, not projects: see below.

The old `special_stamp_id` on `POST /api/projects/{id}/submissions` still works, but the site now uses placement instead.

## Discount stamps

Special stamps with the `shop_discount` effect go on shop items instead of projects, and only their owner sees them there. One stuck on an item takes 10% off the next time they buy it (`coupon` on the item in `GET /api/shop/items` and `GET /api/emporium/items`), and that order uses it up: its `order_id` is set, and it's never in the box again unless an admin cancels the order. Until it's used it can be peeled off, or moved to another item. They go on anything in their shop or Emporium whose `takes_coupons` is true, one per item, and they stack with the launch sale. On a grant, `coupon` and `price` are for one piece, and buying takes 10% off the whole order, however many pieces.

**`POST /api/special-stamps/{id}/shop-item`** with `{"shop_item_id": 15, "rotation": -6}` → `200 SpecialStamp`. Sticks it on from the box, or moves it from another item; rotation is clamped to ±45. `404` if it isn't their stamp, or the item isn't in their shop (inactive, in the Emporium without access, or not sent to their country), `422` for a stamp that isn't a discount stamp or an item whose `takes_coupons` is false, `409` if it's been used or there's already one on that item.

**`DELETE /api/special-stamps/{id}/shop-item`** → `200 SpecialStamp`, back in the box. `409` if it's been used.

## Community goal

The home page's "Repair Bridge": the in-person event only runs if participants together ship enough hours between launch and the deadline.

**`GET /api/community`** → `200`:

```ts
interface Community {
  seconds: number;      // shipped so far
  goal_seconds: number; // what's needed (500 hours)
  starts_at: string;    // launch: when Hackatime time starts counting
  ends_at: string;      // the deadline, 11:59 PM EST on November 18
}
```

`seconds` is the `new_seconds` of every participant's submission made between `starts_at` and `ends_at`. A ship counts as soon as it's submitted, without waiting for review, and drops out if it's rejected; a reviewer cutting its hours doesn't change it. The goal and deadline are `communityGoal` in `backend/main.go`.

## Departure-date poll

On Home, above the train: which date participants would rather the trip leave on. One vote each; voting again changes it. The dates are `EventDateOptions` in `backend/api/eventpoll.go`. It closes at midnight Eastern at the end of Dec 13, 2026 (`EventPollCloses`): after that, voting and retracting are `409` and Home no longer opens the poll.

**`GET /api/event-poll`** → `200`, and **`PUT /api/event-poll/vote`** `{"choice": "feb-9"}` → `200` with the same body after saving (`422` if `choice` isn't one of the dates):

```ts
interface EventPoll {
  options: { id: string; label: string; votes: number }[]; // "feb-9" "Feb 9th", "feb-16" "Feb 16th"
  mine: string | null; // the id they voted for
  closes_at: string;    // when voting ends
  closed: boolean;      // it has
}
```

## Riders

The landing page's trains carry the team and a few participants who said they'd like to, as their Slack pictures from Cachet. Anyone can ask, signed in or not.

**`GET /api/riders`** → `200 {"slack_ids": string[]}`: up to 8 people who said yes to it (`on_landing_page`) and have an approved ship and a Slack picture of their own (not Slack's default), a different few each time. It's empty until the backend has asked Cachet about everyone, a minute or so after it starts, and new riders show up within 10 minutes (`api/riders.go`).


## Audit log (`/api/superadmin`, superadmins only)

**`GET /api/superadmin/audit-log`** → `200 AuditEvent[]`, newest first, 100 at a time.

| Query | |
|---|---|
| `kind` | Keep only these. Repeat it or separate with commas. Each is a whole kind (`stamps.payout`) or a group, the part before the dot (`stamps`). Unknown ones are `422`, with the list. |
| `user` | A user ID: keep what they did and what happened to them. |
| `before` | An event ID: the next page is `before=` the last ID of this one. |
| `limit` | 1 to 500. |

```ts
interface AuditEvent {
  id: number;
  kind: string;               // below
  at: string;
  actor_id: number | null;    // who did it; null for Sidekick, the server, or (role.changed, order.*) not known
  actor_name: string | null;
  user_id: number | null;     // who it happened to
  user_name: string | null;
  details: object;            // by kind, below
}
```

| Kind | When | `details` |
|---|---|---|
| `request` | Any request to `/api` or `/auth` but `GET`, `HEAD` and `OPTIONS`, whatever its status, by someone signed in or from Sidekick. Other anonymous requests aren't recorded. `user_id` is the route's `{userID}`, if it has one. | `method`, `path`, `route` (`/api/admin/users/{userID}`), `params`, `status`, `ms`, `ip`, `user_agent` (each cut to 512 bytes), and `body` if it's JSON up to 64 KB and the request succeeded (otherwise `body_bytes` and `content_type`). `unrecorded` if some of this person's requests before it weren't recorded, for going over 128 KB of audit log a minute; their bodies are dropped first. Headers aren't kept. |
| `sign_in` | Signing in, through Hack Club Auth or dev mode | `first_time`, `ip`, `user_agent`; `dev` for dev sign-ins, and `role` if one was given |
| `special_stamp.issued` | A special stamp from a box (actor: the opener), an admin (actor: them) or a claim link | `special_stamp_id`, `special_stamp_type_id`, `special_stamp_type`, `rarity`, `source` (`box`, `admin`, `claim`), and for boxes `box_id`, `box_type_id`, `box_type`, `box_milestone` (null if an admin gave the box), `box_granted_by` |
| `special_stamp.used` | Put on a submission | `special_stamp_id`, `special_stamp_type_id`, `special_stamp_type`, `effect`, `submission_id`, `project_id`, `project` |
| `box.granted` | At a milestone (no actor) or from an admin | `box_id`, `box_type_id`, `box_type`, `source` (`milestone`, `admin`), `milestone_id`, `milestone` |
| `stamps.payout`, `stamps.bonus` | Paid for an approved ship (actor: whoever signed it off) | `ledger_id`, `amount`, `balance` (after), `submission_id`, `project`, `approved_seconds` |
| `stamps.purchase`, `stamps.refund` | An order, and its refund | `ledger_id`, `amount`, `balance`, `order_id`, `item` |
| `stamps.adjustment` | An admin's adjustment | `ledger_id`, `amount`, `balance`, `note` |
| `stamps.forfeit`, `stamps.restore` | Tickets a hard reject took back from one ship, and giving them back (actor: whoever did it) | `ledger_id`, `amount`, `balance`, `submission_id`, `project`, `approved_seconds` |
| `role.changed` | Any role change: an admin, a role invite, the superadmin list, dev sign-in | `from`, `to` |
| `order.fulfilled`, `order.cancelled` | An admin, the Airtable sync or a price lock refund | `order_id`, `item`, `price`, `from`, `to` |
| `shop_item.changed` | An admin editing an item (migration 41) | `item_id`, `item`, `changes`: each changed field (`price`, `active`, `regions`, `name`, `emporium`, `stipend_cents`, `grant_cents`, `grant_cents_per_hour`, `max_per_user`) as `{from, to}`. Stock isn't watched. |

Names in `details` are as they were then. The log can't be edited or deleted, even from SQL, without dropping its trigger.

## Announcements (`/api/superadmin`, superadmins only)

Admin's Announce tab. Superadmins write Slack announcements and post them to the station channel with the Crossroads Announcements app's bot, under their own Slack name and picture (with Slack's APP tag). The station is **#crossroads-station** when the backend's `PUBLIC_URL` is `https://crossroads.hackclub.com`, and **#xr-station-test** everywhere else (`stationChannel` and `testChannel` in `backend/main.go`), so dev and local builds can't post to the real one. Sending needs `SLACK_BOT_TOKEN`; without it, drafts still work and sending is `503`.

The platform builds the Block Kit blocks (`platform/src/lib/announce/slack.js`); the backend checks them and posts them as they are. Slack turning something down is `502`, with a message that says what to do (invite the app, add a permission, and so on).

```ts
type Announcement = {
  id: number;
  doc: object;          // the editor's own copy, for the platform
  blocks: object[];     // Block Kit, 1 to 50 blocks
  text: string;         // the notification text
  buttons: AnnouncementButton[]; // worked out from blocks whenever it's saved
  pings: boolean;       // the blocks have a broadcast (@channel)
  created_by: number;
  created_at: string;
  updated_at: string;
  posted_by: number | null; // these five are null until it's posted
  posted_at: string | null;
  channel_id: string | null;
  message_ts: string | null;
  permalink: string | null;
  deleted_at: string | null; // deleted from Slack
};

type AnnouncementButton = {
  action_id: string;    // clicks are counted by it
  text: string;
  url?: string;
  special_stamp_type_id?: number; // for a claim link, /claim/{code}
};
```

**`GET /api/superadmin/announcements`** → `200 { channel, slack_problem, public_url, announcements }`. `channel` is `{ id, name, is_private, num_members, is_member }` as Slack says (just `id` if it couldn't be asked). `slack_problem` is why sending won't work right now, for people, or `""`. `public_url` is where buttons to the platform should link. `announcements` are drafts first, then newest first, without their content: `{ id, text, pings, created_by_name, created_at, updated_at, posted_by_name, posted_at, channel_id, permalink, deleted_at, clicks, people }`.

**`POST /api/superadmin/announcements`** with `{ "doc", "blocks", "text" }` → `201 Announcement`, a draft. `422` if there are no blocks or more than 50, `text` isn't 1 to 4,000 characters, `doc` isn't an object, a button has no label or no `action_id`, two buttons share an `action_id`, a link isn't `http(s)`, or a claim link's code isn't any stamp type's.

**`POST /api/superadmin/announcements/test`** with `{ "blocks", "text" }`, checked the same way → `204`, after sending it to your DMs with the app, as it would be posted. Nothing is saved, and clicks on it aren't any announcement's. `422` if your account has no Slack ID.

**`GET /api/superadmin/announcements/{id}`** → `200 Announcement & { engagement }`. `engagement` is null for a draft, and otherwise:

```ts
{
  clicks: number;
  people: number;          // different people who clicked anything
  with_accounts: number;   // of them, how many have a Crossroads account
  signed_up_after: number; // of them, how many made it after their first click
  buttons: (AnnouncementButton & {
    removed: boolean;      // clicked, then edited out
    clicks: number;
    people: number;
    stamp_name?: string;   // for a claim link
    claims?: number;       // of that stamp since posting, through any link
  })[];
  clickers: { slack_id, user_id, name, signed_up_at, first_click, clicks, buttons }[]; // first click first
  reactions: { name: string; count: number }[] | null; // from Slack, as of now
  reactors: number | null; // different people who reacted
  replies: number | null;
  members: number | null;  // in the channel
  slack_problem?: string;  // why those four are null
}
```

**`PATCH /api/superadmin/announcements/{id}`** with `{ "doc", "blocks", "text" }` → `200 Announcement`. Once it's posted, the message in Slack is edited first (`chat.update`), and if Slack says no, nothing changes here. `409` once it's deleted from Slack.

**`DELETE /api/superadmin/announcements/{id}`** → `204` for a draft, gone for good. A posted one is deleted from Slack and kept here with its numbers → `200 Announcement`. `409` if it already was.

**`POST /api/superadmin/announcements/{id}/post`** → `200 Announcement`, posted. Checked again first, since a claim code could have changed. `409` if it's already been posted. The row stays locked while Slack is asked, so two superadmins can't post it twice.

## Slack clicks

### `POST /slack/clicks`

For the Slack bot (`slackbot/`), not the frontend. Not under `/api`, and the public ingress doesn't route to it; the bot calls the backend inside the cluster. Only mounted when `SLACK_CLICKS_SECRET` is set, and needs `Authorization: Bearer <SLACK_CLICKS_SECRET>` (`401` otherwise).

```json
{ "slack_id": "U123", "button": "open_platform", "channel_id": "C123", "message_ts": "1731340000.000100" }
```

`slack_id` and `button` (the button's `action_id`) are required. → `204`, and a row in `slack_clicks`. An announcement's clicks are the rows with its `channel_id` and `message_ts`.
