package store

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// APIKey describes a key. The key itself is not stored, only its hash.
type APIKey struct {
	ID         uuid.UUID  `json:"id"`
	Prefix     string     `json:"prefix"`
	TenantID   uuid.UUID  `json:"tenant_id"`
	TenantName string     `json:"tenant_name"`
	CreatedAt  time.Time  `json:"created_at"`
	RevokedAt  *time.Time `json:"revoked_at"`
}

// AmbiguousError reports a reference that names more than one thing.
type AmbiguousError struct{ Matches []string }

func (e *AmbiguousError) Error() string {
	return fmt.Sprintf("ambiguous: matches %s", strings.Join(e.Matches, ", "))
}

// FindTenant looks a tenant up by id, or by exact name if only one has it.
func (s *Store) FindTenant(ctx context.Context, ref string) (Tenant, error) {
	query := `SELECT id, name, created_at FROM tenants WHERE name = $1 ORDER BY created_at, id LIMIT 10`
	if _, err := uuid.Parse(ref); err == nil {
		query = `SELECT id, name, created_at FROM tenants WHERE id = $1::uuid`
	}
	rows, err := s.Pool.Query(ctx, query, ref)
	if err != nil {
		return Tenant{}, err
	}
	found, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (t Tenant, err error) {
		return t, r.Scan(&t.ID, &t.Name, &t.CreatedAt)
	})
	switch {
	case err != nil:
		return Tenant{}, err
	case len(found) == 0:
		return Tenant{}, ErrNotFound
	case len(found) > 1:
		amb := &AmbiguousError{}
		for _, t := range found {
			amb.Matches = append(amb.Matches, t.ID.String())
		}
		return Tenant{}, amb
	}
	return found[0], nil
}

const keyColumns = `k.id, k.prefix, k.tenant_id, t.name, k.created_at, k.revoked_at
	FROM api_keys k JOIN tenants t ON t.id = k.tenant_id`

func (s *Store) queryKeys(ctx context.Context, where string, args ...any) ([]APIKey, error) {
	rows, err := s.Pool.Query(ctx, `SELECT `+keyColumns+` WHERE `+where+` ORDER BY k.created_at, k.id`, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (k APIKey, err error) {
		return k, r.Scan(&k.ID, &k.Prefix, &k.TenantID, &k.TenantName, &k.CreatedAt, &k.RevokedAt)
	})
}

// ListAPIKeys returns every key, or one tenant's (uuid.Nil means all). It is an
// operator function: the HTTP API must never expose it.
func (s *Store) ListAPIKeys(ctx context.Context, tenantID uuid.UUID) ([]APIKey, error) {
	return s.queryKeys(ctx, `$1::uuid = $2::uuid OR k.tenant_id = $1`, tenantID, uuid.Nil)
}

var (
	keyIDRef     = regexp.MustCompile(`^[0-9a-f][0-9a-f-]{3,35}$`)
	keyPrefixRef = regexp.MustCompile(`^sk_[0-9a-f]{4,7}$`) // at most the stored prefix
)

// ErrBadKeyRef is returned for text that is neither an id nor a prefix, such as
// a whole API key. It does not repeat the text.
var ErrBadKeyRef = errors.New("give a key id, or at least 4 characters of an id or of a prefix (sk_ plus 4 to 7 characters)")

// RevokeAPIKey revokes the single key whose id or prefix starts with ref.
// Revoking a revoked key changes nothing; changed reports which happened.
// Authentication reads revoked_at on every request, so it takes effect at once.
func (s *Store) RevokeAPIKey(ctx context.Context, ref string) (key APIKey, changed bool, err error) {
	var where string
	switch low := strings.ToLower(ref); {
	case keyPrefixRef.MatchString(low):
		where, ref = `starts_with(k.prefix, $1)`, low
	case keyIDRef.MatchString(low):
		where, ref = `starts_with(k.id::text, $1)`, low
	default:
		return APIKey{}, false, ErrBadKeyRef
	}
	found, err := s.queryKeys(ctx, where, ref)
	switch {
	case err != nil:
		return APIKey{}, false, err
	case len(found) == 0:
		return APIKey{}, false, ErrNotFound
	case len(found) > 1:
		amb := &AmbiguousError{}
		for _, k := range found {
			amb.Matches = append(amb.Matches, k.ID.String())
		}
		return APIKey{}, false, amb
	}
	key = found[0]
	tag, err := s.Pool.Exec(ctx, `UPDATE api_keys SET revoked_at = clock_timestamp() WHERE id = $1 AND revoked_at IS NULL`, key.ID)
	if err != nil {
		return APIKey{}, false, err
	}
	found, err = s.queryKeys(ctx, `k.id = $1`, key.ID)
	if err != nil || len(found) != 1 {
		return APIKey{}, false, errors.Join(err, ErrNotFound)
	}
	return found[0], tag.RowsAffected() == 1, nil
}
