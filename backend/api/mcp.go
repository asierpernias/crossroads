package api

// The MCP server at POST /api/mcp: a person's own AI assistant (Claude Code,
// Codex, Cursor and the like) using Crossroads as them. A participant's can
// read their projects, create and fill one in from the repo it's working in,
// ship it once they say so, and do what they'd do on the rest of the site; a
// reviewer's or an admin's can do what their role can (mcp_catalog.go).
//
// It speaks the Model Context Protocol's Streamable HTTP transport, without
// sessions or server-sent events: every message is one POST with one JSON-RPC
// request, and every answer is one JSON response. That's all the tools here
// need, and it keeps the server stateless.
//
// Security, in short (planning/MCP.md has the long version):
//   - Only access tokens sign anyone in here, never the session cookie
//     (auth.LoadAccessToken), and tokens work nowhere else.
//   - Each tool needs a scope its token was given (auth.Scope*), and staff
//     scopes need the role, checked on every call. tools/list only shows the
//     tools a token can use.
//   - Every tool is a request to the API's own routes (mcpRequest), as the
//     token's owner: each route's role check and each handler's rules apply
//     exactly as on the site, in one place.
//   - Anything that spends, can't be undone, or acts on other people needs the
//     person's explicit yes (confirmed_by_user) on top of the client's own
//     approval.
//   - Emails, addresses, IPs and user agents are taken out of every answer
//     (mcpRedact): other people's personal details don't go to an AI
//     provider.
//   - Requests are rate limited per token, bodies are capped, and a browser
//     Origin that isn't the site is refused (DNS rebinding).
//   - Every change a tool makes is in the audit log, as a request by the
//     token's owner that names the token.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/scherepi/crossroads-backend/auth"
	"github.com/scherepi/crossroads-backend/db"
	"github.com/scherepi/crossroads-backend/respond"
)

// The protocol versions this server speaks, newest first. A client asking for
// one gets it; any other gets the newest.
var mcpVersions = []string{"2025-11-25", "2025-06-18", "2025-03-26"}

const (
	mcpMaxBody = 256 << 10 // more than any tool's arguments need
	// mcpRate calls a minute per token, mcpBurst at once after a quiet spell:
	// plenty for an assistant working through a project, too few to hammer
	// Hackatime with.
	mcpRate  = 60
	mcpBurst = 20
)

// JSON-RPC error codes.
const (
	rpcParseError     = -32700
	rpcInvalidRequest = -32600
	rpcMethodNotFound = -32601
	rpcInvalidParams  = -32602
)

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"` // absent for notifications
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

// mcp handles POST /api/mcp. auth.LoadAccessToken has already turned away
// anyone without a working token.
func (a *API) mcp(w http.ResponseWriter, r *http.Request) {
	token := auth.Token(r.Context())
	if token == nil || auth.User(r.Context()) == nil {
		// LoadAccessToken answers these; this is in case it's ever not in front.
		respond.Error(w, http.StatusUnauthorized, "Connect with a Crossroads access token.")
		return
	}
	if !auth.AssistantsAllowed(auth.User(r.Context()).Role) {
		respond.Error(w, http.StatusForbidden, assistantsStaffOnly)
		return
	}
	if origin := r.Header.Get("Origin"); origin != "" && !a.sameSite(origin) {
		respond.Error(w, http.StatusForbidden, "That request came from another site.")
		return
	}
	if v := r.Header.Get("MCP-Protocol-Version"); v != "" && !slices.Contains(mcpVersions, v) {
		respond.Error(w, http.StatusBadRequest, "Unsupported MCP protocol version "+strconv.Quote(v)+".")
		return
	}
	if !a.mcpLimiter.allow(token.ID, time.Now()) {
		w.Header().Set("Retry-After", "10")
		respond.Error(w, http.StatusTooManyRequests, "Too many requests from this access token. Wait a few seconds and try again.")
		return
	}
	if ct := r.Header.Get("Content-Type"); ct != "" && !strings.HasPrefix(strings.ToLower(ct), "application/json") {
		respond.Error(w, http.StatusUnsupportedMediaType, "Send the body as application/json.")
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, mcpMaxBody))
	if err != nil {
		respond.Error(w, http.StatusRequestEntityTooLarge, "That request is too big.")
		return
	}
	var req rpcRequest
	if err := json.Unmarshal(body, &req); err != nil {
		// Batches (a JSON array) were dropped from the protocol in 2025-06-18.
		writeRPC(w, rpcResponse{ID: json.RawMessage("null"), Error: &rpcError{rpcParseError, "Send one JSON-RPC request as a JSON object."}})
		return
	}
	if req.JSONRPC != "2.0" || req.Method == "" {
		writeRPC(w, rpcResponse{ID: orNull(req.ID), Error: &rpcError{rpcInvalidRequest, "Not a JSON-RPC 2.0 request."}})
		return
	}
	// Notifications (and answers to requests we never make) get no reply.
	if len(req.ID) == 0 {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	ctx := context.WithValue(r.Context(), mcpCallerKey{}, mcpCaller{
		remoteAddr: r.RemoteAddr,
		header: http.Header{
			"Cf-Connecting-Ip": r.Header.Values("CF-Connecting-IP"),
			"X-Forwarded-For":  r.Header.Values("X-Forwarded-For"),
			"User-Agent":       r.Header.Values("User-Agent"),
		},
	})
	result, rpcErr := a.mcpDispatch(ctx, req)
	writeRPC(w, rpcResponse{ID: req.ID, Result: result, Error: rpcErr})
}

