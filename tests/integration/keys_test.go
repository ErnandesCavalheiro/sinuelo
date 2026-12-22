package integration

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/ErnandesCavalheiro/sinuelo/internal/store"
)

func TestAPIKeyLifecycle(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	second, err := st.CreateAPIKey(ctx, e.tenant)
	if err != nil {
		t.Fatal(err)
	}
	keys, err := st.ListAPIKeys(ctx, e.tenant)
	if err != nil || len(keys) != 2 {
		t.Fatalf("keys = %+v, %v", keys, err)
	}
	first, other := keys[0], keys[1]
	if first.Prefix != e.key[:10] || first.TenantID != e.tenant || first.TenantName != t.Name() || first.RevokedAt != nil {
		t.Fatalf("first = %+v", first)
	}
	if all, err := st.ListAPIKeys(ctx, uuid.Nil); err != nil || len(all) < 2 {
		t.Fatalf("all = %d, %v", len(all), err)
	}

	// Refused: a whole key, a too short reference, and a reference to both keys.
	for _, ref := range []string{e.key, "sk_", "abc", "sk_%%%%", "0000000%"} {
		if _, _, err := st.RevokeAPIKey(ctx, ref); !errors.Is(err, store.ErrBadKeyRef) || strings.Contains(err.Error(), e.key) {
			t.Fatalf("%q: %v", ref, err)
		}
	}
	var amb *store.AmbiguousError
	if _, _, err := st.RevokeAPIKey(ctx, first.ID.String()[:4]); !errors.As(err, &amb) {
		t.Fatalf("shared id prefix: %v", err)
	}
	if _, _, err := st.RevokeAPIKey(ctx, uuid.NewString()); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("unknown id: %v", err)
	}
	if code := e.do("GET", "/v1/runs", nil, nil, nil); code != 200 {
		t.Fatalf("nothing should be revoked yet: %d", code)
	}

	// Revoke by key prefix: the next request is refused, the other key works.
	k, changed, err := st.RevokeAPIKey(ctx, first.Prefix)
	if err != nil || !changed || k.ID != first.ID || k.RevokedAt == nil {
		t.Fatalf("revoke = %+v %v %v", k, changed, err)
	}
	if code := e.do("GET", "/v1/runs", nil, nil, nil); code != 401 {
		t.Fatalf("revoked key: %d", code)
	}
	if tid, err := st.Authenticate(ctx, second); err != nil || tid != e.tenant {
		t.Fatalf("other key: %v %v", tid, err)
	}
	again, changed, err := st.RevokeAPIKey(ctx, first.ID.String())
	if err != nil || changed || !again.RevokedAt.Equal(*k.RevokedAt) {
		t.Fatalf("second revoke = %+v %v %v", again, changed, err)
	}

	// Revoke by full id.
	if _, changed, err := st.RevokeAPIKey(ctx, other.ID.String()); err != nil || !changed {
		t.Fatalf("revoke by id: %v %v", changed, err)
	}
	if _, err := st.Authenticate(ctx, second); !errors.Is(err, store.ErrUnauthorized) {
		t.Fatalf("after revoke: %v", err)
	}
}

func TestFindTenant(t *testing.T) {
	ctx := context.Background()
	name := "find-" + uuid.NewString()
	tn, err := st.CreateTenant(ctx, name)
	if err != nil {
		t.Fatal(err)
	}
	for _, ref := range []string{name, tn.ID.String()} {
		if got, err := st.FindTenant(ctx, ref); err != nil || got.ID != tn.ID {
			t.Fatalf("%s: %+v %v", ref, got, err)
		}
	}
	if _, err := st.FindTenant(ctx, "no-such-"+name); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("missing: %v", err)
	}
	if _, err := st.CreateTenant(ctx, name); err != nil {
		t.Fatal(err)
	}
	var amb *store.AmbiguousError
	if _, err := st.FindTenant(ctx, name); !errors.As(err, &amb) || len(amb.Matches) != 2 {
		t.Fatalf("duplicate name: %v", err)
	}
}
