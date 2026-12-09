package core

import (
	"encoding/json"
	"strings"
)

// Database roles.
const (
	RoleAnon          = "anon"
	RoleAuthenticated = "authenticated"
	RoleService       = "service_role"
)

// Principal is who a request acts as: the role and claims of its JWT, S3
// credential or session. RLS policies see the claims.
type Principal struct {
	Role   string
	Sub    string
	Claims json.RawMessage
}

// RequestInfo is the part of the HTTP request RLS policies can see.
type RequestInfo struct {
	Method  string
	Path    string
	Headers map[string]string
}

// Scope is the authorization scope of one request: the principal, what it
// does and the request it came in. Store implementations set it on every
// caller transaction.
type Scope struct {
	Principal Principal
	Operation Operation
	Request   RequestInfo
}

// Claims are the JWT claims gstor reads; the rest pass through to RLS.
type claims struct {
	Role string `json:"role"`
	Sub  string `json:"sub"`
}

// PrincipalFromClaims builds the principal of verified JWT claims. A token
// without a role acts as anon. Roles must be plain SQL identifiers that do
// not name a superuser or a pg_ system role, since the store switches to
// the role with SET LOCAL ROLE.
func PrincipalFromClaims(raw json.RawMessage) (Principal, error) {
	var c claims
	if err := json.Unmarshal(raw, &c); err != nil {
		return Principal{}, InvalidJWT("Invalid JWT payload").Wrap(err)
	}
	if c.Role == "" {
		c.Role = RoleAnon
	}
	if !validRole(c.Role) {
		return Principal{}, AccessDenied("role " + c.Role + " is not allowed")
	}
	return Principal{Role: c.Role, Sub: c.Sub, Claims: raw}, nil
}

func validRole(role string) bool {
	switch role {
	case "postgres", "supabase_admin", "supabase_storage_admin", "none":
		return false
	}
	if len(role) > 63 || strings.HasPrefix(role, "pg_") {
		return false
	}
	for i, r := range role {
		switch {
		case r == '_', r >= 'a' && r <= 'z':
		case i > 0 && (r >= '0' && r <= '9' || r == '$'):
		default:
			return false
		}
	}
	return true
}
