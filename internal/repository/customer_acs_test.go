package repository

import (
	"context"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/candrasyahputra/radius-server/internal/model"
)

func customerACSTestDB(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("ACS_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("ACS_TEST_DATABASE_URL is not set; use an isolated disposable PostgreSQL instance")
	}
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	schema := fmt.Sprintf("customer_acs_%d", time.Now().UnixNano())
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		admin.Close()
		t.Fatal(err)
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	cfg.MaxConns = 4
	db, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close(); _, _ = admin.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE"); admin.Close() })
	_, err = db.Exec(ctx, `CREATE TABLE customers (
		id text PRIMARY KEY, tenant_id text, customer_code text, name text, nik text, phone text, email text, address text,
		latitude double precision, longitude double precision, connection_type text, pppoe_username text, pppoe_password text, ip_address text,
		package_id text, router_id text, odp_port_id text, join_date timestamptz, billing_date integer, billing_type text, billing_deadline integer,
		billing_profile_id text, pending_billing_profile_id text, previous_package_price bigint, package_changed_at timestamptz,
		custom_price bigint, discount bigint, additional_fee bigint, fee_description text, notes text, updated_at timestamptz, reseller_id text, status text DEFAULT 'active');
		CREATE TABLE onts (id text PRIMARY KEY, tenant_id text, customer_id text, pppoe_sync_required boolean NOT NULL DEFAULT FALSE, provisioned_at timestamptz DEFAULT now(), updated_at timestamptz NOT NULL DEFAULT now());
		CREATE TABLE radius_sessions (customer_id text, tenant_id text, framed_ip text, status text, started_at timestamptz, updated_at timestamptz, ended_at timestamptz);
		INSERT INTO customers(id,tenant_id,customer_code,name,pppoe_username,pppoe_password) VALUES ('customer-1','tenant-1','C001','Customer One','old-user','old-password'), ('customer-2','tenant-2','C002','Customer Two','second-user','second-password');
		INSERT INTO onts(id,tenant_id,customer_id) VALUES ('ont-1','tenant-1','customer-1');`)
	if err != nil {
		t.Fatal(err)
	}
	return db
}

func customerACSExec(t *testing.T, db *pgxpool.Pool, query string, args ...any) {
	t.Helper()
	if _, err := db.Exec(context.Background(), query, args...); err != nil {
		t.Fatal(err)
	}
}

func TestCustomerUpdateAtomicallyRequestsDeviceSync(t *testing.T) {
	db := customerACSTestDB(t)
	ctx := context.Background()
	repo := NewCustomerRepository(db)
	var originalVersion time.Time
	if err := db.QueryRow(ctx, `SELECT updated_at FROM onts WHERE id='ont-1'`).Scan(&originalVersion); err != nil {
		t.Fatal(err)
	}
	customer := &model.Customer{ID: "customer-1", TenantID: "tenant-1", PPPoEUsername: "old-user", PPPoEPassword: "old-password", Name: "Renamed"}
	if err := repo.Update(ctx, customer); err != nil {
		t.Fatal(err)
	}
	var unchangedVersion time.Time
	var syncRequired bool
	if err := db.QueryRow(ctx, `SELECT pppoe_sync_required, updated_at FROM onts WHERE id='ont-1'`).Scan(&syncRequired, &unchangedVersion); err != nil {
		t.Fatal(err)
	}
	if syncRequired || !unchangedVersion.Equal(originalVersion) {
		t.Fatal("profile update unnecessarily scheduled a device change")
	}
	customer.PPPoEUsername, customer.PPPoEPassword = "new-user", "new-password"
	if err := repo.Update(ctx, customer); err != nil {
		t.Fatal(err)
	}
	var username, password string
	var provisionedAt *time.Time
	var version time.Time
	if err := db.QueryRow(ctx, `SELECT c.pppoe_username,c.pppoe_password,o.pppoe_sync_required,o.provisioned_at,o.updated_at FROM customers c JOIN onts o ON o.customer_id=c.id WHERE c.id='customer-1'`).Scan(&username, &password, &syncRequired, &provisionedAt, &version); err != nil {
		t.Fatal(err)
	}
	if username != "new-user" || password != "new-password" || !syncRequired || provisionedAt != nil || !version.After(originalVersion) {
		t.Fatalf("credentials and retry state were not committed together: username=%s sync=%v provisioned=%v version=%v", username, syncRequired, provisionedAt, version)
	}
}

