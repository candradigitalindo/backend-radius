package repository_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/candrasyahputra/radius-server/internal/model"
	"github.com/candrasyahputra/radius-server/internal/repository"
	"github.com/candrasyahputra/radius-server/internal/service"
)

const ontOwnershipMigration = "20261110000071_enforce_ont_ownership.sql"

var (
	ontTenantA   = strings.Repeat("A", 26)
	ontTenantB   = strings.Repeat("B", 26)
	ontCustomerA = strings.Repeat("C", 26)
	ontCustomerB = strings.Repeat("D", 26)
)

// Integration tests require an explicitly supplied disposable PostgreSQL 16+
// database. Each test gets its own schema and concurrent connections.
func ontTestDB(t *testing.T, ownership bool) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("ONT_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("ONT_TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	schema := fmt.Sprintf("ont_test_%d", time.Now().UnixNano())
	quoted := pgx.Identifier{schema}.Sanitize()
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+quoted); err != nil {
		admin.Close()
		t.Fatal(err)
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	cfg.MaxConns = 8
	db, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		db.Close()
		_, _ = admin.Exec(context.Background(), "DROP SCHEMA "+quoted+" CASCADE")
		admin.Close()
	})
	ontExec(t, db, `CREATE TABLE tenants(id char(26) PRIMARY KEY);
		CREATE TABLE packages(id char(26) PRIMARY KEY);
		CREATE TABLE routers(id char(26) PRIMARY KEY);
		CREATE TABLE odp_ports(id char(26) PRIMARY KEY);`)
	for _, file := range []string{
		"20260315000006_create_customers.sql",
		"20260322000026_add_billing_type.sql",
		"20260327000030_add_customer_nik.sql",
		"20260315000017_create_ftth_tables.sql",
		"20260423000043_add_ont_provisioned_at.sql",
		"20260428000045_add_ont_last_known_wifi.sql",
		"20260428000046_add_ont_last_known_connected_hosts.sql",
		"20260803000068_fix_onts_customer_fk.sql",
	} {
		sql := ontMigrationSQL(t, file, false)
		if strings.Contains(file, "create_ftth_tables") {
			sql = sql[strings.Index(sql, "CREATE TABLE onts ("):]
		}
		if err := ontMigration(db, sql); err != nil {
			t.Fatalf("%s: %v", file, err)
		}
	}
	ontSeedCustomer(t, db, ontTenantA, ontCustomerA)
	ontSeedCustomer(t, db, ontTenantB, ontCustomerB)
	if ownership {
		if err := ontMigration(db, ontMigrationSQL(t, ontOwnershipMigration, false)); err != nil {
			t.Fatal(err)
		}
	}
	return db
}

func ontMigrationSQL(t *testing.T, name string, down bool) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "cmd", "migrate", "migrations", name))
	if err != nil {
		t.Fatal(err)
	}
	parts := strings.SplitN(string(raw), "-- migrate:down", 2)
	if down {
		if len(parts) != 2 {
			t.Fatalf("missing down migration: %s", name)
		}
		return parts[1]
	}
	return strings.TrimPrefix(parts[0], "-- migrate:up")
}

func ontMigration(db *pgxpool.Pool, sql string) error {
	ctx := context.Background()
	tx, err := db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, sql); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func ontExec(t *testing.T, db *pgxpool.Pool, sql string, args ...any) {
	t.Helper()
	if _, err := db.Exec(context.Background(), sql, args...); err != nil {
		t.Fatal(err)
	}
}

func ontSeedCustomer(t *testing.T, db *pgxpool.Pool, tenant, customer string) {
	t.Helper()
	ontExec(t, db, `INSERT INTO tenants(id) VALUES ($1) ON CONFLICT DO NOTHING`, tenant)
	// Leave optional fields NULL, as allowed by the real customer schema.
	ontExec(t, db, `INSERT INTO customers(id,tenant_id,customer_code,name,pppoe_username,pppoe_password)
		VALUES ($1,$2,$3,'Test customer',$3,'test-password')`, customer, tenant, "user-"+customer[:8])
}

