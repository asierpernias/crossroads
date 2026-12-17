# The Crossroads MCP server and assistant prompts

**Staff only for now.** `auth.ParticipantAssistants` is `false`, so only reviewers and admins can make a token, get a prompt or use the server (`auth.AssistantsAllowed`); `/api/me` says so in `assistants`, and the site hides the prompts and Settings → AI assistants from everyone else. A participant's existing token is refused (`403`) until the switch is on again; it isn't deleted. Turn it on to give participants what's described below.

Anyone can let their own AI assistant (Claude Code, Codex, Cursor, VS Code and others that speak MCP) use Crossroads as them. A participant's can create a project from the repo it's open in, fill in its details, ship it once they say yes, and do what they'd do on the rest of the site; a reviewer's or an admin's can do what their role can, from the review queue to the admin pages. Two pieces:

- **The MCP server** at `POST /api/mcp` (`backend/api/mcp.go`), signed in with an **access token** each person makes in Settings → AI assistants (`backend/api/assistant.go`, `backend/auth/tokens.go`, `platform/src/lib/AssistantSettings.svelte`).
- **Prompts to copy** on the New Project page and the project page's Ship it panel (`platform/src/lib/AssistantPrompt.svelte`), served by `GET /api/assistant-prompts/{name}`. The MCP server offers the same prompts (`prompts/list`, `prompts/get`), so there's one text for both.

## Connecting

Settings → AI assistants makes a token and shows, once, the line to add the server:

```sh
claude mcp add --scope user --transport http crossroads https://crossroads.hackclub.com/api/mcp --header "Authorization: Bearer xr_mcp_…"
codex mcp add crossroads --url https://crossroads.hackclub.com/api/mcp --bearer-token-env-var CROSSROADS_TOKEN
```

VS Code takes `{"servers": {"crossroads": {"type": "http", "url": "…/api/mcp", "headers": {"Authorization": "Bearer xr_mcp_…"}}}}` in `mcp.json`; Cursor and most others the same under `mcpServers`.

It's under `/api` so the ingress, which already sends `/api` to the backend, needs no change.

## Protocol

Streamable HTTP, stateless: one JSON-RPC request per POST, one JSON response, no sessions and no server-sent events (`GET` and `DELETE` are `405`). Protocol versions `2025-11-25`, `2025-06-18` and `2025-03-26`. Methods: `initialize`, `ping`, `tools/list`, `tools/call`, `prompts/list`, `prompts/get`; notifications get `202`. Batches (JSON arrays) are refused, as the protocol dropped them in 2025-06-18.

## Tools

Eight are written by hand, for the project flow the prompts drive and for staff approvals:

| Tool | Scope | What it does |
|---|---|---|
| `whoami` | `projects:read` | Name, role, tickets, tickets per hour, the token's scopes and expiry. Never email or address. |
| `list_hackatime_projects` | `projects:read` | `GET /api/hackatime/projects` |
| `list_projects` | `projects:read` | `GET /api/projects` |
| `get_project` | `projects:read` | `GET /api/projects/{id}`, plus `ship_check` (ready, or what's missing) and its link |
| `create_project` | `projects:write` | `POST /api/projects` |
| `update_project` | `projects:write` | `PATCH /api/projects/{id}` |
| `ship_project` | `projects:ship` | `POST /api/projects/{id}/submissions`, only with `confirmed_by_user: true` |
| `get_assistant_action` | `projects:read` | Whether the person approved a staff action the assistant asked for, and how it went (`assistant_actions.go`) |

The rest, over a hundred, are the API's own routes (`mcp_catalog.go`):

- `go run ./api/mcpgen` (`go generate ./api`) reads the code and writes `mcp_routes_gen.go`: every route `Routes` serves, with a JSON Schema of the body its handler decodes and the query parameters it reads. It type-checks the package, so a body's fields, enums (sqlc's constants) and `optional[T]` come out exactly as `decode` reads them.
- `mcpCatalog` says what each route is: a tool (name, scope, description, whether it needs `confirmed_by_user`, extra notes on arguments), or why it isn't one. `TestMCPCatalogCoversRoutes` fails when a route is added without a decision, and `TestMCPRoutesUpToDate` when the generated file is stale.
- A tool's arguments are the route's path parameters (`{projectID}` is `project_id`), its query parameters and its body's fields. A body that isn't an object (`admin_set_box_drops`) is one argument.

