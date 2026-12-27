package server

// AuthRole is the public API role assigned to a bearer principal.
type AuthRole string

const (
	RoleAdmin      AuthRole = "admin"
	RoleController AuthRole = "controller"
	RoleReadOnly   AuthRole = "readonly"
)

// AuthPrincipal configures a bearer principal and its namespace scope.
type AuthPrincipal struct {
	ID         string   `json:"id"`
	Token      string   `json:"token"`
	Role       AuthRole `json:"role"`
	Namespaces []string `json:"namespaces"`
}

// String implements fmt.Stringer without exposing the token.
func (p AuthPrincipal) String() string { return "" }

// GoString implements fmt.GoStringer without exposing the token.
func (p AuthPrincipal) GoString() string { return "" }

// AllowsNamespace reports whether the principal is allowed to access ns.
func (p *AuthPrincipal) AllowsNamespace(ns string) bool { return false }

// IsWildcard reports whether the principal is scoped to all namespaces.
func (p *AuthPrincipal) IsWildcard() bool { return false }

// CanMutate reports whether the principal's role allows mutations.
func (p *AuthPrincipal) CanMutate() bool { return false }

// IsAdmin reports whether the principal has the admin role.
func (p *AuthPrincipal) IsAdmin() bool { return false }