func ontCreate(t *testing.T, repo repository.ONTRepository, tenant, serial string, customer *string) *model.ONT {
	t.Helper()
	ont := &model.ONT{TenantID: tenant, SerialNumber: serial, CustomerID: customer, Status: "discovered"}
	if customer != nil {
		ont.Status = "active"
	}
	if err := repo.Create(context.Background(), ont); err != nil {
		t.Fatal(err)
	}
	stored, err := repo.FindByID(context.Background(), tenant, ont.ID)
	if err != nil || stored == nil {
		t.Fatalf("FindByID: %v, %v", stored, err)
	}
	return stored
}

func TestONTReadsSupportMissingAndNullableCustomers(t *testing.T) {
	db := ontTestDB(t, true)
	repo := repository.NewONTRepository(db)
	unlinked := ontCreate(t, repo, ontTenantA, "UNLINKED", nil)
	if unlinked.Customer != nil || unlinked.PPPoESyncRequired || unlinked.ACSOwnershipVerified {
		t.Fatalf("unexpected unlinked customer/sync: %+v", unlinked)
	}
	linked := ontCreate(t, repo, ontTenantA, "LINKED", &ontCustomerA)
	if linked.Customer == nil || linked.Customer.NIK != "" || linked.Customer.Phone != "" || !linked.PPPoESyncRequired {
		t.Fatalf("nullable customer fields not loaded safely: %+v", linked)
	}
	items, total, err := repo.List(context.Background(), ontTenantA, repository.ONTFilter{Page: 1, PerPage: 20})
	if err != nil || total != 2 || len(items) != 2 {
		t.Fatalf("List = %d items, total %d, %v", len(items), total, err)
	}
}

func TestONTTenantOwnershipOnCreateAndUpdate(t *testing.T) {
	db := ontTestDB(t, true)
	repo := repository.NewONTRepository(db)
	ctx := context.Background()
	foreign := &model.ONT{TenantID: ontTenantA, SerialNumber: "FOREIGN-CUSTOMER", CustomerID: &ontCustomerB, Status: "active"}
	if err := repo.Create(ctx, foreign); !errors.Is(err, repository.ErrONTCustomerTenantMismatch) {
		t.Fatalf("foreign Create: %v", err)
	}
	victim := ontCreate(t, repo, ontTenantB, "VICTIM-SERIAL", &ontCustomerB)
	copy := &model.ONT{TenantID: ontTenantA, SerialNumber: victim.SerialNumber, CustomerID: &ontCustomerA, Status: "active"}
	if err := repo.Create(ctx, copy); !errors.Is(err, repository.ErrONTSerialConflict) {
		t.Fatalf("serial Create: %v", err)
	}
	own := ontCreate(t, repo, ontTenantA, "OWN-SERIAL", nil)
	own.CustomerID = &ontCustomerB
	if err := repo.Update(ctx, own); !errors.Is(err, repository.ErrONTCustomerTenantMismatch) {
		t.Fatalf("foreign Update: %v", err)
	}
	own.CustomerID = nil
	own.SerialNumber = victim.SerialNumber
	if err := repo.Update(ctx, own); !errors.Is(err, repository.ErrONTSerialConflict) {
		t.Fatalf("serial Update: %v", err)
	}
	stored, err := repo.FindByID(ctx, ontTenantA, own.ID)
	if err != nil || stored.CustomerID != nil || stored.SerialNumber != "OWN-SERIAL" {
		t.Fatalf("rejected update mutated own ONT: %+v, %v", stored, err)
	}
}

func TestONTLegacyForeignCustomerJoinDoesNotExposeCustomer(t *testing.T) {
	db := ontTestDB(t, false)
	ontExec(t, db, `ALTER TABLE onts ADD COLUMN pppoe_sync_required boolean NOT NULL DEFAULT false; ALTER TABLE onts ADD COLUMN acs_ownership_verified boolean NOT NULL DEFAULT false`)
	ontExec(t, db, `INSERT INTO onts(id,tenant_id,customer_id,serial_number) VALUES ($1,$2,$3,'LEGACY-FOREIGN')`, strings.Repeat("E", 26), ontTenantA, ontCustomerB)
	repo := repository.NewONTRepository(db)
	ont, err := repo.FindByID(context.Background(), ontTenantA, strings.Repeat("E", 26))
	if err != nil || ont == nil || ont.Customer != nil {
		t.Fatalf("foreign customer exposed: %+v, %v", ont, err)
	}
	items, _, err := repo.List(context.Background(), ontTenantA, repository.ONTFilter{})
	if err != nil || len(items) != 1 || items[0].Customer != nil {
		t.Fatalf("foreign customer exposed through List: %+v, %v", items, err)
	}
}

