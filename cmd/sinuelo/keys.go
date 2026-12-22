package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/ErnandesCavalheiro/sinuelo/internal/store"
)

func init() {
	register(&command{name: "key", group: "Admin", args: "create --tenant ID|NAME | list [--tenant ID|NAME] | revoke ID|PREFIX",
		summary: "create, list and revoke API keys",
		help: `These commands talk to the database (SINUELO_DATABASE_URL), not to the API, so
they are for whoever operates the runtime.

  sinuelo key create --tenant acme   another key for an existing tenant, shown once
  sinuelo key list                   id, prefix, tenant, created and revoked
  sinuelo key revoke sk_1a2b3c4      by id or prefix, when it matches a single key

A revoked key is refused from its next request. To rotate a key: create the new
one, move your clients to it, then revoke the old one.`,
		run: keyCmd})
}

func keyCmd(args []string) error {
	u := newUI()
	usageErr := userError{msg: "usage: sinuelo key create|list|revoke", hints: []string{"sinuelo help key"}}
	fs := flags(u, "key")
	tenant := fs.String("tenant", "", "tenant id or name")
	jsonOut := fs.Bool("json", false, "print JSON")
	pos, err := flagsParse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) == 0 {
		return usageErr
	}
	action, rest := pos[0], pos[1:]
	switch {
	case action == "create" && len(rest) == 0 && *tenant != "":
	case action == "list" && len(rest) == 0:
	case action == "revoke" && len(rest) == 1 && *tenant == "":
	default:
		return usageErr
	}

	ctx := context.Background()
	st, err := store.Open(ctx, dbURL())
	if err != nil {
		return dbError(err)
	}
	defer st.Close()

	var t store.Tenant
	if *tenant != "" {
		t, err = st.FindTenant(ctx, *tenant)
		var amb *store.AmbiguousError
		switch {
		case errors.Is(err, store.ErrNotFound):
			return userError{msg: fmt.Sprintf("no tenant %q", *tenant), hints: []string{"create one with `sinuelo tenant create --name NAME`"}}
		case errors.As(err, &amb):
			return userError{msg: fmt.Sprintf("several tenants are named %q; use an id", *tenant), hints: amb.Matches}
		case err != nil:
			return dbError(err)
		}
	}
	printJSON := func(v any) error { return json.NewEncoder(u.out).Encode(v) }

	switch action {
	case "create":
		key, err := st.CreateAPIKey(ctx, t.ID)
		if err != nil {
			return dbError(err)
		}
		if *jsonOut {
			return printJSON(map[string]any{"tenant_id": t.ID, "name": t.Name, "api_key": key})
		}
		u.printf("tenant_id: %s\napi_key:   %s\n", t.ID, key)
		fmt.Fprintln(os.Stderr, u.dim("(store the key now; it is not shown again)"))
	case "list":
		keys, err := st.ListAPIKeys(ctx, t.ID) // t is zero without --tenant: every tenant
		if err != nil {
			return dbError(err)
		}
		if *jsonOut {
			if keys == nil {
				keys = []store.APIKey{}
			}
			return printJSON(keys)
		}
		if len(keys) == 0 {
			u.printf("no API keys\n")
			return nil
		}
		row := "%-36s  %-10s  %-36s  %-20s  %-20s  %s\n"
		u.printf(row, "ID", "PREFIX", "TENANT ID", "CREATED", "REVOKED", "TENANT")
		for _, k := range keys {
			revoked := "-"
			if k.RevokedAt != nil {
				revoked = k.RevokedAt.UTC().Format(time.RFC3339)
			}
			u.printf(row, k.ID, k.Prefix, k.TenantID, k.CreatedAt.UTC().Format(time.RFC3339), revoked, k.TenantName)
		}
	case "revoke":
		k, changed, err := st.RevokeAPIKey(ctx, rest[0])
		var amb *store.AmbiguousError
		switch {
		case errors.Is(err, store.ErrBadKeyRef):
			return userError{msg: err.Error()}
		case errors.Is(err, store.ErrNotFound):
			return userError{msg: "no API key matches", hints: []string{"`sinuelo key list` shows ids and prefixes"}}
		case errors.As(err, &amb):
			return userError{msg: "more than one key matches; use a longer id", hints: amb.Matches}
		case err != nil:
			return dbError(err)
		}
		if *jsonOut {
			return printJSON(k)
		}
		what := "revoked"
		if !changed {
			what = "was already revoked:"
		}
		u.printf("%s %s key %s (%s) of tenant %s\n", u.green("✓"), what, k.ID, k.Prefix, k.TenantName)
	}
	return nil
}
