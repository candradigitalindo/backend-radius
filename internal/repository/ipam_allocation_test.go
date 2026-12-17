package repository

import (
	"context"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// These tests use a disposable PostgreSQL database and a separate schema per
// test, with multiple connections so transaction races are actually exercised.
func allocationTestDB(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("IPAM_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("IPAM_TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	schema := fmt.Sprintf("ipam_test_%d", time.Now().UnixNano())
	if _, err = admin.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		admin.Close()
		t.Fatal(err)
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	cfg.MaxConns = 16
	db, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		db.Close()
		_, _ = admin.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE")
		admin.Close()
	})
	_, err = db.Exec(ctx, `
		CREATE TABLE customers (id text PRIMARY KEY, tenant_id text NOT NULL, ip_address text DEFAULT '');
		CREATE TABLE ip_pools (id text PRIMARY KEY, tenant_id text NOT NULL, used_ips int DEFAULT 0);
		CREATE TABLE ip_addresses (
			id text PRIMARY KEY, tenant_id text NOT NULL, pool_id text NOT NULL, address text NOT NULL,
			customer_id text, status text NOT NULL DEFAULT 'available', notes text NOT NULL DEFAULT '',
			assigned_at timestamptz, created_at timestamptz NOT NULL DEFAULT now(), updated_at timestamptz NOT NULL DEFAULT now(),
			UNIQUE (tenant_id, pool_id, address));
		CREATE TABLE radius_sessions (tenant_id text, customer_id text, framed_ip text, status text);
		INSERT INTO ip_pools (id,tenant_id) VALUES ('pool','tenant'),('old-pool','tenant');
	`)
	if err != nil {
		t.Fatal(err)
	}
	return db
}

func allocationExec(t *testing.T, db *pgxpool.Pool, query string, args ...any) {
	t.Helper()
	if _, err := db.Exec(context.Background(), query, args...); err != nil {
		t.Fatal(err)
	}
}

func TestIPAMConcurrentRequestsReuseOneReservation(t *testing.T) {
	db := allocationTestDB(t)
	allocationExec(t, db, `INSERT INTO customers(id,tenant_id) VALUES ('customer','tenant')`)
	for i := 2; i <= 20; i++ {
		allocationExec(t, db, `INSERT INTO ip_addresses(id,tenant_id,pool_id,address) VALUES ($1,'tenant','pool',$2)`, fmt.Sprint(i), fmt.Sprintf("100.64.1.%d", i))
	}
	repo := NewIPAMRepository(db)
	var wg sync.WaitGroup
	addresses := make(chan string, 16)
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			addr, err := repo.ReleaseAndAssign(context.Background(), "tenant", "pool", "customer")
			if err != nil || addr == nil {
				t.Errorf("allocation = %#v, %v", addr, err)
				return
			}
			addresses <- addr.Address
		}()
	}
	wg.Wait()
	close(addresses)
	for address := range addresses {
		if address != "100.64.1.2" {
			t.Errorf("concurrent retransmit got %s, want stable 100.64.1.2", address)
		}
	}
	var count, used int
	if err := db.QueryRow(context.Background(), `SELECT count(*) FROM ip_addresses WHERE customer_id='customer' AND status='assigned'`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(context.Background(), `SELECT used_ips FROM ip_pools WHERE id='pool'`).Scan(&used); err != nil {
		t.Fatal(err)
	}
	if count != 1 || used != 1 {
		t.Fatalf("reservation count=%d, pool used=%d; want one", count, used)
	}
}