func TestONTGlobalSerialLookupRejectsLegacyAmbiguity(t *testing.T) {
	db := ontTestDB(t, false)
	ontExec(t, db, `ALTER TABLE onts ADD COLUMN pppoe_sync_required boolean NOT NULL DEFAULT false; ALTER TABLE onts ADD COLUMN acs_ownership_verified boolean NOT NULL DEFAULT false`)
	ontExec(t, db, `INSERT INTO onts(id,tenant_id,serial_number) VALUES ($1,$2,'DUPLICATE'),($3,$4,'DUPLICATE')`, strings.Repeat("E", 26), ontTenantA, strings.Repeat("F", 26), ontTenantB)
	repo := repository.NewONTRepository(db)
	if ont, err := repo.FindBySerialNumberGlobal(context.Background(), "DUPLICATE"); ont != nil || !errors.Is(err, repository.ErrONTSerialConflict) {
		t.Fatalf("ambiguous lookup: %+v, %v", ont, err)
	}
	if ont, err := repo.FindBySerialNumberGlobal(context.Background(), "MISSING"); ont != nil || err != nil {
		t.Fatalf("missing lookup: %+v, %v", ont, err)
	}
	ontExec(t, db, `INSERT INTO onts(id,tenant_id,serial_number) VALUES ($1,$2,'UNIQUE')`, strings.Repeat("G", 26), ontTenantB)
	if ont, err := repo.FindBySerialNumberGlobal(context.Background(), "UNIQUE"); err != nil || ont == nil || ont.TenantID != ontTenantB {
		t.Fatalf("unique lookup: %+v, %v", ont, err)
	}
}

func TestONTConcurrentCreatesPreserveOwnershipBeforeMigration(t *testing.T) {
	db := ontTestDB(t, false)
	ontExec(t, db, `ALTER TABLE onts ADD COLUMN pppoe_sync_required boolean NOT NULL DEFAULT false; ALTER TABLE onts ADD COLUMN acs_ownership_verified boolean NOT NULL DEFAULT false`)
	repo := repository.NewONTRepository(db)
	for _, customerBinding := range []bool{false, true} {
		var wg sync.WaitGroup
		errs := make(chan error, 8)
		start := make(chan struct{})
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				<-start
				ont := &model.ONT{TenantID: ontTenantA, SerialNumber: "SAME-SERIAL", Status: "active"}
				if i%2 == 1 {
					ont.TenantID = ontTenantB
				}
				if customerBinding {
					ont.TenantID, ont.CustomerID, ont.SerialNumber = ontTenantA, &ontCustomerA, fmt.Sprintf("SAME-CUSTOMER-%d", i)
				}
				errs <- repo.Create(context.Background(), ont)
			}(i)
		}
		close(start)
		wg.Wait()
		close(errs)
		succeeded := 0
		for err := range errs {
			if err == nil {
				succeeded++
				continue
			}
			want := repository.ErrONTSerialConflict
			if customerBinding {
				want = repository.ErrONTAssignmentConflict
			}
			if !errors.Is(err, want) {
				t.Errorf("unexpected concurrent create error: %v", err)
			}
		}
		if succeeded != 1 {
			t.Fatalf("customerBinding=%v: %d successful creates, want one", customerBinding, succeeded)
		}
	}
}

