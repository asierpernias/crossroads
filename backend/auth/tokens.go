package auth

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log"
	"net/http"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/scherepi/crossroads-backend/db"
	"github.com/scherepi/crossroads-backend/respond"
)

// Access tokens are how someone's own AI assistant uses their account through
// the MCP server (api/mcp.go). Each is made by its owner while signed in, is
// shown to them once, has scopes and an expiry, and can be revoked. They only
// ever sign anyone in on MCPPath, never on the API itself: the MCP server runs
// each tool through the API's own routes, so every route's rules still apply,
// and only the tools its scopes allow (api/mcp_catalog.go).

// MCPPath is the one path an access token signs anyone in on.
const MCPPath = "/api/mcp"

// TokenPrefix starts every access token, so secret scanners and people can
// recognise one that was pasted somewhere it shouldn't be.
const TokenPrefix = "xr_mcp_"

// The scopes a token can have. Reading your own projects is always included;
// everything else is opted into when the token is made.
const (
	ScopeRead  = "projects:read"
	ScopeWrite = "projects:write"
	ScopeShip  = "projects:ship"

	// The rest of a participant's own account: what they have and see
	// (account:read), changing their profile and the like (account:write),
	// and spending tickets and opening boxes (shop:buy).
	ScopeAccountRead  = "account:read"
	ScopeAccountWrite = "account:write"
	ScopeShop         = "shop:buy"

	// Staff scopes, only for people with the role (ScopeAllowed), checked
	// again on every call.
	ScopeReviewRead  = "review:read"
	ScopeReviewWrite = "review:write"
	ScopeAdminRead   = "admin:read"
	ScopeAdminWrite  = "admin:write"
	ScopePayouts     = "admin:payouts" // money: HCB grants and reviewer pay
	ScopeSuperadmin  = "superadmin"
)

// Scopes is every scope, in the order Settings shows them.
var Scopes = []string{
	ScopeRead, ScopeWrite, ScopeShip,
	ScopeAccountRead, ScopeAccountWrite, ScopeShop,
	ScopeReviewRead, ScopeReviewWrite,
	ScopeAdminRead, ScopeAdminWrite, ScopePayouts,
	ScopeSuperadmin,
}

// ScopeImplies is what else each scope needs to be any use, added when a
// token is made: writing needs reading.
var ScopeImplies = map[string][]string{
	ScopeShip:         {ScopeWrite},
	ScopeAccountWrite: {ScopeAccountRead},
	ScopeShop:         {ScopeAccountRead},
	ScopeReviewWrite:  {ScopeReviewRead},
	ScopeAdminWrite:   {ScopeAdminRead},
	ScopePayouts:      {ScopeAdminRead},
}

// StaffScope says whether scope is for staff, which makes a token
// short-lived.
func StaffScope(scope string) bool {
	switch scope {
	case ScopeReviewRead, ScopeReviewWrite, ScopeAdminRead, ScopeAdminWrite, ScopePayouts, ScopeSuperadmin:
		return true
	}
	return false
}

// ParticipantAssistants turns the MCP server, access tokens and the assistant
// prompts on for participants. Off for now: only staff (reviewers and admins)
// have them. Turning it off doesn't delete anyone's tokens; they just stop
// working until it's on again.
var ParticipantAssistants = false

// AssistantsAllowed says whether someone with role can use the MCP server and
// the assistant prompts at all.
func AssistantsAllowed(role db.UserRole) bool {
	return ParticipantAssistants || role == db.UserRoleReviewer || role.IsAdmin()
}

// ScopeAllowed says whether someone with role can use scope: the same roles
// the routes behind it need (api.Routes).
func ScopeAllowed(role db.UserRole, scope string) bool {
	if !AssistantsAllowed(role) {
		return false
	}
	switch scope {
	case ScopeReviewRead, ScopeReviewWrite:
		return role == db.UserRoleReviewer || role.IsAdmin()
	case ScopeAdminRead, ScopeAdminWrite, ScopePayouts:
		return role.IsAdmin()
	case ScopeSuperadmin:
		return role == db.UserRoleSuperadmin
	}
	return slices.Contains(Scopes, scope)
}

// NewAccessToken returns a new token, and the hash and hint to store for it.
// rand.Text is 26 base32 characters, 130 bits: too many to guess, so a fast
// hash is enough.
func NewAccessToken() (token string, hash []byte, hint string) {
	token = TokenPrefix + rand.Text()
	return token, hashToken(token), token[len(token)-4:]
}

type tokenKey struct{}

// Token returns the access token the request was signed in with, or nil if it
// wasn't (it used the session cookie, or nobody is signed in).
func Token(ctx context.Context) *db.AccessToken {
	token, _ := ctx.Value(tokenKey{}).(*db.AccessToken)
	return token
}

// HasScope says whether the request's access token has scope, and its owner
// still has the role it needs: someone who stops being an admin stops being
// one through their tokens at once.
func HasScope(ctx context.Context, scope string) bool {
	token, user := Token(ctx), User(ctx)
	return token != nil && user != nil && slices.Contains(token.Scopes, scope) && ScopeAllowed(user.Role, scope)
}

// LoadAccessToken signs a request to MCPPath in with the access token in its
// Authorization header, in place of anyone the session cookie signed in: the
// MCP server is for assistants, and a cookie there would let any page a
// person visits act through it. A request there without a usable token is
// turned away with 401. Other paths pass through untouched, and their
// Authorization header is never read. It goes after LoadSession and before
// audit.Requests.Record, so the audit log says whose token it was.
func (a *Auth) LoadAccessToken(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != MCPPath {
			next.ServeHTTP(w, r)
			return
		}
		ctx := WithUser(r.Context(), nil)
		scheme, raw, _ := strings.Cut(r.Header.Get("Authorization"), " ")
		raw = strings.TrimSpace(raw)
		if !strings.EqualFold(scheme, "Bearer") || !strings.HasPrefix(raw, TokenPrefix) || len(raw) > 128 {
			unauthorized(w, "", "Connect with a Crossroads access token: make one in Settings on the Crossroads site.")
			return
		}
		row, err := a.Queries.GetAccessTokenUser(ctx, hashToken(raw))
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			unauthorized(w, "invalid_token", "That access token doesn't work: it was revoked, it expired, or it was never right. Make a new one in Settings on the Crossroads site.")
			return
		case err != nil:
			respond.ServerError(w, r, fmt.Errorf("loading access token: %w", err))
			return
		}
		if err := a.Queries.TouchAccessToken(ctx, row.AccessToken.ID); err != nil {
			log.Printf("noting access token %d was used: %v", row.AccessToken.ID, err)
		}
		ctx = WithUser(ctx, &row.User)
		ctx = context.WithValue(ctx, tokenKey{}, &row.AccessToken)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// unauthorized answers 401 with the Bearer challenge MCP clients look for.
// RFC 6750 only names an error when credentials were sent.
func unauthorized(w http.ResponseWriter, errorCode, message string) {
	challenge := `Bearer realm="crossroads"`
	if errorCode != "" {
		challenge += `, error="` + errorCode + `"`
	}
	w.Header().Set("WWW-Authenticate", challenge)
	respond.Error(w, http.StatusUnauthorized, message)
}

// WithToken is ctx as if its request had been signed in with token. It is for
// a request made for an access token after its owner approved it on the site,
// so it is checked and recorded as that token's.
func WithToken(ctx context.Context, token *db.AccessToken) context.Context {
	return context.WithValue(ctx, tokenKey{}, token)
}
