package api

// Working on Crossroads with your own AI assistant: the access tokens it
// connects to the MCP server with (mcp.go), made and revoked in Settings, and
// the prompts people copy from the site (or their assistant gets from the MCP
// server) to have it create a project from the repo it's in, or get one ready
// and ship it.

import (
	"context"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"

	"github.com/scherepi/crossroads-backend/auth"
	"github.com/scherepi/crossroads-backend/db"
	"github.com/scherepi/crossroads-backend/respond"
)

const (
	// maxLiveTokens is how many working tokens one person can have: one per
	// assistant they use, with room to spare.
	maxLiveTokens = 5
	// maxTokensPerDay is how many tokens one person can make in a day,
	// revoked ones included.
	maxTokensPerDay = 20
	// Tokens last 30 days unless their maker picks another of these.
	defaultTokenDays = 30
)

var tokenDays = []int{1, 7, 30, 90}

// assistantsStaffOnly is the answer to a participant who reaches for the MCP
// server, a token or a prompt (auth.AssistantsAllowed).
const assistantsStaffOnly = "AI assistants are only for Crossroads staff for now."

// staffTokenDays is the longest a token with a staff scope (review, admin,
// superadmin) lasts: it can do more, so it should be short-lived.
const staffTokenDays = 7

// allowedScopes are the scopes user can give a token.
func allowedScopes(user *db.User) []string {
	var out []string
	for _, s := range auth.Scopes {
		if auth.ScopeAllowed(user.Role, s) {
			out = append(out, s)
		}
	}
	return out
}

type accessTokenJSON struct {
	ID         int64      `json:"id"`
	Name       string     `json:"name"`
	Hint       string     `json:"hint"` // its last four characters
	Scopes     []string   `json:"scopes"`
	CreatedAt  time.Time  `json:"created_at"`
	ExpiresAt  time.Time  `json:"expires_at"`
	LastUsedAt *time.Time `json:"last_used_at"`
	RevokedAt  *time.Time `json:"revoked_at"`
	Live       bool       `json:"live"` // neither revoked nor expired
}

func toAccessTokenJSON(t db.AccessToken, now time.Time) accessTokenJSON {
	return accessTokenJSON{
		ID: t.ID, Name: t.Name, Hint: t.Hint, Scopes: t.Scopes,
		CreatedAt: t.CreatedAt, ExpiresAt: t.ExpiresAt, LastUsedAt: t.LastUsedAt, RevokedAt: t.RevokedAt,
		Live: t.RevokedAt == nil && t.ExpiresAt.After(now),
	}
}

// listAccessTokens: GET /api/access-tokens. Never the tokens themselves:
// only their hashes are kept.
func (a *API) listAccessTokens(w http.ResponseWriter, r *http.Request) {
	user := auth.User(r.Context())
	tokens, err := a.Queries.ListAccessTokens(r.Context(), user.ID)
	if err != nil {
		respond.ServerError(w, r, err)
		return
	}
	now := time.Now()
	out := []accessTokenJSON{}
	for _, t := range tokens {
		out = append(out, toAccessTokenJSON(t, now))
	}
	respond.JSON(w, http.StatusOK, map[string]any{
		"tokens":  out,
		"mcp_url": a.mcpURL(),
		"scopes":  allowedScopes(user),
		"days":    tokenDays,
		// Tokens with any of these scopes last at most staff_days.
		"staff_days": staffTokenDays,
	})
}