func TestONTReplacementRollsBackAndChecksExpectedBinding(t *testing.T) {
	db := ontTestDB(t, true)
	repo := repository.NewONTRepository(db)
	ctx := context.Background()
	old := ontCreate(t, repo, ontTenantA, "OLD", &ontCustomerA)
	newONT := ontCreate(t, repo, ontTenantB, "REPLACEMENT", nil)
	foreign := ontCreate(t, repo, ontTenantB, "BOUND-FOREIGN", &ontCustomerB)
	// Unlinked records can retain data after a previous customer was deleted.
	// Neither side of a replacement may carry that customer's private cache.
	ontExec(t, db, `UPDATE onts SET last_known_wifi_ssid = 'private-ssid',
		last_known_wifi_password = 'private-password', last_known_wifi_security = '11i',
		last_known_wifi_source = 'last_sent', last_known_wifi_updated_at = now(),
		last_known_connected_hosts = '[{"hostname":"private-host"}]', last_known_connected_host_count = 1,
		last_known_connected_hosts_source = 'hosts', last_known_connected_hosts_updated_at = now()
		WHERE id IN ($1,$2)`, old.ID, newONT.ID)
	if err := repo.ReplaceForCustomer(ctx, old.ID, foreign.ID, ontCustomerA, ontTenantA); !errors.Is(err, repository.ErrONTAssignmentConflict) {
		t.Fatalf("replacing with bound foreign device: %v", err)
	}
	ontExec(t, db, `CREATE FUNCTION reject_test_replacement() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
		IF NEW.serial_number = 'REPLACEMENT' AND NEW.customer_id IS NOT NULL THEN RAISE EXCEPTION 'test replacement failure'; END IF;
		RETURN NEW; END $$;
		CREATE TRIGGER reject_test_replacement BEFORE UPDATE ON onts FOR EACH ROW EXECUTE FUNCTION reject_test_replacement()`)
	if err := repo.ReplaceForCustomer(ctx, old.ID, newONT.ID, ontCustomerA, ontTenantA); err == nil {
		t.Fatal("expected injected replacement failure")
	}
	stored, err := repo.FindByID(ctx, ontTenantA, old.ID)
	if err != nil || stored.CustomerID == nil || *stored.CustomerID != ontCustomerA || stored.LastKnownWiFiPassword == nil {
		t.Fatalf("failed replacement detached old device: %+v, %v", stored, err)
	}
	ontExec(t, db, `DROP TRIGGER reject_test_replacement ON onts; DROP FUNCTION reject_test_replacement()`)
	if err := repo.ReplaceForCustomer(ctx, old.ID, newONT.ID, ontCustomerA, ontTenantA); err != nil {
		t.Fatal(err)
	}
	stored, err = repo.FindByID(ctx, ontTenantA, newONT.ID)
	if err != nil || stored.CustomerID == nil || *stored.CustomerID != ontCustomerA || stored.PPPoESyncRequired || stored.ProvisionedAt != nil {
		t.Fatalf("replacement not linked correctly: %+v, %v", stored, err)
	}
	assertONTPrivateCacheCleared(t, stored)
	old, err = repo.FindByID(ctx, ontTenantA, old.ID)
	if err != nil || old.CustomerID != nil || old.Status != "discovered" || old.PPPoESyncRequired {
		t.Fatalf("old binding not cleared: %+v, %v", old, err)
	}
	assertONTPrivateCacheCleared(t, old)
	another := ontCreate(t, repo, ontTenantA, "ANOTHER", nil)
	if err := repo.ReplaceForCustomer(ctx, old.ID, another.ID, ontCustomerA, ontTenantA); !errors.Is(err, repository.ErrONTAssignmentConflict) {
		t.Fatalf("stale expected old binding: %v", err)
	}
	if err := repo.LinkToCustomer(ctx, another.ID, ontCustomerA, ontTenantA); !errors.Is(err, repository.ErrONTAssignmentConflict) {
		t.Fatalf("initial link replaced current binding: %v", err)
	}
	if err := repo.LinkToCustomer(ctx, newONT.ID, ontCustomerA, ontTenantA); err != nil {
		t.Fatalf("idempotent link: %v", err)
	}
}