func TestIPAMConcurrentCustomersReceiveUniqueIPs(t *testing.T) {
	db := allocationTestDB(t)
	// Widen the window where a second transaction computes COUNT(*) before
	// the first transaction's pool row update commits.
	allocationExec(t, db, `CREATE FUNCTION delay_pool_update() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN PERFORM pg_sleep(0.03); RETURN NEW; END $$;
		CREATE TRIGGER delay_pool_update BEFORE UPDATE ON ip_pools FOR EACH ROW EXECUTE FUNCTION delay_pool_update()`)
	for i := 1; i <= 12; i++ {
		allocationExec(t, db, `INSERT INTO customers(id,tenant_id) VALUES ($1,'tenant')`, fmt.Sprint(i))
		allocationExec(t, db, `INSERT INTO ip_addresses(id,tenant_id,pool_id,address) VALUES ($1,'tenant','pool',$2)`, fmt.Sprint(i), fmt.Sprintf("100.64.1.%d", i+1))
	}
	repo := NewIPAMRepository(db)
	var wg sync.WaitGroup
	addresses := make(chan string, 12)
	for i := 1; i <= 12; i++ {
		wg.Add(1)
		go func(customer string) {
			defer wg.Done()
			addr, err := repo.ReleaseAndAssign(context.Background(), "tenant", "pool", customer)
			if err != nil || addr == nil {
				t.Errorf("customer %s: allocation = %#v, %v", customer, addr, err)
				return
			}
			addresses <- addr.Address
		}(fmt.Sprint(i))
	}
	wg.Wait()
	close(addresses)
	seen := make(map[string]bool)
	for address := range addresses {
		if seen[address] {
			t.Errorf("duplicate allocated IP %s", address)
		}
		seen[address] = true
	}
	if len(seen) != 12 {
		t.Fatalf("unique allocations=%d, want 12", len(seen))
	}
	var used int
	if err := db.QueryRow(context.Background(), `SELECT used_ips FROM ip_pools WHERE id='pool'`).Scan(&used); err != nil {
		t.Fatal(err)
	}
	if used != 12 {
		t.Fatalf("pool used=%d after 12 allocations, want 12", used)
	}
}

func TestIPAMConcurrentOverlappingPoolsCannotAssignSameAddress(t *testing.T) {
	db := allocationTestDB(t)
	allocationExec(t, db, `INSERT INTO customers(id,tenant_id) VALUES ('customer-a','tenant'),('customer-b','tenant');
		INSERT INTO ip_addresses(id,tenant_id,pool_id,address) VALUES ('a','tenant','pool','100.64.1.8'),('b','tenant','old-pool','100.64.1.8');
		CREATE FUNCTION delay_assignment() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN PERFORM pg_sleep(0.15); RETURN NEW; END $$;
		CREATE TRIGGER delay_assignment BEFORE UPDATE ON ip_addresses FOR EACH ROW EXECUTE FUNCTION delay_assignment()`)
	repo := NewIPAMRepository(db)
	start := make(chan struct{})
	var wg sync.WaitGroup
	allocated := make(chan string, 2)
	for i, pool := range []string{"pool", "old-pool"} {
		wg.Add(1)
		go func(customer, pool string) {
			defer wg.Done()
			<-start
			addr, err := repo.ReleaseAndAssign(context.Background(), "tenant", pool, customer)
			if err != nil {
				t.Errorf("allocation failed: %v", err)
				return
			}
			if addr != nil {
				allocated <- addr.Address
			}
		}(fmt.Sprintf("customer-%c", 'a'+i), pool)
	}
	close(start)
	wg.Wait()
	close(allocated)
	if len(allocated) != 1 {
		t.Fatalf("overlapping pools allocated %d copies of 100.64.1.8, want one", len(allocated))
	}
}