// createAccessToken: POST /api/access-tokens with {"name", "scopes",
// "expires_in_days"}. The answer has the token, the only time it's shown.
// Reading is always included. Only someone signed in on the site can make
// one: tokens don't work here (auth.LoadAccessToken), so a token can't make
// itself a longer-lived or stronger sibling.
func (a *API) createAccessToken(w http.ResponseWriter, r *http.Request) {
	user := auth.User(r.Context())
	if auth.Token(r.Context()) != nil {
		respond.Error(w, http.StatusForbidden, "Access tokens can't make access tokens.")
		return
	}
	if !auth.AssistantsAllowed(user.Role) {
		respond.Error(w, http.StatusForbidden, assistantsStaffOnly)
		return
	}
	var body struct {
		Name          string   `json:"name"`
		Scopes        []string `json:"scopes"`
		ExpiresInDays int      `json:"expires_in_days"`
	}
	if !decode(w, r, &body) {
		return
	}
	name := strings.TrimSpace(body.Name)
	switch {
	case name == "":
		respond.Error(w, http.StatusUnprocessableEntity, "Name the token after the assistant it's for, like \"Claude Code on my laptop\".")
		return
	case utf8.RuneCountInString(name) > 60:
		respond.Error(w, http.StatusUnprocessableEntity, "Keep the name under 60 characters.")
		return
	}
	scopes := []string{auth.ScopeRead}
	add := func(s string) {
		if !slices.Contains(scopes, s) {
			scopes = append(scopes, s)
		}
	}
	for _, s := range body.Scopes {
		switch {
		case !slices.Contains(auth.Scopes, s):
			respond.Error(w, http.StatusUnprocessableEntity, "There's no scope called "+strconv.Quote(s)+".")
			return
		case !auth.ScopeAllowed(user.Role, s):
			respond.Error(w, http.StatusForbidden, "Only people with the role it's for can give a token "+strconv.Quote(s)+".")
			return
		}
		add(s)
		for _, implied := range auth.ScopeImplies[s] {
			add(implied)
		}
	}
	slices.SortFunc(scopes, func(x, y string) int { return slices.Index(auth.Scopes, x) - slices.Index(auth.Scopes, y) })
	days := body.ExpiresInDays
	staff := slices.ContainsFunc(scopes, auth.StaffScope)
	if days == 0 {
		days = defaultTokenDays
		if staff {
			days = staffTokenDays
		}
	}
	switch {
	case !slices.Contains(tokenDays, days):
		respond.Error(w, http.StatusUnprocessableEntity, "Pick how long it lasts: 1, 7, 30 or 90 days.")
		return
	case staff && days > staffTokenDays:
		respond.Error(w, http.StatusUnprocessableEntity, "A token with review or admin scopes can last "+strconv.Itoa(staffTokenDays)+" days at most.")
		return
	}

	tx, err := a.Pool.Begin(r.Context())
	if err != nil {
		respond.ServerError(w, r, err)
		return
	}
	defer tx.Rollback(r.Context())
	q := a.Queries.WithTx(tx)
	// One at a time per person, so two at once can't both squeeze under the cap.
	if _, err := q.LockUser(r.Context(), user.ID); err != nil {
		respond.ServerError(w, r, err)
		return
	}
	live, err := q.CountLiveAccessTokens(r.Context(), user.ID)
	if err != nil {
		respond.ServerError(w, r, err)
		return
	}
	made, err := q.CountAccessTokensMadeSince(r.Context(), db.CountAccessTokensMadeSinceParams{UserID: user.ID, CreatedAt: time.Now().Add(-24 * time.Hour)})
	if err != nil {
		respond.ServerError(w, r, err)
		return
	}
	if made >= maxTokensPerDay {
		respond.Error(w, http.StatusTooManyRequests, "You've made a lot of access tokens today. Try again tomorrow.")
		return
	}
	if live >= maxLiveTokens {
		respond.Error(w, http.StatusConflict, "You already have "+strconv.Itoa(maxLiveTokens)+" access tokens. Revoke one you don't use first.")
		return
	}
	token, hash, hint := auth.NewAccessToken()
	row, err := q.CreateAccessToken(r.Context(), db.CreateAccessTokenParams{
		UserID: user.ID, TokenHash: hash, Hint: hint, Name: name, Scopes: scopes,
		ExpiresAt: time.Now().AddDate(0, 0, days),
	})
	if err != nil {
		respond.ServerError(w, r, err)
		return
	}
	if err := tx.Commit(r.Context()); err != nil {
		respond.ServerError(w, r, err)
		return
	}
	respond.JSON(w, http.StatusCreated, struct {
		accessTokenJSON
		Token  string `json:"token"`
		MCPURL string `json:"mcp_url"`
	}{toAccessTokenJSON(row, time.Now()), token, a.mcpURL()})
}