func assertONTPrivateCacheCleared(t *testing.T, ont *model.ONT) {
	t.Helper()
	if ont.LastKnownWiFiSSID != nil || ont.LastKnownWiFiPassword != nil ||
		ont.LastKnownWiFiSecurity != nil || ont.LastKnownWiFiSource != nil ||
		ont.LastKnownWiFiUpdatedAt != nil || ont.LastKnownConnectedHosts != nil ||
		ont.LastKnownConnectedHostCount != nil || ont.LastKnownConnectedHostsSource != nil ||
		ont.LastKnownConnectedHostsUpdatedAt != nil {
		t.Fatalf("replacement retained a previous customer's private cache on ONT %s", ont.ID)
	}
}

func TestONTConcurrentReplacementsKeepOneWinner(t *testing.T) {
	db := ontTestDB(t, true)
	repo := repository.NewONTRepository(db)
	old := ontCreate(t, repo, ontTenantA, "CURRENT", &ontCustomerA)
	candidates := make([]*model.ONT, 8)
	for i := range candidates {
		candidates[i] = ontCreate(t, repo, ontTenantA, fmt.Sprintf("CANDIDATE-%d", i), nil)
	}
	var wg sync.WaitGroup
	errs := make(chan error, len(candidates))
	start := make(chan struct{})
	for _, candidate := range candidates {
		wg.Add(1)
		go func(candidate *model.ONT) {
			defer wg.Done()
			<-start
			errs <- repo.ReplaceForCustomer(context.Background(), old.ID, candidate.ID, ontCustomerA, ontTenantA)
		}(candidate)
	}
	close(start)
	wg.Wait()
	close(errs)
	succeeded := 0
	for err := range errs {
		if err == nil {
			succeeded++
		} else if !errors.Is(err, repository.ErrONTAssignmentConflict) {
			t.Errorf("unexpected replacement error: %v", err)
		}
	}
	if succeeded != 1 {
		t.Fatalf("%d successful replacements, want one", succeeded)
	}
	var count int
	if err := db.QueryRow(context.Background(), `SELECT count(*) FROM onts WHERE customer_id = $1`, ontCustomerA).Scan(&count); err != nil || count != 1 {
		t.Fatalf("binding count=%d, %v", count, err)
	}
}

func TestONTCompleteSyncAndStaleCachePreserveNewerCredentials(t *testing.T) {
	db := ontTestDB(t, true)
	repo := repository.NewONTRepository(db)
	ctx := context.Background()
	ont := ontCreate(t, repo, ontTenantA, "SYNC", &ontCustomerA)
	username := "user-" + ontCustomerA[:8]
	if err := repo.CompletePPPoESync(ctx, ontTenantA, ont.ID, username, "wrong-password"); !errors.Is(err, repository.ErrONTAssignmentConflict) {
		t.Fatalf("acknowledged wrong credentials: %v", err)
	}
	if err := repo.CompletePPPoESync(ctx, ontTenantA, ont.ID, username, "test-password"); err != nil {
		t.Fatal(err)
	}
	stale, err := repo.FindByID(ctx, ontTenantA, ont.ID)
	if err != nil || stale.PPPoESyncRequired {
		t.Fatalf("sync not completed: %+v, %v", stale, err)
	}
	tx, err := db.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `UPDATE customers SET pppoe_password = 'new-password' WHERE id = $1`, ontCustomerA); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `UPDATE onts SET pppoe_sync_required = TRUE, provisioned_at = NULL, updated_at = clock_timestamp() WHERE id = $1`, ont.ID); err != nil {
		t.Fatal(err)
	}
	ack := make(chan error, 1)
	go func() { ack <- repo.CompletePPPoESync(ctx, ontTenantA, ont.ID, username, "test-password") }()
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-ack; !errors.Is(err, repository.ErrONTAssignmentConflict) {
		t.Fatalf("stale acknowledgement cleared new intent: %v", err)
	}
	if err := repo.Update(ctx, stale); !errors.Is(err, repository.ErrONTAssignmentConflict) {
		t.Fatalf("stale cached ONT write accepted: %v", err)
	}
	stored, err := repo.FindByID(ctx, ontTenantA, ont.ID)
	if err != nil || !stored.PPPoESyncRequired || stored.ProvisionedAt != nil {
		t.Fatalf("new pending sync lost: %+v, %v", stored, err)
	}
	if err := repo.CompletePPPoESync(ctx, ontTenantA, ont.ID, username, "new-password"); err != nil {
		t.Fatal(err)
	}
}

