package server

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/binary"
	"fmt"
	"net/http"
	"strings"
	"sync"

	"github.com/lonegunmanb/sofa/nib/actor/task"
)

// AuthRole is the public API role assigned to a bearer principal.
type AuthRole string

const (
	RoleAdmin      AuthRole = "admin"
	RoleController AuthRole = "controller"
	RoleReadOnly   AuthRole = "readonly"
)

const (
	legacyAPITokenID  = "legacy-api-token"
	devLoopbackID     = "dev-loopback"
	wildcardNamespace = "*"
)

// AuthPrincipal configures a bearer principal and its namespace scope.
type AuthPrincipal struct {
	ID         string   `json:"id"`
	Token      string   `json:"token"`
	Role       AuthRole `json:"role"`
	Namespaces []string `json:"namespaces"`
}

// String implements fmt.Stringer without exposing the token.
func (p AuthPrincipal) String() string {
	return fmt.Sprintf("AuthPrincipal{id=%q role=%q namespaces=%v}", p.ID, p.Role, p.Namespaces)
}

// GoString implements fmt.GoStringer without exposing the token.
func (p AuthPrincipal) GoString() string {
	return fmt.Sprintf("server.AuthPrincipal{ID:%q, Role:%q, Namespaces:%#v}", p.ID, p.Role, p.Namespaces)
}

// AllowsNamespace reports whether the principal is allowed to access ns.
func (p *AuthPrincipal) AllowsNamespace(ns string) bool {
	if p == nil {
		return false
	}
	if p.IsWildcard() {
		return true
	}
	if strings.TrimSpace(ns) == "" {
		return false
	}
	for _, allowed := range p.Namespaces {
		if allowed == ns {
			return true
		}
	}
	return false
}

// IsWildcard reports whether the principal is scoped to all namespaces.
func (p *AuthPrincipal) IsWildcard() bool {
	if p == nil {
		return false
	}
	for _, ns := range p.Namespaces {
		if ns == wildcardNamespace {
			return true
		}
	}
	return false
}

// CanMutate reports whether the principal's role allows mutations.
func (p *AuthPrincipal) CanMutate() bool {
	if p == nil {
		return false
	}
	return p.Role == RoleAdmin || p.Role == RoleController
}

// IsAdmin reports whether the principal has the admin role.
func (p *AuthPrincipal) IsAdmin() bool {
	if p == nil {
		return false
	}
	return p.Role == RoleAdmin
}

type authEntry struct {
	id         string
	tokenHash  [32]byte
	role       AuthRole
	namespaces []string
	wildcard   bool
}

func (e authEntry) principal() *AuthPrincipal {
	return &AuthPrincipal{
		ID:         e.id,
		Role:       e.role,
		Namespaces: append([]string(nil), e.namespaces...),
	}
}

type authRegistry struct {
	entries      []authEntry
	tokenlessDev bool
}

// ValidateAuthPrincipals validates a principal list without constructing a
// registry. Startup and CLI config loading share it so invalid credentials
// fail before any state or actor initialization.
func ValidateAuthPrincipals(principals []AuthPrincipal) error {
	_, err := newAuthRegistry("", principals, false)
	return err
}

// ValidateAuthPrincipalsWithAPIToken validates principals together with the
// legacy api_token so token and synthetic ID collisions fail before any
// dependency is initialized.
func ValidateAuthPrincipalsWithAPIToken(apiToken string, principals []AuthPrincipal) error {
	_, err := newAuthRegistry(apiToken, principals, false)
	return err
}

func newAuthRegistry(apiToken string, principals []AuthPrincipal, devMode bool) (*authRegistry, error) {
	legacyToken := strings.TrimSpace(apiToken)
	hasLegacy := legacyToken != ""
	reg := &authRegistry{}
	seenIDs := make(map[string]struct{}, len(principals)+1)
	seenTokens := make(map[string]struct{}, len(principals)+1)
	for index, p := range principals {
		entry, err := buildAuthEntry(index, p, hasLegacy, seenIDs, seenTokens)
		if err != nil {
			return nil, err
		}
		reg.entries = append(reg.entries, entry)
	}
	if hasLegacy {
		if _, exists := seenTokens[legacyToken]; exists {
			return nil, fmt.Errorf("nib server: auth principal token duplicates the configured api_token")
		}
		reg.entries = append(reg.entries, authEntry{
			id:         legacyAPITokenID,
			tokenHash:  sha256.Sum256([]byte(legacyToken)),
			role:       RoleAdmin,
			namespaces: []string{wildcardNamespace},
			wildcard:   true,
		})
	}
	reg.tokenlessDev = devMode && !hasLegacy && len(principals) == 0
	return reg, nil
}