// revokeAccessToken: DELETE /api/access-tokens/{tokenID}. It stops working at
// once.
func (a *API) revokeAccessToken(w http.ResponseWriter, r *http.Request) {
	user := auth.User(r.Context())
	id, ok := idParam(w, r, "tokenID")
	if !ok {
		return
	}
	n, err := a.Queries.RevokeAccessToken(r.Context(), db.RevokeAccessTokenParams{ID: id, UserID: user.ID})
	if err != nil {
		respond.ServerError(w, r, err)
		return
	}
	if n == 0 {
		respond.Error(w, http.StatusNotFound, "That token doesn't exist, or it's already revoked.")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (a *API) mcpURL() string {
	return strings.TrimSuffix(a.PublicURL, "/") + auth.MCPPath
}

// assistantPromptRoute: GET /api/assistant-prompts/{name}, with ?project=ID
// for ship_project. The text to copy into an assistant, and whether the
// person has a token it could be connected with.
func (a *API) assistantPromptRoute(w http.ResponseWriter, r *http.Request) {
	user := auth.User(r.Context())
	if !auth.AssistantsAllowed(user.Role) {
		respond.Error(w, http.StatusForbidden, assistantsStaffOnly)
		return
	}
	name := chi.URLParam(r, "name")
	i := slices.IndexFunc(assistantPrompts, func(p assistantPrompt) bool { return p.name == name })
	if i < 0 {
		respond.Error(w, http.StatusNotFound, "There's no prompt like that.")
		return
	}
	var projectID int64
	if raw := r.URL.Query().Get("project"); raw != "" {
		id, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || id <= 0 {
			respond.Error(w, http.StatusNotFound, "That project doesn't exist.")
			return
		}
		// Only for their own project, so the prompt never names someone else's.
		if _, err := a.Queries.GetProject(r.Context(), db.GetProjectParams{ID: id, UserID: user.ID}); err != nil {
			respond.Error(w, http.StatusNotFound, "That project doesn't exist.")
			return
		}
		projectID = id
	}
	connected, err := a.hasLiveToken(r.Context(), user.ID)
	if err != nil {
		respond.ServerError(w, r, err)
		return
	}
	respond.JSON(w, http.StatusOK, map[string]any{
		"prompt":    assistantPrompts[i].text(a.PublicURL, projectID),
		"connected": connected,
	})
}

func (a *API) hasLiveToken(ctx context.Context, userID int64) (bool, error) {
	n, err := a.Queries.CountLiveAccessTokens(ctx, userID)
	return n > 0, err
}

// assistantPrompt is a prompt for someone's own assistant, offered both on the
// site (to copy) and by the MCP server (prompts/get).
type assistantPrompt struct {
	name, title, description string
	text                     func(site string, projectID int64) string
}

func (p assistantPrompt) describe() map[string]any {
	d := map[string]any{"name": p.name, "title": p.title, "description": p.description}
	if p.name == "ship_project" {
		d["arguments"] = []map[string]any{{"name": "project_id", "description": "The project to ship. Leave it out to pick one with the person.", "required": false}}
	}
	return d
}

// promptPreamble starts every prompt: what Crossroads is, and how to connect
// when the tools aren't there. It never has a token in it: prompts get pasted
// into chats, and chats get shared.
func promptPreamble(site string) string {
	site = strings.TrimSuffix(site, "/")
	return `You're helping me with Crossroads, Hack Club's program where I build projects, track my coding time with Hackatime, and ship them for review. Approved hours earn tickets toward a train trip across Europe.

Use the Crossroads MCP tools (whoami, list_hackatime_projects, list_projects, get_project, create_project, update_project, ship_project). First call whoami to check you're connected. If you don't have these tools, or they say the token doesn't work, stop and tell me to connect you: on ` + site + `/settings, under "AI assistants", I make an access token and it shows the command to add the server at ` + site + auth.MCPPath + `. Never ask me to paste the token into this chat.

Rules for the whole task:
- Show me what you're about to send and wait for my OK before creating, changing or shipping anything.
- Write plainly and honestly, in my voice. Don't invent features, users or numbers; a reviewer tries the project, and made-up claims get it rejected.
- Every link has to be a public https URL a reviewer can open: no localhost, no private repos.
- If a tool returns an error, show it to me as it is; it's written for me.
`
}

var assistantPrompts = []assistantPrompt{
	{
		name:        "create_project",
		title:       "Create a Crossroads project from this repo",
		description: "Looks at the repo you're in, drafts the project's details with you, and creates it on Crossroads.",
		text: func(site string, _ int64) string {
			return promptPreamble(site) + `
Task: add the project in this repository to Crossroads.

1. Read the repository: the README, package or build files, the main source, the git remote (git remote -v), and any sign of where it's deployed (homepage fields, README links, GitHub Pages, Vercel or Netlify config, releases).
2. Call list_projects. If this project is already there (same repo or name), update that one later instead of making a second.
3. Call list_hackatime_projects and pick the ones that are this project, usually named after this folder or repo. Only pick ones without a project_id, or with this project's. If none clearly fit, ask me.
4. Draft the details:
   - name: short, under 100 characters.
   - category: one of website, webapp, game, cli, api, other; or hardware: true for PCBs, CAD and builds (then no category).
   - description: what it does, who it's for, and what it's built with, in a few short paragraphs.
   - repo_url: the public https URL of the repo (turn an SSH remote into https).
   - demo_url: where a reviewer can try it: the deployed site, a release download, an itch.io page, or a video for hardware. If there isn't one, leave it out and tell me it's needed to ship.
   - screenshot_url: a public https image of the project, like one committed to the repo, linked through raw.githubusercontent.com. If there isn't one, leave it out and tell me it's needed to ship.
   - hackatime_projects: the names from step 3.
5. Show me the draft and ask me to confirm or change it. Then call create_project (or update_project for an existing one).
6. Call get_project and tell me the link to the project and, from ship_check, what's still missing before it can ship. Don't ship it: that's a separate step I'll ask for.
`
		},
	},
	{
		name:        "ship_project",
		title:       "Get a Crossroads project ready and ship it",
		description: "Fills in what's missing, checks the links, drafts notes for the reviewer, and ships once you say yes.",
		text: func(site string, projectID int64) string {
			which := "Call list_projects and ask me which project to ship, unless it's obvious from this repository."
			if projectID > 0 {
				which = "The project is number " + strconv.FormatInt(projectID, 10) + "."
			}
			return promptPreamble(site) + `
Task: get my Crossroads project ready and ship it for review.

1. ` + which + ` Call get_project for it.
2. If ship_check lists missing fields, fill them in from this repository the way a careful maker would (see the tool descriptions), show me, and after my OK call update_project. If it can't ship for another reason, tell me the reason and stop.
3. Check the demo_url and repo_url: the repo should be public, and the demo should be something a reviewer can try without help. If you can't open them, tell me rather than guess.
4. Draft notes_for_reviewers: how to try it (what to click, a test login if it needs one, how to run it if it isn't hosted), and anything unusual. Keep it short. If it was approved before (any ship with status approved), also draft changes: what's new since then, under 500 characters.
5. Show me a summary: the project's name, its links, the new time from unsubmitted_seconds (as hours and minutes), and your notes. Ask me plainly: "Ship it?" Shipping sends it to a human reviewer and can't be undone.
6. Only if I say yes, call ship_project with confirmed_by_user set to true. Then tell me what happens next and give me the project's link.
`
		},
	},
}