func TestIPAMRejectsConflictingExistingReservation(t *testing.T) {
	for _, conflict := range []string{"active session", "static customer", "other pool reservation"} {
		t.Run(conflict, func(t *testing.T) {
			db := allocationTestDB(t)
			allocationExec(t, db, `INSERT INTO customers(id,tenant_id) VALUES ('customer','tenant'),('other','tenant');
				INSERT INTO ip_addresses(id,tenant_id,pool_id,address,customer_id,status,assigned_at) VALUES ('current','tenant','pool','100.64.1.8','customer','assigned',now())`)
			switch conflict {
			case "active session":
				allocationExec(t, db, `INSERT INTO radius_sessions(tenant_id,customer_id,framed_ip,status) VALUES ('tenant','other','100.64.1.8','active')`)
			case "static customer":
				allocationExec(t, db, `UPDATE customers SET ip_address='100.64.1.8' WHERE id='other'`)
			case "other pool reservation":
				allocationExec(t, db, `INSERT INTO ip_addresses(id,tenant_id,pool_id,address,customer_id,status) VALUES ('conflict','tenant','old-pool','100.64.1.8','other','assigned')`)
			}
			addr, err := NewIPAMRepository(db).ReleaseAndAssign(context.Background(), "tenant", "pool", "customer")
			if err == nil || addr != nil {
				t.Fatalf("conflicting reservation reused: %#v, %v", addr, err)
			}
		})
	}
}

func TestIPAMManualAssignmentSharesAllocationLock(t *testing.T) {
	db := allocationTestDB(t)
	allocationExec(t, db, `INSERT INTO customers(id,tenant_id) VALUES ('automatic','tenant'),('manual','tenant');
		INSERT INTO ip_addresses(id,tenant_id,pool_id,address) VALUES ('automatic','tenant','pool','100.64.1.8'),('manual','tenant','old-pool','100.64.1.8');
		CREATE FUNCTION delay_assignment() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN PERFORM pg_sleep(0.15); RETURN NEW; END $$;
		CREATE TRIGGER delay_assignment BEFORE UPDATE ON ip_addresses FOR EACH ROW EXECUTE FUNCTION delay_assignment()`)
	repo := NewIPAMRepository(db)
	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-start
		if _, err := repo.ReleaseAndAssign(context.Background(), "tenant", "pool", "automatic"); err != nil {
			t.Errorf("automatic allocation: %v", err)
		}
	}()
	go func() {
		defer wg.Done()
		<-start
		// A conflict is expected if the automatic request acquires the shared
		// lock first. The final database invariant is checked below.
		_ = repo.AssignAddress(context.Background(), "tenant", "manual", "manual")
	}()
	close(start)
	wg.Wait()
	var count, used int
	if err := db.QueryRow(context.Background(), `SELECT count(*) FROM ip_addresses WHERE status='assigned'`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(context.Background(), `SELECT sum(used_ips) FROM ip_pools`).Scan(&used); err != nil {
		t.Fatal(err)
	}
	if count != 1 || used != 1 {
		t.Fatalf("concurrent manual/automatic reservation count=%d used=%d, want one", count, used)
	}
}

func TestIPAMManualReleasePreservesLiveReservation(t *testing.T) {
	db := allocationTestDB(t)
	allocationExec(t, db, `INSERT INTO customers(id,tenant_id) VALUES ('customer','tenant');
		INSERT INTO ip_addresses(id,tenant_id,pool_id,address,customer_id,status) VALUES ('live','tenant','pool','100.64.1.8','customer','assigned');
		UPDATE ip_pools SET used_ips=1 WHERE id='pool';
		INSERT INTO radius_sessions(tenant_id,customer_id,framed_ip,status) VALUES ('tenant','customer','100.64.1.8','active')`)
	repo := NewIPAMRepository(db)
	if err := repo.ReleaseAddress(context.Background(), "tenant", "live"); err == nil {
		t.Fatal("released address while NAS session remained active")
	}
	allocationExec(t, db, `UPDATE radius_sessions SET status='stopped'`)
	if err := repo.ReleaseAddress(context.Background(), "tenant", "live"); err != nil {
		t.Fatal(err)
	}
	var status string
	var used int
	if err := db.QueryRow(context.Background(), `SELECT status FROM ip_addresses WHERE id='live'`).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(context.Background(), `SELECT used_ips FROM ip_pools WHERE id='pool'`).Scan(&used); err != nil {
		t.Fatal(err)
	}
	if status != "available" || used != 0 {
		t.Fatalf("released status=%s used=%d, want available/0", status, used)
	}
}