func TestCustomerUpdateRollsBackWhenDeviceRetryCannotBeSaved(t *testing.T) {
	db := customerACSTestDB(t)
	customerACSExec(t, db, `CREATE FUNCTION reject_device_sync() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'simulated ONT write failure'; END $$; CREATE TRIGGER reject_device_sync BEFORE UPDATE ON onts FOR EACH ROW EXECUTE FUNCTION reject_device_sync()`)
	err := NewCustomerRepository(db).Update(context.Background(), &model.Customer{ID: "customer-1", TenantID: "tenant-1", PPPoEUsername: "new-user", PPPoEPassword: "new-password"})
	if err == nil {
		t.Fatal("expected ONT retry write failure")
	}
	var username, password string
	if err := db.QueryRow(context.Background(), `SELECT pppoe_username,pppoe_password FROM customers WHERE id='customer-1'`).Scan(&username, &password); err != nil {
		t.Fatal(err)
	}
	if username != "old-user" || password != "old-password" {
		t.Fatal("customer credentials committed without their durable ONT retry request")
	}
}

func TestCustomerSessionIPRequiresOneFreshActiveCustomer(t *testing.T) {
	db := customerACSTestDB(t)
	for _, tc := range []struct{ name, sessions, want string }{
		{"fresh active session", `('customer-1','tenant-1','active',now(),now(),NULL)`, "customer-1"},
		{"same customer multiple sessions", `('customer-1','tenant-1','active',now(),now(),NULL),('customer-1','tenant-1','active',now(),now(),NULL)`, "customer-1"},
		{"overlapping private IP across tenants", `('customer-1','tenant-1','active',now(),now(),NULL),('customer-2','tenant-2','active',now(),now(),NULL)`, ""},
		{"stale session excluded", `('customer-1','tenant-1','active',now()-interval '2 days',now()-interval '2 days',NULL),('customer-2','tenant-2','active',now(),now(),NULL)`, "customer-2"},
		{"stopped and ended sessions excluded", `('customer-1','tenant-1','active',now(),now(),NULL),('customer-2','tenant-2','stopped',now(),now(),NULL),('customer-2','tenant-2','active',now(),now(),now())`, "customer-1"},
		{"old unrefreshed session excluded", `('customer-1','tenant-1','active',now()-interval '2 days',NULL,NULL)`, ""},
		{"session tenant must match customer", `('customer-1','tenant-2','active',now(),now(),NULL)`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			customerACSExec(t, db, `DELETE FROM radius_sessions`)
			customerACSExec(t, db, `INSERT INTO radius_sessions(customer_id,tenant_id,status,started_at,updated_at,ended_at) VALUES `+tc.sessions)
			customerACSExec(t, db, `UPDATE radius_sessions SET framed_ip='10.0.0.2'`)
			customer, err := NewCustomerRepository(db).FindByActiveSessionIP(context.Background(), "10.0.0.2")
			if tc.want == "" {
				if customer != nil {
					t.Fatalf("ambiguous/stale session selected customer %s", customer.ID)
				}
				return
			}
			if err != nil || customer == nil || customer.ID != tc.want {
				t.Fatalf("customer=%+v err=%v want=%s", customer, err, tc.want)
			}
		})
	}
}

func TestCustomerACSRejectsStaleCredentialIntent(t *testing.T) {
	db := customerACSTestDB(t)
	ctx := context.Background()
	repo := NewCustomerRepository(db)
	stale := &model.Customer{ID: "customer-1", TenantID: "tenant-1", PPPoEUsername: "stale-user", PPPoEPassword: "stale-password", UpdatedAt: time.Now().Add(-time.Hour)}
	if _, err := db.Exec(ctx, `UPDATE customers SET pppoe_username='newer-user',pppoe_password='newer-password',updated_at=clock_timestamp() WHERE id='customer-1'`); err != nil {
		t.Fatal(err)
	}
	if err := repo.Update(ctx, stale); !errors.Is(err, ErrCustomerUpdateConflict) {
		t.Fatalf("stale credential update must fail: %v", err)
	}
	var username, password string
	if err := db.QueryRow(ctx, `SELECT pppoe_username,pppoe_password FROM customers WHERE id='customer-1'`).Scan(&username, &password); err != nil {
		t.Fatal(err)
	}
	if username != "newer-user" || password != "newer-password" {
		t.Fatal("stale profile reverted newer credentials")
	}
}
