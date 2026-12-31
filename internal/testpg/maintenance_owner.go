package testpg

import (
	"context"
	"net/url"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// MaintenanceOwner provisions the real database-owner permissions in a disposable
// fixture. The fixture administrator remains the owner of the extensions.
func MaintenanceOwner(t *testing.T, admin *pgx.Conn, adminDSN string) (dsn, dataDir string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	u, err := url.Parse(adminDSN)
	if err != nil {
		t.Fatal(err)
	}
	database := admin.Config().Database
	user := "owner_" + database
	quoted := pgx.Identifier{user}.Sanitize()
	quotedDB := pgx.Identifier{database}.Sanitize()
	const password = "Disposable-maintenance-test-password"
	if err := admin.QueryRow(ctx, "SHOW data_directory").Scan(&dataDir); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec(ctx, "CREATE ROLE "+quoted+" LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE PASSWORD '"+password+"'"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		conn, err := pgx.Connect(ctx, adminDSN)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close(ctx)
		for _, query := range []string{"ALTER DATABASE " + quotedDB + " OWNER TO CURRENT_USER", "DROP OWNED BY " + quoted, "DROP ROLE " + quoted} {
			if _, err := conn.Exec(ctx, query); err != nil {
				t.Error(err)
			}
		}
	})
	for _, query := range []string{
		"ALTER DATABASE " + quotedDB + " OWNER TO " + quoted,
		"ALTER TABLE public.clients OWNER TO " + quoted,
		"GRANT EXECUTE ON FUNCTION pg_catalog.pg_control_system() TO " + quoted,
		`CREATE FUNCTION pg_catalog.xui_maintenance_data_directory() RETURNS text
			LANGUAGE sql STABLE SECURITY DEFINER SET search_path = pg_catalog, pg_temp
			RETURN pg_catalog.current_setting('data_directory')`,
		"REVOKE ALL ON FUNCTION pg_catalog.xui_maintenance_data_directory() FROM PUBLIC",
		"GRANT EXECUTE ON FUNCTION pg_catalog.xui_maintenance_data_directory() TO " + quoted,
	} {
		if _, err := admin.Exec(ctx, query); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := admin.Exec(ctx, "ALTER TABLE IF EXISTS public.settings OWNER TO "+quoted); err != nil {
		t.Fatal(err)
	}
	u.User = url.UserPassword(user, password)
	GrantMaintenanceExtensions(t, admin, user)
	return u.String(), dataDir
}

// GrantMaintenanceExtensions grants only the owner-mode functions and views used by
// the clients-table fixture. Run it after the fixture installs the extensions.
func GrantMaintenanceExtensions(t *testing.T, admin *pgx.Conn, user string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	quoted := pgx.Identifier{user}.Sanitize()
	var repack, pgstattuple bool
	if err := admin.QueryRow(ctx, `SELECT
		EXISTS (SELECT 1 FROM pg_extension WHERE extname = 'pg_repack'),
		EXISTS (SELECT 1 FROM pg_extension WHERE extname = 'pgstattuple')`).Scan(&repack, &pgstattuple); err != nil {
		t.Fatal(err)
	}
	if pgstattuple {
		if _, err := admin.Exec(ctx, "GRANT EXECUTE ON FUNCTION public.pgstattuple_approx(regclass) TO "+quoted); err != nil {
			t.Fatal(err)
		}
	}
	if !repack {
		return
	}
	for _, query := range []string{
		"REVOKE EXECUTE ON ALL FUNCTIONS IN SCHEMA repack FROM PUBLIC",
		"GRANT USAGE, CREATE ON SCHEMA repack TO " + quoted,
		"GRANT SELECT ON repack.tables, repack.primary_keys TO " + quoted,
		`GRANT EXECUTE ON FUNCTION repack.version(), repack.version_sql(), repack.oid2text(oid),
			repack.get_index_columns(oid), repack.get_order_by(oid,oid), repack.create_log_table(oid),
			repack.create_table(oid,name), repack.create_index_type(oid,oid), repack.get_create_index_type(oid,name),
			repack.get_create_trigger(oid,oid), repack.get_enable_trigger(oid), repack.get_assign(oid,text),
			repack.get_compare_pkey(oid,text), repack.get_columns_for_create_as(oid), repack.get_drop_columns(oid,text),
			repack.get_storage_param(oid), repack.get_alter_col_storage(oid), repack.repack_indexdef(oid,oid,name,bool),
			repack.repack_trigger(), repack.conflicted_triggers(oid), repack.disable_autovacuum(regclass),
			repack.repack_apply(cstring,cstring,cstring,cstring,cstring,integer),
			repack.repack_swap(oid), repack.repack_drop(oid,int), repack.get_table_and_inheritors(regclass) TO ` + quoted,
	} {
		if _, err := admin.Exec(ctx, query); err != nil {
			t.Fatal(err)
		}
	}
}