func TestIPAMExhaustionKeepsPreviousReservation(t *testing.T) {
	db := allocationTestDB(t)
	allocationExec(t, db, `INSERT INTO customers(id,tenant_id) VALUES ('customer','tenant')`)
	allocationExec(t, db, `INSERT INTO ip_addresses(id,tenant_id,pool_id,address,customer_id,status,assigned_at) VALUES ('old','tenant','old-pool','100.64.0.8','customer','assigned',now())`)
	addr, err := NewIPAMRepository(db).ReleaseAndAssign(context.Background(), "tenant", "pool", "customer")
	if err != nil || addr != nil {
		t.Fatalf("exhausted allocation = %#v, %v", addr, err)
	}
	var customer, status string
	if err := db.QueryRow(context.Background(), `SELECT customer_id,status FROM ip_addresses WHERE id='old'`).Scan(&customer, &status); err != nil {
		t.Fatal(err)
	}
	if customer != "customer" || status != "assigned" {
		t.Fatalf("old reservation was released: %q %q", customer, status)
	}
}

func TestIPAMSkipsLiveAndReservedAddresses(t *testing.T) {
	db := allocationTestDB(t)
	allocationExec(t, db, `INSERT INTO customers(id,tenant_id,ip_address) VALUES ('customer','tenant',''),('static','tenant','100.64.1.3')`)
	for i := 2; i <= 5; i++ {
		allocationExec(t, db, `INSERT INTO ip_addresses(id,tenant_id,pool_id,address) VALUES ($1,'tenant','pool',$2)`, fmt.Sprint(i), fmt.Sprintf("100.64.1.%d", i))
	}
	allocationExec(t, db, `INSERT INTO radius_sessions(tenant_id,customer_id,framed_ip,status) VALUES ('tenant','other','100.64.1.2','active')`)
	allocationExec(t, db, `INSERT INTO ip_addresses(id,tenant_id,pool_id,address,customer_id,status) VALUES ('overlap','tenant','old-pool','100.64.1.4','other','assigned')`)
	addr, err := NewIPAMRepository(db).ReleaseAndAssign(context.Background(), "tenant", "pool", "customer")
	if err != nil || addr == nil || addr.Address != "100.64.1.5" {
		t.Fatalf("safe allocation = %#v, %v; want 100.64.1.5", addr, err)
	}
}

func TestIPAMReplacementKeepsLiveReservationInOldPool(t *testing.T) {
	db := allocationTestDB(t)
	allocationExec(t, db, `INSERT INTO customers(id,tenant_id) VALUES ('customer','tenant')`)
	allocationExec(t, db, `INSERT INTO ip_addresses(id,tenant_id,pool_id,address,customer_id,status,assigned_at) VALUES ('old','tenant','old-pool','100.64.0.8','customer','assigned',now())`)
	allocationExec(t, db, `INSERT INTO radius_sessions(tenant_id,customer_id,framed_ip,status) VALUES ('tenant','customer','100.64.0.8','active')`)
	allocationExec(t, db, `INSERT INTO ip_addresses(id,tenant_id,pool_id,address) VALUES ('new','tenant','pool','100.64.1.8')`)
	addr, err := NewIPAMRepository(db).ReleaseAndAssign(context.Background(), "tenant", "pool", "customer")
	if err != nil || addr == nil || addr.Address != "100.64.1.8" {
		t.Fatalf("replacement = %#v, %v", addr, err)
	}
	var status string
	if err := db.QueryRow(context.Background(), `SELECT status FROM ip_addresses WHERE id='old'`).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != "assigned" {
		t.Fatal("old live session lost its reservation")
	}
}