| Prefix | Scopes | Covers |
|---|---|---|
| (none) | `account:read`, `account:write`, `shop:buy`, `projects:*` | Your shop, orders, boxes, stamps, profile, votes, stars, derby pick; buying and opening boxes; recounting a ship |
| `review_` | `review:read`, `review:write` | Queues, ships, stats, pay and invoices, claiming, decisions, comments, reopening, hard reject checks, pre-reviews, templates |
| `admin_` | `admin:read`, `admin:write` | Activity, people, reports, roles, review settings, stamps and boxes, derby, milestones, shop items, orders |
| `admin_` | `admin:payouts` | HCB grants, reviewer pay, invoices, crunch periods: anything that moves money |
| `superadmin_` | `superadmin` | The audit log, Slack announcements, and HCB's settings (which org and how grants are made) |

Not tools: routes other services call with their own secret, the access-token and approval routes, deleting a project (only on the site: it can't be undone), uploads (files, not JSON), the site's own bookkeeping (usage pings, "seen"), and connecting HCB (an OAuth sign-in on HCB's site). Each says why in the catalog.

Every tool, hand-written or not, is a request to the API's own router (`mcpRequest`), signed in as the token's owner. The route's role check (`auth.RequireRole`), its handler's rules (whose project it is, what can change in review, what a reviewer can decide, what a ship needs) and the audit log all apply exactly as when they click the button on the site, in one place. A handler's error comes back as a tool error with the message the site shows.

## Security

- **Tokens only sign anyone in on `/api/mcp`.** `auth.LoadAccessToken` reads the `Authorization` header on that one path and nowhere else. A token reaches the API only through the tools its scopes allow, never by calling a route itself, and never the access-token routes.
- **The session cookie doesn't work on `/api/mcp`.** The middleware replaces whoever the cookie signed in with the token's owner, or nobody (`401`). Otherwise any page a participant visits could act through the server.
- **Stored as hashes.** Tokens are `xr_mcp_` + 26 base32 characters (130 bits, from `crypto/rand`). Only the SHA-256 is kept, like sessions; the list shows the last four characters. The prefix lets secret scanners spot one pasted into a repo.
- **Scopes.** Reading your projects always; everything else is opted into, and writing brings its reading (`auth.ScopeImplies`). `tools/list` only shows what the token may use, and `tools/call` checks again.
- **Staff scopes follow the role.** `review:*` needs reviewer or admin, `admin:*` admin, `superadmin` superadmin (`auth.ScopeAllowed`). Settings only offers what someone's role allows, making a token refuses the rest, and `auth.HasScope` checks the owner's role on every call, so someone who loses a role loses it through their tokens at once. Behind that, each route still has its own `RequireRole`. A token with any staff scope lasts 7 days at most.
- **Personal details stay out.** `mcpRedact` replaces `email`, `address`, `shipping_address`, `phone_number`, `first_name`, `last_name`, `ip`, `user_agent` and the like, wherever they are in an answer (the audit log's bodies included), with "(hidden from assistants)". Anything that looks like an email anywhere else in a tool's text, error messages included, becomes "(email hidden)". `admin_list_users` doesn't search emails for a token, so an assistant can't work one out by guessing. Names and Slack IDs stay; staff work needs them. Participants are teenagers, and their details shouldn't go to an AI provider because a staffer's assistant listed orders.
- **Asking first.** Every tool that spends tickets or money, can't be undone, or acts on other people is annotated destructive and asks first. A participant's (buying, opening a box, shipping) needs `confirmed_by_user: true`.
- **Staff writes are approved on the site.** An assistant sets `confirmed_by_user` itself, so text it reads (a project description, a report's reason, a profile) could talk it into setting it, and a staffer's token can move tickets and money. So every `admin:*` and `superadmin` write, and `review_decide`, doesn't act (`mcpEntry.approve`, a test checks; the one exception is sending an announcement test to your own DMs). It saves the exact request it would make in `assistant_actions` and answers with a link, `/assistant-actions/{id}`. The person opens it, signed in, sees the tool and its arguments, and approves or declines. Only the session cookie works there, never a token, so the assistant can't approve for them. Approving makes the saved request once, as them, through the same router, after checking again that the token is still live and still has the scope and that their role still allows it. The page shows each argument exactly, with line breaks and invisible or direction-changing characters escaped, and who a `user_id` is. The request runs to the end even if they close the tab, and a handler that panics is recorded as failed. Actions expire after 15 minutes, at most 20 wait at once, and the assistant checks how it went with `get_assistant_action`. A reviewer's queue work (claiming, skipping, notes, pre-reviews) doesn't wait: it decides nothing.
- **Expiry and limits.** 1, 7, 30 (default) or 90 days. Five working tokens per person, and 20 made a day, revoked ones included. Revoking takes effect on the next request. `last_used_at` is updated at most once a minute.
- **Shipping needs a yes.** `ship_project` is annotated destructive (clients ask before running it), refuses unless `confirmed_by_user` is `true`, and its description and every prompt tell the assistant to show a summary and wait for the person's yes first.
- **Big answers are cut.** A tool's text stops at 200 KB (on a whole character), with a note to ask for less. A route's answer over 16 MB isn't kept in memory at all.
- **Prompts never contain a token.** Prompts get pasted into chats; they tell the assistant to send the person to Settings if it isn't connected, and never to ask for the token.
- **Abuse limits.** 60 calls a minute per token (burst 20, in memory), request bodies up to 256 KB, a browser `Origin` other than the site is refused (DNS rebinding), unknown `MCP-Protocol-Version` is `400`, and tool arguments with unknown fields are refused.
- **Audit log.** Every tool call is an `assistant` row: the tool, its arguments (up to 16 KB), whether it worked, was an error or was refused, `access_token` (id and name), and the caller's IP and user agent, reads included. Each change a tool makes is also recorded as the API request it made (`API.Audit`, the same `audit.Requests.Record` main.go uses): the route, its parameters, the body, the person it was about, and `access_token`. An approved action's request carries the token that asked and the IP of the person who approved it. The raw call to `/api/mcp` isn't recorded. Headers, so tokens, never are.

- **Visits.** `visits.Record` runs before the token middleware, so an assistant's calls don't count as the person visiting the site.
- **OAuth discovery.** Clients that get a `401` look for `/.well-known/oauth-protected-resource`. The frontend answers that (and `oauth-authorization-server`) with a JSON `404` (`platform/src/routes/.well-known/`), so they show the server's message instead of failing to parse a page.
- **`confirmed_by_user` is a guard rail, not a lock.** The assistant sets it, so text in a repo or a project description could talk one into it. For a participant's own projects and tickets that's acceptable: each power is opt-in per token, clients ask before running a tool marked destructive, and every change is in the audit log with the token that made it. For staff it isn't, which is why their writes are approved on the site.

## Not done yet

- A stolen session can still make a staff token. Asking again (a Slack DM to confirm) when a staff token is made would close that.
- Reviewer pay decisions through `review_decide` are approved like the rest, but the approval page shows the raw arguments, not the ship. Showing the ship there would help.

- OAuth (so clients can connect without copying a token). The server answers `401` with a `Bearer` challenge but has no `/.well-known/oauth-protected-resource`.
- CSV exports through MCP: the `format=csv` parameters are left out, and tools answer JSON.
- Some clients (Cursor) only take about 40 tools. A token with every staff scope has over a hundred; make narrower tokens for those.
- Uploading a screenshot through MCP. Assistants link an image in the repo instead.
