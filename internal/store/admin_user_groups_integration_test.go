//go:build integration

package store

import (
	"context"
	"testing"

	"github.com/vidra/vidra-core/internal/store/sqlcgen"
)

func TestAdminUserGroupCountsAndPages(t *testing.T) {
	ctx := context.Background()
	st, err := New(ctx, dsn(t))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	tx, err := st.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	_, err = tx.Exec(ctx, `INSERT INTO users (id,username,email,password_hash,role,is_active,deleted_at,created_at)
		SELECT ('9a2b0000-0000-4000-8000-00000000000'||n)::uuid, 'group_fixture_'||n,
		       n||'@admin-filter.example', '', role, n<3, CASE WHEN n=5 THEN now() END, now()
		FROM (VALUES (1,'admin'), (2,'user'), (3,'moderator'), (4,'user'), (5,'moderator')) u(n,role)`)
	if err != nil {
		t.Fatal(err)
	}
	q := st.Queries().WithTx(tx)
	const search = "@ADMIN-FILTER.EXAMPLE"
	counts, err := q.CountUsersMatching(ctx, search)
	if err != nil || counts != (sqlcgen.CountUsersMatchingRow{All: 5, Staff: 3, Deactivated: 2}) {
		t.Fatalf("counts = %+v, err = %v", counts, err)
	}
	for _, tc := range []struct {
		group  string
		offset int32
		want   string
	}{
		{"", 0, "group_fixture_5"}, {"all", 4, "group_fixture_1"},
		{"staff", 1, "group_fixture_3"}, {"deactivated", 0, "group_fixture_4"},
		{"deactivated", 1, "group_fixture_3"}, {"deactivated", 2, ""},
	} {
		rows, err := q.ListUsers(ctx, sqlcgen.ListUsersParams{Query: search, UserFilter: tc.group, ResultLimit: 1, ResultOffset: tc.offset})
		if err != nil || (tc.want == "" && len(rows) != 0) || (tc.want != "" && (len(rows) != 1 || rows[0].Username != tc.want)) {
			t.Errorf("filter %q offset %d: got %d rows, want %q, err %v", tc.group, tc.offset, len(rows), tc.want, err)
		}
	}
}

// A moderator usually knows an account by the channel they saw, not by its
// login name: the search matches the handle and the name of any channel the
// account owns, once per account however many of its channels match.
func TestAdminUserSearchMatchesOwnedChannels(t *testing.T) {
	ctx := context.Background()
	st, err := New(ctx, dsn(t))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	tx, err := st.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err = tx.Exec(ctx, `INSERT INTO users (id,username,email,password_hash,created_at) VALUES
		('9a2c0000-0000-4000-8000-000000000001','chsearch_owner','owner@chsearch.example','',now()),
		('9a2c0000-0000-4000-8000-000000000002','chsearch_other','other@chsearch.example','',now())`); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `INSERT INTO channels (owner_id,handle,display_name) VALUES
		('9a2c0000-0000-4000-8000-000000000001','qzxpottery_one','Quuxly Kiln Club'),
		('9a2c0000-0000-4000-8000-000000000001','qzxpottery_two','Second Shelf'),
		('9a2c0000-0000-4000-8000-000000000002','unrelated_qq','Something Else')`); err != nil {
		t.Fatal(err)
	}
	q := st.Queries().WithTx(tx)
	for _, search := range []string{"QZXPOTTERY", "quuxly kiln"} {
		rows, err := q.ListUsers(ctx, sqlcgen.ListUsersParams{Query: search, ResultLimit: 10})
		if err != nil || len(rows) != 1 || rows[0].Username != "chsearch_owner" {
			t.Errorf("search %q: got %d rows, err %v; want the owner once", search, len(rows), err)
		}
		counts, err := q.CountUsersMatching(ctx, search)
		if err != nil || counts.All != 1 {
			t.Errorf("search %q: counts = %+v, err %v; want all = 1", search, counts, err)
		}
	}
}
