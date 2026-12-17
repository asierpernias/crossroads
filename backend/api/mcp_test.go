package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/scherepi/crossroads-backend/auth"
	"github.com/scherepi/crossroads-backend/db"
)

type createdToken struct {
	ID     int64    `json:"id"`
	Token  string   `json:"token"`
	Scopes []string `json:"scopes"`
	Hint   string   `json:"hint"`
	MCPURL string   `json:"mcp_url"`
	Error  string   `json:"error"`
}

// mcpEnv is env with auth.LoadAccessToken in front, as main.go has it, and
// assistants turned on for participants (auth.ParticipantAssistants), which
// most of these tests are about. TestAssistantsStaffOnly turns them off.
type mcpEnv struct {
	*env
	router http.Handler
}

func newMCPEnv(t *testing.T) *mcpEnv {
	e := newEnv(t)
	auth.ParticipantAssistants = true
	t.Cleanup(func() { auth.ParticipantAssistants = false })
	a := &auth.Auth{Queries: e.queries}
	r := chi.NewRouter()
	r.Use(a.LoadAccessToken)
	r.Mount("/", e.router)
	return &mcpEnv{env: e, router: r}
}

func (e *mcpEnv) newToken(t *testing.T, user *db.User, scopes ...string) string {
	t.Helper()
	var out createdToken
	e.mustCall(t, user, http.StatusCreated, "POST", "/api/access-tokens", map[string]any{"name": "Claude Code", "scopes": scopes}, &out)
	return out.Token
}