// mcpNotAllowed answers GET and DELETE /api/mcp: there's no event stream to
// open and no session to end.
func mcpNotAllowed(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Allow", "POST")
	respond.Error(w, http.StatusMethodNotAllowed, "This MCP server only takes POST.")
}

func writeRPC(w http.ResponseWriter, res rpcResponse) {
	res.JSONRPC = "2.0"
	respond.JSON(w, http.StatusOK, res)
}

func orNull(id json.RawMessage) json.RawMessage {
	if len(id) == 0 {
		return json.RawMessage("null")
	}
	return id
}

// sameSite says whether origin is this site's.
func (a *API) sameSite(origin string) bool {
	site, err := url.Parse(a.PublicURL)
	if err != nil || site.Host == "" {
		return false
	}
	o, err := url.Parse(origin)
	return err == nil && strings.EqualFold(o.Scheme, site.Scheme) && strings.EqualFold(o.Host, site.Host)
}

func (a *API) mcpDispatch(ctx context.Context, req rpcRequest) (any, *rpcError) {
	switch req.Method {
	case "initialize":
		var params struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		_ = json.Unmarshal(req.Params, &params)
		version := mcpVersions[0]
		if slices.Contains(mcpVersions, params.ProtocolVersion) {
			version = params.ProtocolVersion
		}
		return map[string]any{
			"protocolVersion": version,
			"capabilities": map[string]any{
				"tools":   map[string]any{"listChanged": false},
				"prompts": map[string]any{"listChanged": false},
			},
			"serverInfo": map[string]any{
				"name":    "crossroads",
				"title":   "Crossroads",
				"version": "1.0.0",
			},
			"instructions": mcpInstructions,
		}, nil
	case "ping":
		return map[string]any{}, nil
	case "tools/list":
		tools := []map[string]any{}
		for _, t := range allMCPTools {
			if auth.HasScope(ctx, t.scope) {
				tools = append(tools, t.describe())
			}
		}
		return map[string]any{"tools": tools}, nil
	case "tools/call":
		var params struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &params); err != nil {
			return nil, &rpcError{rpcInvalidParams, "tools/call needs a name and arguments."}
		}
		i := slices.IndexFunc(allMCPTools, func(t mcpTool) bool { return t.name == params.Name })
		if i < 0 {
			return nil, &rpcError{rpcInvalidParams, "There's no tool called " + strconv.Quote(params.Name) + "."}
		}
		tool := allMCPTools[i]
		args := params.Arguments
		if len(args) == 0 || string(args) == "null" {
			args = json.RawMessage("{}")
		}
		if !auth.HasScope(ctx, tool.scope) {
			a.auditToolCall(ctx, tool.name, args, "refused")
			if auth.ScopeAllowed(auth.User(ctx).Role, tool.scope) {
				return toolError(fmt.Sprintf("This access token can't use %s: it needs the %s scope. Make a token that has it in Settings on the Crossroads site.", tool.name, tool.scope)), nil
			}
			return toolError(fmt.Sprintf("%s is only for people whose role allows %s, and this account's doesn't.", tool.name, tool.scope)), nil
		}
		result := tool.run(ctx, a, args)
		outcome := "ok"
		if result["isError"] == true {
			outcome = "error"
		}
		a.auditToolCall(ctx, tool.name, args, outcome)
		return result, nil
	case "prompts/list":
		prompts := []map[string]any{}
		for _, p := range assistantPrompts {
			prompts = append(prompts, p.describe())
		}
		return map[string]any{"prompts": prompts}, nil
	case "prompts/get":
		var params struct {
			Name      string            `json:"name"`
			Arguments map[string]string `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &params); err != nil {
			return nil, &rpcError{rpcInvalidParams, "prompts/get needs a name."}
		}
		i := slices.IndexFunc(assistantPrompts, func(p assistantPrompt) bool { return p.name == params.Name })
		if i < 0 {
			return nil, &rpcError{rpcInvalidParams, "There's no prompt called " + strconv.Quote(params.Name) + "."}
		}
		p := assistantPrompts[i]
		var projectID int64
		if raw := params.Arguments["project_id"]; raw != "" {
			id, err := strconv.ParseInt(raw, 10, 64)
			if err != nil || id <= 0 {
				return nil, &rpcError{rpcInvalidParams, "project_id has to be a project's number."}
			}
			projectID = id
		}
		return map[string]any{
			"description": p.description,
			"messages": []map[string]any{{
				"role":    "user",
				"content": map[string]any{"type": "text", "text": p.text(a.PublicURL, projectID)},
			}},
		}, nil
	}
	return nil, &rpcError{rpcMethodNotFound, "This server doesn't do " + strconv.Quote(req.Method) + "."}
}

const mcpInstructions = `Crossroads is Hack Club's program where teenagers build projects, track their coding time with Hackatime, and ship projects for review; approved hours earn tickets toward a train trip across Europe. These tools act as the signed-in person: a participant on their own projects and account, and a reviewer or admin with what their role can do on the site. In the data, "stamps" are tickets: a stamps field is a ticket count, and a stamp adjustment changes someone's tickets.

Rules:
- Ask the person before creating or changing anything, and show them what you will send.
- Tools that need confirmed_by_user spend tickets or money, can't be undone, or act on other people. Set it to true only after the person has said yes to exactly that call, in this conversation.
- Never call ship_project until the person has said yes to shipping, after seeing the summary. Shipping sends the project to a human reviewer and it can't be undone.
- Review decisions are the reviewer's. They try each project themselves; you can gather what's on the ship, draft feedback, and record what they decide. Never approve or reject on your own judgment.
- Write descriptions, feedback and notes plainly and honestly. Don't invent features, users or numbers.
- Links must be public https URLs a reviewer can open: no localhost, no private repos.
- Other people's emails, addresses and IPs are hidden from these tools on purpose. Don't try to work around that.
- Error messages from these tools are written for the person: show them as they are.`

// mcpTool is one tool, and how it runs: always one of the site's own handlers.
type mcpTool struct {
	name, title, description string
	scope                    string
	readOnly, destructive    bool
	schema                   map[string]any
	run                      func(ctx context.Context, a *API, args json.RawMessage) map[string]any
}

func (t mcpTool) describe() map[string]any {
	return map[string]any{
		"name":        t.name,
		"title":       t.title,
		"description": t.description,
		"inputSchema": t.schema,
		"annotations": map[string]any{
			"title":           t.title,
			"readOnlyHint":    t.readOnly,
			"destructiveHint": t.destructive,
			"idempotentHint":  t.readOnly,
			"openWorldHint":   false,
		},
	}
}

func objectSchema(properties map[string]any, required ...string) map[string]any {
	s := map[string]any{"type": "object", "properties": properties, "additionalProperties": false}
	if len(required) > 0 {
		s["required"] = required
	}
	return s
}

var projectIDProperty = map[string]any{"type": "integer", "minimum": 1, "description": "The project's id, from list_projects."}

// projectProperties are create_project's and update_project's fields: the
// body of POST and PATCH /api/projects (projectFields).
var projectProperties = map[string]any{
	"name":        map[string]any{"type": "string", "maxLength": 100, "description": "The project's name."},
	"description": map[string]any{"type": "string", "maxLength": 5000, "description": "What it does, who it's for, and what it's built with. Plain and honest, in the maker's voice."},
	"repo_url":    map[string]any{"type": "string", "maxLength": 2048, "description": "The public source code, as an https URL (usually GitHub). \"\" clears it."},
	"demo_url":    map[string]any{"type": "string", "maxLength": 2048, "description": "Where a reviewer can try it: a deployed site, a release to download, an itch.io page, or a video for hardware. An https URL; never localhost. \"\" clears it."},
	"screenshot_url": map[string]any{"type": "string", "maxLength": 2048,
		"description": "A public https link to an image of the project (PNG, JPEG, GIF or WebP), for example one committed to the repo, linked through raw.githubusercontent.com. \"\" clears it."},
	"category": map[string]any{"type": "string", "enum": append(slices.Clone(projectCategories), ""),
		"description": "What kind of software it is. Leave it out for hardware. \"\" clears it."},
	"hardware": map[string]any{"type": "boolean", "description": "True for hardware (PCBs, CAD, builds), which is reviewed separately and has no category."},
	"hackatime_projects": map[string]any{"type": "array", "maxItems": 20, "items": map[string]any{"type": "string", "maxLength": 200},
		"description": "The Hackatime projects whose time counts toward it, by name, from list_hackatime_projects. Replaces the whole list. Each can only count toward one project."},
}

func withProjectID(properties map[string]any) map[string]any {
	out := map[string]any{"project_id": projectIDProperty}
	for k, v := range properties {
		out[k] = v
	}
	return out
}

var mcpTools = []mcpTool{
	{
		name: "whoami", title: "Who am I", scope: auth.ScopeRead, readOnly: true,
		description: "The signed-in person: their name, role, tickets, how many tickets an approved hour pays, and what this access token may do.",
		schema:      objectSchema(map[string]any{}),
		run: func(ctx context.Context, a *API, args json.RawMessage) map[string]any {
			if msg := strictArgs(args, &struct{}{}); msg != "" {
				return toolError(msg)
			}
			user, token := auth.User(ctx), auth.Token(ctx)
			return toolJSON(map[string]any{
				"name":             user.Name,
				"role":             user.Role,
				"tickets":          user.Stamps,
				"tickets_per_hour": a.StampsPerHour,
				"scopes":           token.Scopes,
				"token_expires_at": token.ExpiresAt,
				"site":             a.PublicURL,
			})
		},
	},
	{
		name: "list_hackatime_projects", title: "List Hackatime projects", scope: auth.ScopeRead, readOnly: true,
		description: "The participant's Hackatime projects with the time tracked on each since Crossroads started counting, and the Crossroads project each already counts toward (project_id), if any. Use the names in create_project's and update_project's hackatime_projects.",
		schema:      objectSchema(map[string]any{}),
		run: func(ctx context.Context, a *API, args json.RawMessage) map[string]any {
			if msg := strictArgs(args, &struct{}{}); msg != "" {
				return toolError(msg)
			}
			return a.callRoute(ctx, http.MethodGet, "/api/hackatime/projects", nil)
		},
	},
	{
		name: "list_projects", title: "List projects", scope: auth.ScopeRead, readOnly: true,
		description: "The participant's Crossroads projects, with their details, linked Hackatime projects, approved time, and ships (newest first).",
		schema:      objectSchema(map[string]any{}),
		run: func(ctx context.Context, a *API, args json.RawMessage) map[string]any {
			if msg := strictArgs(args, &struct{}{}); msg != "" {
				return toolError(msg)
			}
			return a.callRoute(ctx, http.MethodGet, "/api/projects", nil)
		},
	},
	{
		name: "get_project", title: "Get a project", scope: auth.ScopeRead, readOnly: true,
		description: "One project, with fresh Hackatime time: unsubmitted_seconds is the new time a ship would send to review. ship_check says whether it can ship now and, if not, what's missing.",
		schema:      objectSchema(map[string]any{"project_id": projectIDProperty}, "project_id"),
		run: func(ctx context.Context, a *API, args json.RawMessage) map[string]any {
			var in struct {
				ProjectID int64 `json:"project_id"`
			}
			if msg := strictArgs(args, &in); msg != "" {
				return toolError(msg)
			}
			status, body, _ := a.mcpRequest(ctx, http.MethodGet, projectPath(in.ProjectID), nil, nil)
			if status >= 400 {
				return toolError(errorMessage(status, body))
			}
			var project projectJSON
			if err := json.Unmarshal(body, &project); err != nil {
				return toolError("Something went wrong on our end.")
			}
			return toolJSON(struct {
				projectJSON
				ShipCheck shipCheck `json:"ship_check"`
				URL       string    `json:"url"`
			}{project, checkShip(project), a.projectURL(project.ID)})
		},
	},
	{
		name: "create_project", title: "Create a project", scope: auth.ScopeWrite,
		description: "Creates a Crossroads project. Only name is needed to create it; shipping later needs a description, repo_url, demo_url, screenshot_url, a category (or hardware) and at least one Hackatime project. Show the person what you'll send and get their OK first.",
		schema:      objectSchema(projectProperties, "name"),
		run: func(ctx context.Context, a *API, args json.RawMessage) map[string]any {
			var in projectFields
			if msg := strictArgs(args, &in); msg != "" {
				return toolError(msg)
			}
			return a.projectTool(ctx, http.MethodPost, "/api/projects", in)
		},
	},
	{
		name: "update_project", title: "Update a project", scope: auth.ScopeWrite,
		description: "Changes a project's details. Fields left out don't change; a link or the category set to \"\" is cleared; hackatime_projects replaces the whole list. A project can't change while it's waiting for review. Show the person the changes and get their OK first.",
		schema:      objectSchema(withProjectID(projectProperties), "project_id"),
		run: func(ctx context.Context, a *API, args json.RawMessage) map[string]any {
			var in struct {
				ProjectID int64 `json:"project_id"`
				projectFields
			}
			if msg := strictArgs(args, &in); msg != "" {
				return toolError(msg)
			}
			return a.projectTool(ctx, http.MethodPatch, projectPath(in.ProjectID), in.projectFields)
		},
	},
	{
		name: "ship_project", title: "Ship a project for review", scope: auth.ScopeShip, destructive: true,
		description: "Ships a project: sends its new Hackatime time to a human reviewer. It can't be undone, and the project can't change until it's reviewed. Only call this after showing the person a summary (the project, its links, the hours from get_project, your notes) and them saying yes in this conversation; then set confirmed_by_user to true.",
		schema: objectSchema(map[string]any{
			"project_id":          projectIDProperty,
			"notes_for_reviewers": map[string]any{"type": "string", "maxLength": 2000, "description": "Optional. Anything that helps the reviewer try it: how to run it, a test login, what to look at."},
			"changes":             map[string]any{"type": "string", "maxLength": 500, "description": "Needed when the project was approved before (a re-ship): what's new since then. Ignored otherwise."},
			"confirmed_by_user":   map[string]any{"type": "boolean", "const": true, "description": "True only once the person has said yes to shipping, in this conversation, after seeing the summary."},
		}, "project_id", "confirmed_by_user"),
		run: func(ctx context.Context, a *API, args json.RawMessage) map[string]any {
			var in struct {
				ProjectID         int64  `json:"project_id"`
				NotesForReviewers string `json:"notes_for_reviewers"`
				Changes           string `json:"changes"`
				ConfirmedByUser   bool   `json:"confirmed_by_user"`
			}
			if msg := strictArgs(args, &in); msg != "" {
				return toolError(msg)
			}
			if !in.ConfirmedByUser {
				return toolError("Not shipped. Show the person what will be shipped and ask them first; call this again with confirmed_by_user set to true only once they've said yes.")
			}
			body := map[string]string{"notes_for_reviewers": in.NotesForReviewers, "changes": in.Changes}
			status, out, _ := a.mcpRequest(ctx, http.MethodPost, projectPath(in.ProjectID)+"/submissions", nil, body)
			if status >= 400 {
				return toolError(errorMessage(status, out))
			}
			var ship submissionJSON
			if err := json.Unmarshal(out, &ship); err != nil {
				return toolError("Something went wrong on our end.")
			}
			return toolJSON(map[string]any{
				"shipped":    true,
				"ship":       ship,
				"url":        a.projectURL(in.ProjectID),
				"next_steps": "A reviewer will try the project and approve its hours. The result shows on the project's page, and in a Slack DM if the person has those on. The project can't be changed until then.",
				"new_time":   hoursText(int(ship.NewSeconds)),
			})
		},
	},
}

// shipCheck is whether a project can ship right now, worked out the way the
// project page does. The ship itself is checked again by the backend.
type shipCheck struct {
	Ready   bool     `json:"ready"`
	Missing []string `json:"missing,omitempty"` // fields to fill in first
	Reason  string   `json:"reason,omitempty"`  // why not, when it's not missing fields
}

func checkShip(p projectJSON) shipCheck {
	var missing []string
	if p.Description == "" {
		missing = append(missing, "description")
	}
	if p.RepoURL == nil {
		missing = append(missing, "repo_url")
	}
	if p.DemoURL == nil {
		missing = append(missing, "demo_url")
	}
	if p.ScreenshotURL == nil {
		missing = append(missing, "screenshot_url")
	}
	if p.Category == nil && !p.Hardware {
		missing = append(missing, "category")
	}
	if len(p.HackatimeProjects) == 0 {
		missing = append(missing, "hackatime_projects")
	}
	switch {
	case len(p.Submissions) > 0 && (p.Submissions[0].Status == "pending" || p.Submissions[0].Status == "final_check"):
		return shipCheck{Reason: "It's already waiting for review."}
	case p.ResubmitBlocked:
		return shipCheck{Reason: "It was rejected and can't be shipped again. The reason is on its last ship; if it's a mistake, an organizer can help in #crossroads-help on Slack."}
	case len(missing) > 0:
		return shipCheck{Missing: missing, Reason: "Fill in the missing fields with update_project first."}
	case p.HackatimeError != "":
		return shipCheck{Reason: p.HackatimeError}
	case p.UnsubmittedSeconds != nil && *p.UnsubmittedSeconds == 0:
		return shipCheck{Reason: "There's no new Hackatime time on it since it was last shipped."}
	}
	return shipCheck{Ready: true}
}

func (a *API) projectURL(id int64) string {
	return strings.TrimSuffix(a.PublicURL, "/") + "/projects/" + strconv.FormatInt(id, 10)
}

// projectTool makes a request that answers with a project, and adds the
// project's link on the site to it.
func (a *API) projectTool(ctx context.Context, method, path string, body any) map[string]any {
	status, out, _ := a.mcpRequest(ctx, method, path, nil, body)
	if status >= 400 {
		return toolError(errorMessage(status, out))
	}
	var project projectJSON
	if err := json.Unmarshal(out, &project); err != nil {
		return toolError("Something went wrong on our end.")
	}
	return toolJSON(struct {
		projectJSON
		URL string `json:"url"`
	}{project, a.projectURL(project.ID)})
}

func projectPath(id int64) string {
	return "/api/projects/" + strconv.FormatInt(id, 10)
}

// strictArgs reads a tool's arguments into v, refusing fields it doesn't have,
// so a typo is an error rather than a silent no-op. It returns a problem to
// show, or "".
func strictArgs(args json.RawMessage, v any) string {
	decoder := json.NewDecoder(bytes.NewReader(args))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(v); err != nil {
		return "Those arguments don't fit this tool: " + err.Error()
	}
	return ""
}

// callRoute makes a request to the API and turns its answer into a tool
// result.
func (a *API) callRoute(ctx context.Context, method, path string, query url.Values) map[string]any {
	status, out, contentType := a.mcpRequest(ctx, method, path, query, nil)
	return toolOutput(status, out, contentType)
}

type mcpCallerKey struct{}

// mcpCaller is where a call to the MCP server came from, for the audit log
// rows of the requests its tools make.
type mcpCaller struct {
	remoteAddr string
	header     http.Header
}

// mcpRouter is the API's routes under /api, as main.go mounts them, with the
// audit log in front: what the tools make their requests to.
func (a *API) mcpRouter() http.Handler {
	a.mcpRouterOnce.Do(func() {
		r := chi.NewRouter()
		if a.Audit != nil {
			r.Use(a.Audit)
		}
		r.Mount("/api", a.Routes())
		a.mcpRouterH = r
	})
	return a.mcpRouterH
}

// mcpRequest makes a request to the API's own routes, as whoever ctx has
// signed in (the token's owner), and returns its status, body and content
// type. It's how every tool does what it does: the route's role check, its
// handler's rules and the audit log all apply as when they use the site.
// body is marshalled to JSON unless it's already json.RawMessage.
func (a *API) mcpRequest(ctx context.Context, method, path string, query url.Values, body any) (int, []byte, string) {
	if !strings.HasPrefix(path, "/api/") || path == auth.MCPPath {
		return http.StatusInternalServerError, nil, ""
	}
	var reader io.Reader = http.NoBody
	if body != nil {
		b, ok := body.(json.RawMessage)
		if !ok {
			var err error
			if b, err = json.Marshal(body); err != nil {
				return http.StatusInternalServerError, nil, ""
			}
		}
		reader = bytes.NewReader(b)
	}
	target := path
	if len(query) > 0 {
		target += "?" + query.Encode()
	}
	// A fresh request, not the one to /api/mcp: chi would route it with that
	// one's route context.
	ctx = context.WithValue(ctx, chi.RouteCtxKey, (*chi.Context)(nil))
	req, err := http.NewRequestWithContext(ctx, method, target, reader)
	if err != nil {
		return http.StatusBadRequest, []byte(`{"error":"That isn't a request this server can make."}`), "application/json"
	}
	if caller, ok := ctx.Value(mcpCallerKey{}).(mcpCaller); ok {
		req.RemoteAddr = caller.remoteAddr
		for k, v := range caller.header {
			req.Header[k] = v
		}
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := &recorder{header: http.Header{}}
	if panicked := serveRecovering(a.mcpRouter(), rec, req); panicked {
		return http.StatusInternalServerError, []byte(`{"error":"Something went wrong on our end."}`), "application/json"
	}
	if rec.over {
		return http.StatusInternalServerError, []byte(`{"error":"That answer was too big to pass on. Ask for less, with a shorter date range or a filter."}`), "application/json"
	}
	return cmpStatus(rec.status), rec.body.Bytes(), rec.header.Get("Content-Type")
}

// serveRecovering serves req, saying whether its handler panicked (which
// is logged) rather than letting the panic through: the caller has
// bookkeeping to finish either way.
func serveRecovering(h http.Handler, w http.ResponseWriter, req *http.Request) (panicked bool) {
	defer func() {
		if p := recover(); p != nil {
			log.Printf("panic in a request made for an assistant: %v\n%s", p, debug.Stack())
			panicked = true
		}
	}()
	h.ServeHTTP(w, req)
	return false
}

func cmpStatus(status int) int {
	if status == 0 {
		return http.StatusOK
	}
	return status
}

// recorder is the http.ResponseWriter mcpRequest gives the router.
type recorder struct {
	header http.Header
	status int
	body   bytes.Buffer
	over   bool // it wrote more than maxRecorded, which isn't kept
}

// maxRecorded is the most of an answer mcpRequest keeps in memory. Answers
// to assistants get cut far shorter (mcpMaxOutput); this is so a huge one
// can't take the server's memory first.
const maxRecorded = 16 << 20

func (r *recorder) Header() http.Header { return r.header }
func (r *recorder) Write(b []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	if r.over || r.body.Len()+len(b) > maxRecorded {
		r.over = true
		r.body.Reset()
		return len(b), nil
	}
	return r.body.Write(b)
}
func (r *recorder) WriteHeader(status int) {
	if r.status == 0 {
		r.status = status
	}
}

// errorMessage is the {"error": ...} a handler answered with, which is
// written for people.
func errorMessage(status int, body []byte) string {
	var e struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(body, &e) == nil && e.Error != "" {
		return e.Error
	}
	return fmt.Sprintf("Something went wrong (%d).", status)
}

// mcpMaxOutput is the most text a tool answers with: an assistant can't use
// more, and some of the admin pages' data is big.
const mcpMaxOutput = 200_000

// toolOutput turns a response from the API into a tool result: its error
// message, "ok" for no content, or its JSON with personal details taken out.
func toolOutput(status int, body []byte, contentType string) map[string]any {
	switch {
	case status >= 400:
		return toolError(errorMessage(status, body))
	case len(bytes.TrimSpace(body)) == 0:
		return toolJSON(map[string]any{"ok": true, "status": status})
	}
	var v any
	if !strings.HasPrefix(contentType, "application/json") || json.Unmarshal(body, &v) != nil {
		return toolError("That answered with something other than JSON, which these tools don't pass on.")
	}
	return toolJSON(mcpRedact(v))
}

// mcpRedacted are the fields taken out of every answer, wherever they are:
// other people's personal details (and the person's own) don't go to an AI
// provider. Names and Slack IDs stay, since staff work needs them.
var mcpRedacted = map[string]bool{
	"email": true, "reviewer_email": true, "emails": true,
	"address": true, "shipping_address": true,
	"phone": true, "phone_number": true, "birthday": true,
	"first_name": true, "last_name": true,
	"ip": true, "user_agent": true,
}

const redactedText = "(hidden from assistants)"

func mcpRedact(v any) any {
	switch v := v.(type) {
	case map[string]any:
		for k, inner := range v {
			if mcpRedacted[k] && inner != nil {
				v[k] = redactedText
				continue
			}
			v[k] = mcpRedact(inner)
		}
	case []any:
		for i := range v {
			v[i] = mcpRedact(v[i])
		}
	}
	return v
}

func toolJSON(v any) map[string]any {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return toolError("Something went wrong on our end.")
	}
	// Emails are scrubbed from the strings, not the JSON text: a match
	// next to an escape (\n, \u003c) would break it.
	if bytes.ContainsRune(b, '@') {
		dec := json.NewDecoder(bytes.NewReader(b))
		dec.UseNumber()
		var decoded any
		if dec.Decode(&decoded) == nil {
			if b, err = json.MarshalIndent(scrubStrings(decoded), "", "  "); err != nil {
				return toolError("Something went wrong on our end.")
			}
		}
	}
	text := string(b)
	if len(text) > mcpMaxOutput {
		text = strings.ToValidUTF8(text[:mcpMaxOutput], "") + "\n\n[Cut off here: the answer was too long. Ask for less, with a shorter date range or a filter.]"
	}
	return map[string]any{"content": []map[string]any{{"type": "text", "text": text}}}
}

func toolError(message string) map[string]any {
	return map[string]any{"content": []map[string]any{{"type": "text", "text": scrubEmails(message)}}, "isError": true}
}

// emailPattern is anything that looks like an email address. mcpRedact hides
// the fields that hold them; this catches the rest, in free text (a note, a
// report's reason, an HCB name, an error message).
var emailPattern = regexp.MustCompile(`[A-Za-z0-9._%+\-]+@[A-Za-z0-9\-]+(\.[A-Za-z0-9\-]+)*\.[A-Za-z]{2,}`)

const hiddenEmail = "(email hidden)"

// scrubStrings is v with scrubEmails applied to every string in it, keys
// included.
func scrubStrings(v any) any {
	switch v := v.(type) {
	case string:
		return scrubEmails(v)
	case map[string]any:
		out := make(map[string]any, len(v))
		for k, inner := range v {
			out[scrubEmails(k)] = scrubStrings(inner)
		}
		return out
	case []any:
		for i := range v {
			v[i] = scrubStrings(v[i])
		}
	}
	return v
}

func scrubEmails(text string) string {
	if !strings.Contains(text, "@") {
		return text
	}
	return emailPattern.ReplaceAllString(text, hiddenEmail)
}

// auditToolCall adds an 'assistant' row to the audit log for a tool call:
// the requests a tool makes are recorded too (except reads), but this says
// what the assistant asked for, including what it only looked at and what it
// wasn't allowed to do.
func (a *API) auditToolCall(ctx context.Context, tool string, args json.RawMessage, outcome string) {
	user, token := auth.User(ctx), auth.Token(ctx)
	if user == nil || token == nil {
		return
	}
	details := map[string]any{
		"tool":         tool,
		"outcome":      outcome,
		"access_token": map[string]any{"id": token.ID, "name": token.Name},
	}
	// Decoded and encoded again, so what's stored is JSON Postgres takes:
	// invalid UTF-8 and lone surrogates become U+FFFD. It can't store
	// \u0000 at all.
	details["arguments_bytes"] = len(args)
	if len(args) <= maxAuditedArgs {
		dec := json.NewDecoder(bytes.NewReader(args))
		dec.UseNumber()
		var decoded any
		if dec.Decode(&decoded) == nil {
			if clean, err := json.Marshal(decoded); err == nil && !bytes.Contains(clean, []byte(`\u0000`)) {
				details["arguments"] = json.RawMessage(clean)
				delete(details, "arguments_bytes")
			}
		}
	}
	if caller, ok := ctx.Value(mcpCallerKey{}).(mcpCaller); ok {
		r := &http.Request{RemoteAddr: caller.remoteAddr, Header: caller.header}
		details["ip"] = auth.ClientIP(r)
		details["user_agent"] = r.UserAgent()
	}
	b, err := json.Marshal(details)
	if err == nil {
		err = a.Queries.AddAuditEvent(context.WithoutCancel(ctx), db.AddAuditEventParams{Kind: "assistant", ActorID: &user.ID, Details: b})
	}
	if err != nil {
		log.Printf("recording user %d's call to %q: %v", user.ID, tool, err)
	}
}

// maxAuditedArgs is the most of a tool call's arguments the audit log keeps.
const maxAuditedArgs = 16 << 10

// mcpLimiter is a token bucket per access token. It lives in memory: there's
// one backend, and a restart forgiving everyone is fine.
type mcpLimiter struct {
	mu      sync.Mutex
	buckets map[int64]*mcpBucket
}

type mcpBucket struct {
	left float64
	at   time.Time
}

func (l *mcpLimiter) allow(tokenID int64, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.buckets == nil {
		l.buckets = map[int64]*mcpBucket{}
	}
	// Forget buckets that have filled back up, so the map stays small.
	if len(l.buckets) > 1000 {
		for id, b := range l.buckets {
			if now.Sub(b.at) > time.Minute {
				delete(l.buckets, id)
			}
		}
	}
	b := l.buckets[tokenID]
	if b == nil {
		b = &mcpBucket{left: mcpBurst, at: now}
		l.buckets[tokenID] = b
	}
	b.left = min(mcpBurst, b.left+now.Sub(b.at).Minutes()*mcpRate)
	b.at = now
	if b.left < 1 {
		return false
	}
	b.left--
	return true
}