func TestONTManualTransferClearsPrivateCacheAndMarksSync(t *testing.T) {
	db := ontTestDB(t, true)
	repo := repository.NewONTRepository(db)
	ctx := context.Background()
	newCustomer := strings.Repeat("E", 26)
	ontSeedCustomer(t, db, ontTenantA, newCustomer)
	ont := ontCreate(t, repo, ontTenantA, "MANUAL", &ontCustomerA)
	password, hosts := "old-customer-wifi-password", `[{"hostname":"private-host"}]`
	now := time.Now()
	ont.LastKnownWiFiPassword, ont.LastKnownConnectedHosts, ont.ProvisionedAt = &password, &hosts, &now
	ont.PPPoESyncRequired = false
	ont.ACSOwnershipVerified = true
	if err := repo.Update(ctx, ont); err != nil {
		t.Fatal(err)
	}
	ontService := service.NewONTService(repo)
	transferred, err := ontService.Update(ctx, ontTenantA, ont.ID, service.UpdateONTInput{SerialNumber: ont.SerialNumber, CustomerID: &newCustomer, Status: "active"})
	if err != nil {
		t.Fatal(err)
	}
	if !transferred.PPPoESyncRequired || !transferred.ACSOwnershipVerified || transferred.ProvisionedAt != nil || transferred.LastKnownWiFiPassword != nil || transferred.LastKnownConnectedHosts != nil {
		t.Fatalf("transfer retained private state or skipped sync: %+v", transferred)
	}
	unlinked, err := ontService.UnlinkCustomer(ctx, ontTenantA, ont.ID)
	if err != nil || unlinked.CustomerID != nil || unlinked.PPPoESyncRequired {
		t.Fatalf("unlink: %+v, %v", unlinked, err)
	}
	relinked, err := ontService.Update(ctx, ontTenantA, ont.ID, service.UpdateONTInput{SerialNumber: ont.SerialNumber, CustomerID: &ontCustomerA, Status: "active"})
	if err != nil || !relinked.PPPoESyncRequired {
		t.Fatalf("first assignment skipped sync: %+v, %v", relinked, err)
	}
}

func TestONTOwnershipVerificationPreservesLegacyAndRejectsSerialReuse(t *testing.T) {
	db := ontTestDB(t, false)
	legacyID := strings.Repeat("E", 26)
	ontExec(t, db, `INSERT INTO onts(id,tenant_id,serial_number) VALUES ($1,$2,'LEGACY-TRUSTED')`, legacyID, ontTenantA)
	if err := ontMigration(db, ontMigrationSQL(t, ontOwnershipMigration, false)); err != nil {
		t.Fatal(err)
	}
	repo := repository.NewONTRepository(db)
	legacy, err := repo.FindByID(context.Background(), ontTenantA, legacyID)
	if err != nil || legacy == nil || !legacy.ACSOwnershipVerified {
		t.Fatalf("existing registry lost its migration trust: %+v, %v", legacy, err)
	}
	newONT := ontCreate(t, repo, ontTenantA, "NEW-UNVERIFIED", nil)
	if newONT.ACSOwnershipVerified {
		t.Fatal("new manual registration acquired trust from its serial alone")
	}
	// A caller cannot carry a trusted flag over to a different physical device,
	// even when it bypasses ONTService and writes the model directly.
	legacy.SerialNumber = "ANOTHER-PHYSICAL-DEVICE"
	legacy.ACSOwnershipVerified = true
	if err := repo.Update(context.Background(), legacy); err != nil {
		t.Fatal(err)
	}
	stored, err := repo.FindByID(context.Background(), ontTenantA, legacy.ID)
	if err != nil || stored == nil || stored.ACSOwnershipVerified || legacy.ACSOwnershipVerified {
		t.Fatalf("serial change inherited trust: %+v, %v", stored, err)
	}
}