type rpcReply struct {
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

// post sends a raw body to /api/mcp. cookieUser stands in for someone the
// session cookie signed in.
func (e *mcpEnv) post(t *testing.T, token string, cookieUser *db.User, body string, headers ...string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest("POST", "/api/mcp", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	if cookieUser != nil {
		req = req.WithContext(auth.WithUser(req.Context(), cookieUser))
	}
	rec := httptest.NewRecorder()
	e.router.ServeHTTP(rec, req)
	return rec
}

func (e *mcpEnv) rpc(t *testing.T, token, method string, params any) rpcReply {
	t.Helper()
	b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	rec := e.post(t, token, nil, string(b))
	if rec.Code != http.StatusOK {
		t.Fatalf("%s: got %d: %s", method, rec.Code, rec.Body.String())
	}
	var reply rpcReply
	if err := json.Unmarshal(rec.Body.Bytes(), &reply); err != nil {
		t.Fatal(err)
	}
	return reply
}

type toolReply struct {
	Content []struct {
		Text string `json:"text"`
	} `json:"content"`
	IsError bool `json:"isError"`
}

// tool calls a tool and returns its text and whether it was an error.
func (e *mcpEnv) tool(t *testing.T, token, name string, args any) (string, bool) {
	t.Helper()
	reply := e.rpc(t, token, "tools/call", map[string]any{"name": name, "arguments": args})
	if reply.Error != nil {
		t.Fatalf("%s: JSON-RPC error %+v", name, reply.Error)
	}
	var out toolReply
	if err := json.Unmarshal(reply.Result, &out); err != nil || len(out.Content) != 1 {
		t.Fatalf("%s: %s", name, reply.Result)
	}
	return out.Content[0].Text, out.IsError
}

func TestAccessTokens(t *testing.T) {
	e := newMCPEnv(t)
	user := e.newUser(t, "UTOKENS")

	var out createdToken
	e.mustCall(t, user, http.StatusCreated, "POST", "/api/access-tokens", map[string]any{"name": " Laptop ", "scopes": []string{"projects:ship"}, "expires_in_days": 7}, &out)
	if !strings.HasPrefix(out.Token, auth.TokenPrefix) || len(out.Token) != len(auth.TokenPrefix)+26 {
		t.Errorf("token %q", out.Token)
	}
	// Reading always, and shipping brings writing with it.
	if strings.Join(out.Scopes, " ") != "projects:read projects:write projects:ship" {
		t.Errorf("scopes %v", out.Scopes)
	}
	if out.Hint != out.Token[len(out.Token)-4:] || out.MCPURL != "https://crossroads.test/api/mcp" {
		t.Errorf("hint %q, url %q", out.Hint, out.MCPURL)
	}
	// Only its hash is kept, and the list never shows it.
	var stored []byte
	if err := e.pool.QueryRow(context.Background(), "select token_hash from access_tokens where id = $1", out.ID).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(stored, []byte(out.Token)) || len(stored) != 32 {
		t.Errorf("stored %d bytes", len(stored))
	}
	var list map[string]json.RawMessage
	e.mustCall(t, user, http.StatusOK, "GET", "/api/access-tokens", nil, &list)
	if strings.Contains(string(list["tokens"]), out.Token) || !strings.Contains(string(list["tokens"]), `"live": true`) && !strings.Contains(string(list["tokens"]), `"live":true`) {
		t.Errorf("list: %s", list["tokens"])
	}

	for _, body := range []map[string]any{
		{"name": ""},
		{"name": strings.Repeat("a", 61)},
		{"name": "x", "scopes": []string{"admin"}},
		{"name": "x", "expires_in_days": 365},
		{"name": "x", "token": "xr_mcp_chosen"},
	} {
		if status := e.call(t, user, "POST", "/api/access-tokens", body, nil); status/100 != 4 {
			t.Errorf("%v: got %d, want 4xx", body, status)
		}
	}

	// Five working tokens at most.
	for range 4 {
		e.newToken(t, user)
	}
	if status := e.call(t, user, "POST", "/api/access-tokens", map[string]any{"name": "sixth"}, nil); status != http.StatusConflict {
		t.Errorf("sixth token: got %d, want 409", status)
	}

	// Revoking stops it working at once, and only its owner can.
	other := e.newUser(t, "UOTHER")
	if status := e.call(t, other, "DELETE", fmt.Sprintf("/api/access-tokens/%d", out.ID), nil, nil); status != http.StatusNotFound {
		t.Errorf("someone else revoking: got %d", status)
	}
	if reply := e.rpc(t, out.Token, "ping", nil); reply.Error != nil {
		t.Fatalf("ping before revoking: %+v", reply.Error)
	}
	e.mustCall(t, user, http.StatusNoContent, "DELETE", fmt.Sprintf("/api/access-tokens/%d", out.ID), nil, nil)
	if rec := e.post(t, out.Token, nil, `{"jsonrpc":"2.0","id":1,"method":"ping"}`); rec.Code != http.StatusUnauthorized {
		t.Errorf("revoked token: got %d", rec.Code)
	}
	e.newToken(t, user) // revoking made room

	// Making and revoking in a loop still runs out after 20 a day.
	looper := e.newUser(t, "ULOOPER")
	got429 := false
	for range 25 {
		var tok createdToken
		status := e.call(t, looper, "POST", "/api/access-tokens", map[string]any{"name": "loop"}, &tok)
		if status == http.StatusTooManyRequests {
			got429 = true
			break
		}
		e.mustCall(t, looper, http.StatusNoContent, "DELETE", fmt.Sprintf("/api/access-tokens/%d", tok.ID), nil, nil)
	}
	if !got429 {
		t.Error("25 tokens made and revoked in a day weren't stopped")
	}

	// Expired ones don't work either.
	expired := e.newToken(t, other)
	if _, err := e.pool.Exec(context.Background(), "update access_tokens set expires_at = now() - interval '1 second' where user_id = $1", other.ID); err != nil {
		t.Fatal(err)
	}
	if rec := e.post(t, expired, nil, `{"jsonrpc":"2.0","id":1,"method":"ping"}`); rec.Code != http.StatusUnauthorized {
		t.Errorf("expired token: got %d", rec.Code)
	}
}

func TestMCPAuth(t *testing.T) {
	e := newMCPEnv(t)
	user := e.newUser(t, "UMCPAUTH")
	token := e.newToken(t, user)
	ping := `{"jsonrpc":"2.0","id":1,"method":"ping"}`

	// No token, a made-up one, or the wrong scheme: 401 with a Bearer challenge.
	for _, tok := range []string{"", auth.TokenPrefix + "AAAAAAAAAAAAAAAAAAAAAAAAAA", "not-a-token"} {
		rec := e.post(t, tok, nil, ping)
		if rec.Code != http.StatusUnauthorized || !strings.HasPrefix(rec.Header().Get("WWW-Authenticate"), "Bearer") {
			t.Errorf("token %q: got %d %q", tok, rec.Code, rec.Header().Get("WWW-Authenticate"))
		}
	}
	// The session cookie doesn't sign anyone in here, so no page they visit
	// can act through it.
	if rec := e.post(t, "", user, ping); rec.Code != http.StatusUnauthorized {
		t.Errorf("cookie only: got %d", rec.Code)
	}
	// And a token doesn't sign anyone in anywhere else.
	req := httptest.NewRequest("GET", "/api/me", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	e.router.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("token on /api/me: got %d", rec.Code)
	}
	// Nor can it make more tokens.
	req = httptest.NewRequest("POST", "/api/access-tokens", strings.NewReader(`{"name":"more"}`))
	req.Header.Set("Authorization", "Bearer "+token)
	rec = httptest.NewRecorder()
	e.router.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("token making a token: got %d", rec.Code)
	}

	// A browser on another site is refused, even with a token.
	if rec := e.post(t, token, nil, ping, "Origin", "https://evil.test"); rec.Code != http.StatusForbidden {
		t.Errorf("foreign origin: got %d", rec.Code)
	}
	if rec := e.post(t, token, nil, ping, "Origin", "https://crossroads.test"); rec.Code != http.StatusOK {
		t.Errorf("own origin: got %d", rec.Code)
	}
	if rec := e.post(t, token, nil, ping, "MCP-Protocol-Version", "1999-01-01"); rec.Code != http.StatusBadRequest {
		t.Errorf("unknown protocol version: got %d", rec.Code)
	}
	// Notifications get 202 and no body; batches and junk are parse errors.
	if rec := e.post(t, token, nil, `{"jsonrpc":"2.0","method":"notifications/initialized"}`); rec.Code != http.StatusAccepted || rec.Body.Len() != 0 {
		t.Errorf("notification: got %d %q", rec.Code, rec.Body.String())
	}
	for _, body := range []string{`[` + ping + `]`, `{`, `{"jsonrpc":"1.0","id":1,"method":"ping"}`} {
		rec := e.post(t, token, nil, body)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"error"`) {
			t.Errorf("%s: got %d %s", body, rec.Code, rec.Body.String())
		}
	}
	if rec := e.post(t, token, nil, `{"jsonrpc":"2.0","id":1,"method":"ping","params":{"x":"`+strings.Repeat("a", 300<<10)+`"}}`); rec.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("huge body: got %d", rec.Code)
	}

	// Rate limited per token.
	limited := e.newToken(t, user)
	got429 := false
	for range 40 {
		if rec := e.post(t, limited, nil, ping); rec.Code == http.StatusTooManyRequests {
			got429 = true
			break
		}
	}
	if !got429 {
		t.Error("40 calls at once weren't rate limited")
	}
}

func TestMCPTools(t *testing.T) {
	e := newMCPEnv(t)
	user := e.newUser(t, "UMCP")
	e.hackatime.set("UMCP", "my-game", 3*3600)
	e.hackatime.set("UMCP", "other", 3600)
	readOnly := e.newToken(t, user)
	writer := e.newToken(t, user, "projects:write")
	shipper := e.newToken(t, user, "projects:ship")

	// initialize agrees on a version and introduces the server.
	var init struct {
		ProtocolVersion string `json:"protocolVersion"`
		ServerInfo      struct {
			Name string `json:"name"`
		} `json:"serverInfo"`
		Instructions string `json:"instructions"`
	}
	reply := e.rpc(t, readOnly, "initialize", map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{}, "clientInfo": map[string]any{"name": "test", "version": "1"}})
	json.Unmarshal(reply.Result, &init)
	if init.ProtocolVersion != "2025-06-18" || init.ServerInfo.Name != "crossroads" || init.Instructions == "" {
		t.Errorf("initialize: %s", reply.Result)
	}
	reply = e.rpc(t, readOnly, "initialize", map[string]any{"protocolVersion": "2099-01-01"})
	json.Unmarshal(reply.Result, &init)
	if init.ProtocolVersion != "2025-11-25" {
		t.Errorf("unknown version: offered %q", init.ProtocolVersion)
	}
	if reply := e.rpc(t, readOnly, "resources/list", nil); reply.Error == nil || reply.Error.Code != -32601 {
		t.Errorf("unknown method: %s", reply.Result)
	}

	// Tokens only see the tools their scopes allow.
	names := func(token string) string {
		var out struct {
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
		}
		json.Unmarshal(e.rpc(t, token, "tools/list", nil).Result, &out)
		var n []string
		for _, tool := range out.Tools {
			n = append(n, tool.Name)
		}
		return strings.Join(n, " ")
	}
	if got := names(readOnly); got != "whoami list_hackatime_projects list_projects get_project get_assistant_action" {
		t.Errorf("read-only tools: %s", got)
	}
	if got := names(shipper); got != "whoami list_hackatime_projects list_projects get_project create_project update_project ship_project get_assistant_action recount_ship" {
		t.Errorf("shipping tools: %s", got)
	}
	if text, isErr := e.tool(t, readOnly, "create_project", map[string]any{"name": "Nope"}); !isErr || !strings.Contains(text, "projects:write") {
		t.Errorf("create with a read-only token: %v %s", isErr, text)
	}

	text, isErr := e.tool(t, readOnly, "whoami", nil)
	if isErr || !strings.Contains(text, `"tickets_per_hour": 10`) || strings.Contains(text, "x@example.com") {
		t.Errorf("whoami: %s", text)
	}
	text, isErr = e.tool(t, readOnly, "list_hackatime_projects", map[string]any{})
	if isErr || !strings.Contains(text, "my-game") {
		t.Errorf("list_hackatime_projects: %s", text)
	}
	if text, isErr := e.tool(t, readOnly, "whoami", map[string]any{"user_id": 1}); !isErr {
		t.Errorf("unknown argument: %s", text)
	}

	// Creating goes through the same rules as the site.
	if text, isErr := e.tool(t, writer, "create_project", map[string]any{"name": "Game", "repo_url": "javascript:alert(1)"}); !isErr || !strings.Contains(text, "http") {
		t.Errorf("bad link: %v %s", isErr, text)
	}
	text, isErr = e.tool(t, writer, "create_project", map[string]any{
		"name": "My Game", "description": "A game.", "category": "game",
		"repo_url": "https://github.com/x/my-game", "hackatime_projects": []string{"my-game"},
	})
	if isErr {
		t.Fatalf("create_project: %s", text)
	}
	var created struct {
		ID  int64  `json:"id"`
		URL string `json:"url"`
	}
	json.Unmarshal([]byte(text), &created)
	if created.URL != fmt.Sprintf("https://crossroads.test/projects/%d", created.ID) {
		t.Errorf("created: %s", text)
	}
	var owner int64
	e.pool.QueryRow(context.Background(), "select user_id from projects where id = $1", created.ID).Scan(&owner)
	if owner != user.ID {
		t.Errorf("project belongs to %d", owner)
	}

	// get_project says what's missing before it can ship.
	text, _ = e.tool(t, readOnly, "get_project", map[string]any{"project_id": created.ID})
	if !strings.Contains(text, `"ready": false`) || !strings.Contains(text, "demo_url") || !strings.Contains(text, "screenshot_url") {
		t.Errorf("ship_check before: %s", text)
	}
	if text, isErr := e.tool(t, writer, "update_project", map[string]any{
		"project_id": created.ID, "demo_url": "https://x.github.io/my-game", "screenshot_url": "https://raw.githubusercontent.com/x/my-game/main/shot.png",
	}); isErr {
		t.Fatalf("update_project: %s", text)
	}
	text, _ = e.tool(t, readOnly, "get_project", map[string]any{"project_id": created.ID})
	if !strings.Contains(text, `"ready": true`) || !strings.Contains(text, `"unsubmitted_seconds": 10800`) {
		t.Errorf("ship_check after: %s", text)
	}

	// Leaving hackatime_projects out keeps them; an empty list clears them.
	scratch, _ := e.tool(t, writer, "create_project", map[string]any{"name": "Scratch", "hackatime_projects": []string{"other"}})
	var sp struct {
		ID int64 `json:"id"`
	}
	json.Unmarshal([]byte(scratch), &sp)
	text, _ = e.tool(t, writer, "update_project", map[string]any{"project_id": sp.ID, "name": "Scratch 2"})
	if !strings.Contains(text, `"other"`) {
		t.Errorf("leaving hackatime_projects out dropped them: %s", text)
	}
	text, _ = e.tool(t, writer, "update_project", map[string]any{"project_id": sp.ID, "hackatime_projects": []string{}})
	if strings.Contains(text, `"other"`) {
		t.Errorf("an empty hackatime_projects didn't clear them: %s", text)
	}

	// Someone else's project is as good as missing.
	stranger := e.newUser(t, "USTRANGER")
	strangerToken := e.newToken(t, stranger, "projects:ship")
	for _, call := range []struct {
		name string
		args map[string]any
	}{
		{"get_project", map[string]any{"project_id": created.ID}},
		{"update_project", map[string]any{"project_id": created.ID, "name": "Mine now"}},
		{"ship_project", map[string]any{"project_id": created.ID, "confirmed_by_user": true}},
	} {
		if text, isErr := e.tool(t, strangerToken, call.name, call.args); !isErr || !strings.Contains(text, "doesn't exist") {
			t.Errorf("stranger %s: %v %s", call.name, isErr, text)
		}
	}

	// Shipping needs the scope and the person's yes.
	if _, isErr := e.tool(t, writer, "ship_project", map[string]any{"project_id": created.ID, "confirmed_by_user": true}); !isErr {
		t.Error("shipped with a write-only token")
	}
	if text, isErr := e.tool(t, shipper, "ship_project", map[string]any{"project_id": created.ID, "confirmed_by_user": false}); !isErr || !strings.Contains(text, "Not shipped") {
		t.Errorf("unconfirmed ship: %s", text)
	}
	text, isErr = e.tool(t, shipper, "ship_project", map[string]any{"project_id": created.ID, "notes_for_reviewers": "Arrow keys.", "confirmed_by_user": true})
	if isErr || !strings.Contains(text, `"shipped": true`) || !strings.Contains(text, `"new_time": "3h"`) {
		t.Fatalf("ship_project: %s", text)
	}
	var status, notes string
	e.pool.QueryRow(context.Background(), "select status, notes_for_reviewers from submissions where project_id = $1", created.ID).Scan(&status, &notes)
	if status != "pending" || notes != "Arrow keys." {
		t.Errorf("submission %q %q", status, notes)
	}
	// In review, it can't change or ship again.
	if text, isErr := e.tool(t, writer, "update_project", map[string]any{"project_id": created.ID, "name": "Renamed"}); !isErr || !strings.Contains(text, "waiting for review") {
		t.Errorf("update in review: %s", text)
	}
	text, _ = e.tool(t, readOnly, "get_project", map[string]any{"project_id": created.ID})
	if !strings.Contains(text, "already waiting for review") {
		t.Errorf("ship_check in review: %s", text)
	}
}

func TestAssistantPrompts(t *testing.T) {
	e := newMCPEnv(t)
	user := e.newUser(t, "UPROMPT")
	var p struct {
		Prompt    string `json:"prompt"`
		Connected bool   `json:"connected"`
	}
	e.mustCall(t, user, http.StatusOK, "GET", "/api/assistant-prompts/create_project", nil, &p)
	if p.Connected || !strings.Contains(p.Prompt, "https://crossroads.test/api/mcp") || !strings.Contains(p.Prompt, "create_project") || strings.Contains(p.Prompt, auth.TokenPrefix) {
		t.Errorf("create prompt: %+v", p)
	}
	token := e.newToken(t, user)

	var created struct {
		ID int64 `json:"id"`
	}
	e.mustCall(t, user, http.StatusCreated, "POST", "/api/projects", map[string]any{"name": "Thing"}, &created)
	e.mustCall(t, user, http.StatusOK, "GET", fmt.Sprintf("/api/assistant-prompts/ship_project?project=%d", created.ID), nil, &p)
	if !p.Connected || !strings.Contains(p.Prompt, fmt.Sprintf("number %d", created.ID)) || strings.Contains(p.Prompt, token) {
		t.Errorf("ship prompt: %+v", p)
	}
	other := e.newUser(t, "UPROMPT2")
	if status := e.call(t, other, "GET", fmt.Sprintf("/api/assistant-prompts/ship_project?project=%d", created.ID), nil, nil); status != http.StatusNotFound {
		t.Errorf("someone else's project: got %d", status)
	}
	if status := e.call(t, user, "GET", "/api/assistant-prompts/nope", nil, nil); status != http.StatusNotFound {
		t.Errorf("unknown prompt: got %d", status)
	}

	// The MCP server offers the same prompts.
	reply := e.rpc(t, token, "prompts/get", map[string]any{"name": "ship_project", "arguments": map[string]string{"project_id": fmt.Sprint(created.ID)}})
	if !strings.Contains(string(reply.Result), fmt.Sprintf("number %d", created.ID)) {
		t.Errorf("prompts/get: %s", reply.Result)
	}
	reply = e.rpc(t, token, "prompts/list", nil)
	if !strings.Contains(string(reply.Result), "create_project") || !strings.Contains(string(reply.Result), "ship_project") {
		t.Errorf("prompts/list: %s", reply.Result)
	}
}

// While auth.ParticipantAssistants is off, participants can't make a token,
// get a prompt or use one they already had; staff still can.
func TestAssistantsStaffOnly(t *testing.T) {
	e := newMCPEnv(t)
	participant := e.newUser(t, "UPARTOFF")
	reviewer := e.newUser(t, "UREVOFF")
	if _, err := e.pool.Exec(context.Background(), "update users set role = 'reviewer' where id = $1", reviewer.ID); err != nil {
		t.Fatal(err)
	}
	reviewer.Role = db.UserRoleReviewer
	old := e.newToken(t, participant, "projects:write")
	auth.ParticipantAssistants = false

	var out createdToken
	e.mustCall(t, participant, http.StatusForbidden, "POST", "/api/access-tokens", map[string]any{"name": "Claude Code"}, &out)
	e.mustCall(t, participant, http.StatusForbidden, "GET", "/api/assistant-prompts/create_project", nil, nil)
	if rec := e.post(t, old, nil, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`); rec.Code != http.StatusForbidden {
		t.Errorf("a participant's old token got %d: %s", rec.Code, rec.Body.String())
	}

	token := e.newToken(t, reviewer, "projects:write")
	if text, isErr := e.tool(t, token, "whoami", map[string]any{}); isErr {
		t.Errorf("reviewer's whoami: %s", text)
	}
	e.mustCall(t, reviewer, http.StatusOK, "GET", "/api/assistant-prompts/create_project", nil, nil)
}
