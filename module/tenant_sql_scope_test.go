package module

import (
	"strings"
	"testing"
)

func TestTenantScopedSQLLexicalContract(t *testing.T) {
	for _, tc := range []struct {
		name, query, key, driver, want string
		params                         int
		read                           bool
	}{
		{"postgres_or", "SELECT id FROM forms WHERE active=$1 OR active=$2 ORDER BY id", "tenant_id", "pgx", "SELECT id FROM forms WHERE (active=$1 OR active=$2) AND forms.tenant_id = $3 ORDER BY id", 2, true},
		{"sqlite_repeated_out_of_order", "SELECT id FROM forms WHERE id=$2 OR id=$2 OR id=$1 LIMIT $3", "tenant_id", "sqlite", "SELECT id FROM forms WHERE (id=?2 OR id=?2 OR id=?1) AND forms.tenant_id = ?4 LIMIT ?3", 3, true},
		{"literal_ignored", "SELECT id FROM forms WHERE slug='UNION $9 '' WHERE' OR id=$1", "tenant_id", "sqlite", "SELECT id FROM forms WHERE (slug='UNION $9 '' WHERE' OR id=?1) AND forms.tenant_id = ?2", 1, true},
		{"qualified_alias", "SELECT f.id FROM public.forms AS f WHERE f.id=$1;", "tenant_id", "postgres", "SELECT f.id FROM public.forms AS f WHERE (f.id=$1) AND f.tenant_id = $2", 1, true},
		{"update_returning", "UPDATE forms SET slug=lower($2), active=$1 WHERE id=$3 OR active=$1 RETURNING id", "tenant_id", "sqlite3", "UPDATE forms SET slug=lower(?2), active=?1 WHERE (id=?3 OR active=?1) AND forms.tenant_id = ?4 RETURNING id", 3, false},
		{"qualified_update_alias", "UPDATE public.Forms AS F SET slug=$1 WHERE F.id=$2 RETURNING id", "tenant_id", "pgx", "UPDATE public.Forms AS F SET slug=$1 WHERE (F.id=$2) AND F.tenant_id = $3 RETURNING id", 2, false},
		{"qualified_delete_alias", "DELETE FROM main.Forms AS F WHERE F.id=$1 RETURNING id", "tenant_id", "sqlite", "DELETE FROM main.Forms AS F WHERE (F.id=?1) AND F.tenant_id = ?2 RETURNING id", 1, false},
		{"delete_returning", "DELETE FROM forms RETURNING id", "tenant_id", "pgx", "DELETE FROM forms WHERE forms.tenant_id = $1 RETURNING id", 0, false},
		{"newline", "SELECT id FROM forms\nWHERE id=$1\nORDER BY id", "tenant_id", "pgx", "SELECT id FROM forms WHERE (id=$1) AND forms.tenant_id = $2 ORDER BY id", 1, true},
		{"unsupported_driver", "SELECT id FROM forms", "tenant_id", "unknown", "", 0, true},
		{"invalid_key", "SELECT id FROM forms", "tenant_id OR 1=1", "pgx", "", 0, true},
		{"union", "SELECT id FROM forms UNION SELECT id FROM forms", "tenant_id", "pgx", "", 0, true},
		{"subquery", "SELECT id FROM forms WHERE id IN (SELECT id FROM forms)", "tenant_id", "pgx", "", 0, true},
		{"cte", "WITH f AS (SELECT * FROM forms) SELECT id FROM f", "tenant_id", "pgx", "", 0, true},
		{"join", "SELECT f.id FROM forms f JOIN forms g ON f.id=g.id", "tenant_id", "pgx", "", 0, true},
		{"comma_source", "SELECT f.id FROM forms f, forms g", "tenant_id", "pgx", "", 0, true},
		{"select_into", "SELECT * INTO newforms FROM forms", "tenant_id", "pgx", "", 0, true},
		{"update_from", "UPDATE forms SET slug=$1 FROM other WHERE forms.id=other.id", "tenant_id", "pgx", "", 1, false},
		{"delete_using", "DELETE FROM forms USING other WHERE forms.id=other.id", "tenant_id", "pgx", "", 0, false},
		{"tenant_assignment", "UPDATE forms SET tenant_id=$1 WHERE id=$2", "tenant_id", "pgx", "", 2, false},
		{"tuple_assignment", "UPDATE forms SET (tenant_id,slug)=($1,$2)", "tenant_id", "pgx", "", 2, false},
		{"multi_statement", "SELECT id FROM forms; SELECT id FROM forms", "tenant_id", "pgx", "", 0, true},
		{"comment", "SELECT id FROM forms -- where", "tenant_id", "pgx", "", 0, true},
		{"block_comment", "SELECT id FROM forms /* WHERE */", "tenant_id", "pgx", "", 0, true},
		{"quoted_identifier", "SELECT id FROM \"forms\"", "tenant_id", "pgx", "", 0, true},
		{"dollar_quote", "SELECT id FROM forms WHERE slug=$$foo$$", "tenant_id", "pgx", "", 0, true},
		{"alternate_parameter", "SELECT id FROM forms WHERE id=?", "tenant_id", "sqlite", "", 1, true},
		{"gap", "SELECT id FROM forms WHERE id=$2", "tenant_id", "pgx", "", 2, true},
		{"embedded_parameter", "SELECT id FROM forms WHERE foo$1=1", "tenant_id", "pgx", "", 1, true},
		{"extra", "SELECT id FROM forms WHERE id=$2", "tenant_id", "pgx", "", 1, true},
		{"missing_predicate", "SELECT id FROM forms WHERE ORDER BY id", "tenant_id", "pgx", "", 0, true},
		{"insert", "INSERT INTO forms VALUES ($1,$2)", "tenant_id", "pgx", "", 2, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := tenantScopedSQL(tc.query, tc.key, tc.driver, tc.params, tc.read)
			if tc.want == "" {
				if got != "" || err == nil || !strings.Contains(err.Error(), "tenant-scoped SQL refused") {
					t.Fatal("unsupported SQL did not refuse")
				}
			} else if err != nil || got != tc.want {
				t.Fatalf("expected %q, got %q, err=%v", tc.want, got, err)
			}
		})
	}
}