func TestONTOwnershipMigrationEnforcesConstraintsAndCustomerDelete(t *testing.T) {
	db := ontTestDB(t, true)
	repo := repository.NewONTRepository(db)
	ont := ontCreate(t, repo, ontTenantA, "CONSTRAINED", &ontCustomerA)
	ctx := context.Background()
	for _, tc := range []struct {
		name, serial, tenant string
		customer             *string
		code                 string
	}{
		{"serial", "CONSTRAINED", ontTenantB, nil, "23505"},
		{"customer", "SECOND-SERIAL", ontTenantA, &ontCustomerA, "23505"},
		{"tenant", "FOREIGN-SERIAL", ontTenantA, &ontCustomerB, "23503"},
	} {
		_, err := db.Exec(ctx, `INSERT INTO onts(id,tenant_id,serial_number,customer_id) VALUES ($1,$2,$3,$4)`, strings.Repeat("F", 26), tc.tenant, tc.serial, tc.customer)
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != tc.code {
			t.Errorf("%s constraint error = %v", tc.name, err)
		}
	}
	ontExec(t, db, `DELETE FROM customers WHERE id = $1`, ontCustomerA)
	stored, err := repo.FindByID(ctx, ontTenantA, ont.ID)
	if err != nil || stored.CustomerID != nil || stored.TenantID != ontTenantA {
		t.Fatalf("customer deletion changed tenant or blocked read: %+v, %v", stored, err)
	}
	if err := ontMigration(db, ontMigrationSQL(t, ontOwnershipMigration, true)); err != nil {
		t.Fatalf("down: %v", err)
	}
	if err := ontMigration(db, ontMigrationSQL(t, ontOwnershipMigration, false)); err != nil {
		t.Fatalf("up after down: %v", err)
	}
}

func TestONTOwnershipMigrationRejectsLegacyConflictsWithoutDataLoss(t *testing.T) {
	for _, kind := range []string{"serial", "customer", "tenant"} {
		t.Run(kind, func(t *testing.T) {
			db := ontTestDB(t, false)
			first, second := strings.Repeat("E", 26), strings.Repeat("F", 26)
			switch kind {
			case "serial":
				ontExec(t, db, `INSERT INTO onts(id,tenant_id,serial_number) VALUES ($1,$2,'DUPLICATE'),($3,$4,'DUPLICATE')`, first, ontTenantA, second, ontTenantB)
			case "customer":
				ontExec(t, db, `INSERT INTO onts(id,tenant_id,serial_number,customer_id) VALUES ($1,$2,'FIRST',$4),($3,$2,'SECOND',$4)`, first, ontTenantA, second, ontCustomerA)
			case "tenant":
				ontExec(t, db, `INSERT INTO onts(id,tenant_id,serial_number,customer_id) VALUES ($1,$2,'FOREIGN',$3)`, first, ontTenantA, ontCustomerB)
			}
			err := ontMigration(db, ontMigrationSQL(t, ontOwnershipMigration, false))
			if err == nil || !strings.Contains(err.Error(), "Cannot enforce ACS ownership") {
				t.Fatalf("missing clear migration preflight error: %v", err)
			}
			var count, columns int
			if err := db.QueryRow(context.Background(), `SELECT count(*) FROM onts`).Scan(&count); err != nil {
				t.Fatal(err)
			}
			want := 2
			if kind == "tenant" {
				want = 1
			}
			if count != want {
				t.Fatalf("migration removed records: count=%d, want=%d", count, want)
			}
			if err := db.QueryRow(context.Background(), `SELECT count(*) FROM information_schema.columns WHERE table_schema = current_schema() AND table_name = 'onts' AND column_name = 'pppoe_sync_required'`).Scan(&columns); err != nil {
				t.Fatal(err)
			}
			if columns != 0 {
				t.Fatal("failed migration left partial schema changes")
			}
		})
	}
}