func buildAuthEntry(
	index int,
	p AuthPrincipal,
	hasLegacy bool,
	seenIDs map[string]struct{},
	seenTokens map[string]struct{},
) (authEntry, error) {
	if err := validatePrincipalIdentity(index, p, hasLegacy, seenIDs, seenTokens); err != nil {
		return authEntry{}, err
	}
	namespaces, wildcard, err := normalizePrincipalNamespaces(index, p.Namespaces)
	if err != nil {
		return authEntry{}, err
	}
	seenIDs[p.ID] = struct{}{}
	seenTokens[p.Token] = struct{}{}
	return authEntry{
		id:         p.ID,
		tokenHash:  sha256.Sum256([]byte(p.Token)),
		role:       p.Role,
		namespaces: namespaces,
		wildcard:   wildcard,
	}, nil
}

func validatePrincipalIdentity(
	index int,
	p AuthPrincipal,
	hasLegacy bool,
	seenIDs map[string]struct{},
	seenTokens map[string]struct{},
) error {
	if err := validateTrimmedNonEmpty(index, "id", p.ID); err != nil {
		return err
	}
	if _, duplicate := seenIDs[p.ID]; duplicate {
		return fmt.Errorf("nib server: auth principal[%d] has a duplicate id", index)
	}
	if hasLegacy && p.ID == legacyAPITokenID {
		return fmt.Errorf("nib server: auth principal[%d] id is reserved when api_token is configured", index)
	}
	if err := validateTrimmedNonEmpty(index, "token", p.Token); err != nil {
		return err
	}
	if _, duplicate := seenTokens[p.Token]; duplicate {
		return fmt.Errorf("nib server: auth principal[%d] has a duplicate token", index)
	}
	switch p.Role {
	case RoleAdmin, RoleController, RoleReadOnly:
	default:
		return fmt.Errorf("nib server: auth principal[%d] has an invalid role", index)
	}
	return nil
}

func validateTrimmedNonEmpty(index int, field, value string) error {
	if strings.TrimSpace(value) == "" {
		return fmt.Errorf("nib server: auth principal[%d] %s must not be empty", index, field)
	}
	if value != strings.TrimSpace(value) {
		return fmt.Errorf("nib server: auth principal[%d] %s must not have surrounding whitespace", index, field)
	}
	return nil
}

func normalizePrincipalNamespaces(index int, raw []string) ([]string, bool, error) {
	if len(raw) == 0 {
		return nil, false, fmt.Errorf("nib server: auth principal[%d] namespaces must not be empty", index)
	}
	namespaces := make([]string, 0, len(raw))
	seen := make(map[string]struct{}, len(raw))
	wildcard := false
	for _, ns := range raw {
		if strings.TrimSpace(ns) == "" {
			return nil, false, fmt.Errorf("nib server: auth principal[%d] namespace must not be empty", index)
		}
		if ns != strings.TrimSpace(ns) {
			return nil, false, fmt.Errorf("nib server: auth principal[%d] namespace must not have surrounding whitespace", index)
		}
		if ns == wildcardNamespace {
			wildcard = true
		}
		if _, duplicate := seen[ns]; duplicate {
			continue
		}
		seen[ns] = struct{}{}
		namespaces = append(namespaces, ns)
	}
	return namespaces, wildcard, nil
}

// authenticateToken scans every registered entry in constant time without an
// early break, preventing length and ordering timing side channels.
func (r *authRegistry) authenticateToken(tok string) (*AuthPrincipal, bool) {
	if r == nil {
		return nil, false
	}
	gotHash := sha256.Sum256([]byte(tok))
	match := -1
	for i := range r.entries {
		equal := subtle.ConstantTimeCompare(gotHash[:], r.entries[i].tokenHash[:]) == 1
		if equal {
			match = i
		}
	}
	if match < 0 {
		return nil, false
	}
	return r.entries[match].principal(), true
}

func (r *authRegistry) authenticateRequest(req *http.Request) (*AuthPrincipal, bool) {
	if r == nil {
		return nil, false
	}
	if r.tokenlessDev {
		return r.devPrincipal(), true
	}
	tok, ok := extractBearerToken(req)
	if !ok {
		return nil, false
	}
	return r.authenticateToken(tok)
}

func (r *authRegistry) devPrincipal() *AuthPrincipal {
	return &AuthPrincipal{
		ID:         devLoopbackID,
		Role:       RoleAdmin,
		Namespaces: []string{wildcardNamespace},
	}
}

func clonePrincipalWithoutToken(p *AuthPrincipal) *AuthPrincipal {
	if p == nil {
		return nil
	}
	return &AuthPrincipal{
		ID:         p.ID,
		Role:       p.Role,
		Namespaces: append([]string(nil), p.Namespaces...),
	}
}

type authPrincipalContextKey struct{}

func withAuthPrincipal(ctx context.Context, p *AuthPrincipal) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, authPrincipalContextKey{}, clonePrincipalWithoutToken(p))
}