func TestONTCommandLockSerializesProcessesAndBlocksTransfer(t *testing.T) {
	db := ontTestDB(t, true)
	repo, otherRepo := repository.NewONTRepository(db), repository.NewONTRepository(db)
	ont := ontCreate(t, repo, ontTenantA, "COMMAND-LOCK", nil)
	ctx, stop := context.WithTimeout(context.Background(), 3*time.Second)
	defer stop()
	entered, release, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		done <- repo.WithONTCommandLock(ctx, ontTenantA, ont.ID, func(current *model.ONT) error {
			close(entered)
			select {
			case <-release:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		})
	}()
	<-entered
	// A separate repository/process cannot enter the same device's command
	// callback while the first process is between its preflight and NBI POST.
	blockedCtx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	called := false
	err := otherRepo.WithONTCommandLock(blockedCtx, ontTenantA, ont.ID, func(current *model.ONT) error { called = true; return nil })
	if err == nil || called {
		t.Fatalf("parallel command entered locked binding: called=%v err=%v", called, err)
	}
	transferDone := make(chan error, 1)
	go func() {
		transferDone <- otherRepo.LinkToCustomer(context.Background(), ont.ID, ontCustomerB, ontTenantB)
	}()
	select {
	case err := <-transferDone:
		t.Fatalf("transfer finished before active command released binding: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := <-transferDone; err != nil {
		t.Fatal(err)
	}
	called = false
	if err := repo.WithONTCommandLock(context.Background(), ontTenantA, ont.ID, func(current *model.ONT) error { called = true; return nil }); !errors.Is(err, repository.ErrONTAssignmentConflict) || called {
		t.Fatalf("former tenant command accepted: called=%v err=%v", called, err)
	}
	if err := otherRepo.WithONTCommandLock(context.Background(), ontTenantB, ont.ID, func(current *model.ONT) error { return nil }); err != nil {
		t.Fatalf("new owner command: %v", err)
	}
}

func TestONTCommandLockReleasesOnCallbackError(t *testing.T) {
	db := ontTestDB(t, true)
	repo := repository.NewONTRepository(db)
	ont := ontCreate(t, repo, ontTenantA, "COMMAND-ERROR", nil)
	failure := errors.New("simulated NBI error")
	if err := repo.WithONTCommandLock(context.Background(), ontTenantA, ont.ID, func(current *model.ONT) error { return failure }); !errors.Is(err, failure) {
		t.Fatalf("callback error lost: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := repo.WithONTCommandLock(ctx, ontTenantA, ont.ID, func(current *model.ONT) error { return nil }); err != nil {
		t.Fatalf("callback error leaked row lock: %v", err)
	}
}

func TestONTCommandLockUsesOneConnectionWithConcurrentWaiters(t *testing.T) {
	db := ontTestDB(t, true)
	seedRepo := repository.NewONTRepository(db)
	ont := ontCreate(t, seedRepo, ontTenantA, "SMALL-POOL", nil)
	cfg := db.Config().Copy()
	cfg.MaxConns = 2
	smallPool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer smallPool.Close()
	repo := repository.NewONTRepository(smallPool)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	entered, release := make(chan struct{}), make(chan struct{})
	errs := make(chan error, 2)
	go func() {
		errs <- repo.WithONTCommandLock(ctx, ontTenantA, ont.ID, func(current *model.ONT) error {
			if current.ID != ont.ID || current.TenantID != ontTenantA || current.SerialNumber != ont.SerialNumber || !current.UpdatedAt.Equal(ont.UpdatedAt) {
				return fmt.Errorf("locked snapshot differs: %+v", current)
			}
			close(entered)
			select {
			case <-release:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		})
	}()
	<-entered
	go func() {
		errs <- repo.WithONTCommandLock(ctx, ontTenantA, ont.ID, func(current *model.ONT) error {
			if current.ID != ont.ID {
				return fmt.Errorf("wrong snapshot: %+v", current)
			}
			return nil
		})
	}()
	deadline := time.After(time.Second)
	for smallPool.Stat().AcquiredConns() < 2 {
		select {
		case <-deadline:
			cancel()
			t.Fatal("second command never acquired its waiting connection")
		case <-time.After(time.Millisecond):
		}
	}
	close(release)
	for i := 0; i < 2; i++ {
		if err := <-errs; err != nil {
			t.Fatalf("small pool command failed: %v", err)
		}
	}
}