func principalFromContext(ctx context.Context) *AuthPrincipal {
	if ctx == nil {
		return nil
	}
	p, _ := ctx.Value(authPrincipalContextKey{}).(*AuthPrincipal)
	return p
}

// requireMutateRole fails closed when the request principal is missing or
// lacks mutation privileges.
func (s *Server) requireMutateRole(w http.ResponseWriter, r *http.Request) bool {
	principal := principalFromContext(r.Context())
	if principal == nil {
		writeAPIError(w, http.StatusUnauthorized, "UNAUTHORIZED", "unauthorized")
		return false
	}
	if !principal.CanMutate() {
		writeAPIError(w, http.StatusForbidden, "FORBIDDEN_ROLE", "principal role cannot mutate resources")
		return false
	}
	return true
}

// requireNamespace fails closed when the request principal is missing or
// cannot access ns.
func (s *Server) requireNamespace(w http.ResponseWriter, r *http.Request, ns string) bool {
	if denial := checkNamespaceAccess(r, ns); denial != nil {
		writeAPIError(w, denial.status, denial.code, denial.message)
		return false
	}
	return true
}

type namespaceAccessDenial struct {
	status  int
	code    string
	message string
}

func checkNamespaceAccess(r *http.Request, ns string) *namespaceAccessDenial {
	principal := principalFromContext(r.Context())
	if principal == nil {
		return &namespaceAccessDenial{
			status:  http.StatusUnauthorized,
			code:    "UNAUTHORIZED",
			message: "unauthorized",
		}
	}
	if !principal.AllowsNamespace(ns) {
		return &namespaceAccessDenial{
			status:  http.StatusForbidden,
			code:    "FORBIDDEN_NAMESPACE",
			message: "principal cannot access the requested namespace",
		}
	}
	return nil
}

// requireTaskSnapshotNamespace authorizes an authoritative task snapshot.
// A missing snapshot returns 404 TASK_NOT_FOUND to scoped principals while
// only wildcard callers may continue with a nil snapshot; a present snapshot
// from an inaccessible namespace returns 403 FORBIDDEN_NAMESPACE.
func (s *Server) requireTaskSnapshotNamespace(w http.ResponseWriter, r *http.Request, snap *task.GetTaskResp) bool {
	principal := principalFromContext(r.Context())
	if principal == nil {
		writeAPIError(w, http.StatusUnauthorized, "UNAUTHORIZED", "unauthorized")
		return false
	}
	if snap == nil {
		if !principal.IsWildcard() {
			writeAPIError(w, http.StatusNotFound, "TASK_NOT_FOUND", "task not found")
			return false
		}
		return true
	}
	return s.requireNamespace(w, r, snap.Spec.Owner.Namespace)
}

// requireGlobalAdmin restricts cluster-wide control writes to wildcard admins.
func (s *Server) requireGlobalAdmin(w http.ResponseWriter, r *http.Request) bool {
	principal := principalFromContext(r.Context())
	if principal == nil {
		writeAPIError(w, http.StatusUnauthorized, "UNAUTHORIZED", "unauthorized")
		return false
	}
	if !principal.IsAdmin() {
		writeAPIError(w, http.StatusForbidden, "FORBIDDEN_ROLE", "principal role cannot modify global control state")
		return false
	}
	if !principal.IsWildcard() {
		writeAPIError(w, http.StatusForbidden, "FORBIDDEN_NAMESPACE", "principal cannot modify global control state")
		return false
	}
	return true
}

// requireClusterAdmin restricts shared-cluster mutations to wildcard admins.
// A missing principal gets 401; every other caller gets 403 FORBIDDEN_ROLE.
func requireClusterAdmin(w http.ResponseWriter, r *http.Request) bool {
	principal := principalFromContext(r.Context())
	if principal == nil {
		writeAPIError(w, http.StatusUnauthorized, "UNAUTHORIZED", "unauthorized")
		return false
	}
	if !principal.IsAdmin() || !principal.IsWildcard() {
		writeAPIError(w, http.StatusForbidden, "FORBIDDEN_ROLE", "cluster admin role required")
		return false
	}
	return true
}

func wildcardAdminPrincipal() *AuthPrincipal {
	return &AuthPrincipal{
		ID:         legacyAPITokenID,
		Role:       RoleAdmin,
		Namespaces: []string{wildcardNamespace},
	}
}

const decisionIDGuardStripes = 64

// decisionIDGuard serializes decision ownership check-and-write operations per
// decision ID so overlapping create/answer requests cannot acquire two owners.
type decisionIDGuard struct {
	stripes [decisionIDGuardStripes]sync.Mutex
}

func (g *decisionIDGuard) lock(id string) func() {
	digest := sha256.Sum256([]byte(id))
	index := binary.BigEndian.Uint64(digest[:8]) % decisionIDGuardStripes
	stripe := &g.stripes[index]
	stripe.Lock()
	return stripe.Unlock
}
