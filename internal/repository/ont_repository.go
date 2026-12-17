package repository

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/candrasyahputra/radius-server/internal/model"
	"github.com/candrasyahputra/radius-server/internal/pkg/id"
)

var (
	ErrONTSerialConflict         = errors.New("Serial number ONT sudah terdaftar")
	ErrONTCustomerTenantMismatch = errors.New("Pelanggan ONT tidak ditemukan pada tenant ini")
	ErrONTAssignmentConflict     = errors.New("Penetapan ONT telah berubah atau pelanggan sudah memiliki ONT")
	ErrONTInvalidSerial          = errors.New("Serial number ONT wajib diisi")
)

type ONTRepository interface {
	Create(ctx context.Context, ont *model.ONT) error
	FindByID(ctx context.Context, tenantID, ontID string) (*model.ONT, error)
	Update(ctx context.Context, ont *model.ONT) error
	Delete(ctx context.Context, tenantID, ontID string) error
	List(ctx context.Context, tenantID string, filter ONTFilter) ([]model.ONT, int, error)
	FindByCustomerID(ctx context.Context, tenantID, customerID string) (*model.ONT, error)
	FindBySerialNumber(ctx context.Context, tenantID, serialNumber string) (*model.ONT, error)
	FindBySerialNumberGlobal(ctx context.Context, serialNumber string) (*model.ONT, error)
	FindByODPPortID(ctx context.Context, odpPortID string) (*model.ONT, error)
	UpdateCustomerByODPPortID(ctx context.Context, odpPortID string, customerID *string) error
	// FindUnprovisioned returns all active ONTs with a linked customer but not yet provisioned via GenieACS.
	FindUnprovisioned(ctx context.Context) ([]model.ONT, error)
	// FindAllSerialNumbers returns a set of all serial numbers for a tenant (used for discovery deduplication).
	FindAllSerialNumbers(ctx context.Context, tenantID string) (map[string]bool, error)
	// FindAllSerialNumbersGlobal returns all known serial numbers across ALL tenants.
	// Used so discovery never creates duplicate ONTs regardless of which tenant triggers the scan.
	FindAllSerialNumbersGlobal(ctx context.Context) (map[string]bool, error)
	// FindUnlinked returns all ONTs without a customer_id for a given tenant (discovered but not yet assigned).
	FindUnlinked(ctx context.Context, tenantID string) ([]model.ONT, error)
	// FindUnlinkedGlobal returns all ONTs without a customer_id across ALL tenants.
	FindUnlinkedGlobal(ctx context.Context) ([]model.ONT, error)
	// LinkToCustomer attaches an unlinked ONT, allowing discovered devices to
	// move from the discovery tenant to their verified customer's tenant.
	LinkToCustomer(ctx context.Context, ontID, customerID, tenantID string) error
	// ReplaceForCustomer atomically replaces a customer's expected ONT. An empty
	// oldONTID only attaches an unlinked device; it never detaches another device.
	ReplaceForCustomer(ctx context.Context, oldONTID, newONTID, customerID, tenantID string) error
	// CompletePPPoESync only acknowledges the credentials still stored for the
	// linked customer; a newer credential change remains pending.
	CompletePPPoESync(ctx context.Context, tenantID, ontID, expectedUsername, expectedPassword string) error
	// WithONTCommandLock holds the binding stable across a device command. The
	// callback uses the provided snapshot and must not query or write the database.
	WithONTCommandLock(ctx context.Context, tenantID, ontID string, command func(current *model.ONT) error) error
	// UnlinkFromCustomer detaches an ONT from its customer (device-replacement flow):
	// back to "discovered", port cleared, so it can be re-matched or cleaned up.
	UnlinkFromCustomer(ctx context.Context, ontID string) error
}

type ONTFilter struct {
	Search     string
	Status     string
	CustomerID string
	Page       int
	PerPage    int
}

type ontRepository struct {
	db *pgxpool.Pool
}

func NewONTRepository(db *pgxpool.Pool) ONTRepository {
	return &ontRepository{db: db}
}

// Serialize application writes even before the ownership migration is applied.
// Database constraints also protect writes from other processes afterwards.
func validateONTWrite(ctx context.Context, tx pgx.Tx, ont *model.ONT) error {
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, ont.SerialNumber); err != nil {
		return err
	}
	var exists bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM onts WHERE serial_number = $1 AND id <> $2)`, ont.SerialNumber, ont.ID).Scan(&exists); err != nil {
		return err
	}
	if exists {
		return ErrONTSerialConflict
	}
	if ont.CustomerID == nil {
		return nil
	}
	if err := lockONTCustomer(ctx, tx, *ont.CustomerID, ont.TenantID); err != nil {
		return err
	}
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM onts WHERE customer_id = $1 AND id <> $2)`, *ont.CustomerID, ont.ID).Scan(&exists); err != nil {
		return err
	}
	if exists {
		return ErrONTAssignmentConflict
	}
	return nil
}

func lockONTCustomer(ctx context.Context, tx pgx.Tx, customerID, tenantID string) error {
	var ownedID string
	err := tx.QueryRow(ctx, `SELECT id FROM customers WHERE id = $1 AND tenant_id = $2 FOR UPDATE`, customerID, tenantID).Scan(&ownedID)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrONTCustomerTenantMismatch
	}
	return err
}

func ontWriteError(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case "23505":
			if strings.Contains(pgErr.ConstraintName, "serial_number") {
				return ErrONTSerialConflict
			}
			if pgErr.ConstraintName == "onts_customer_id_unique" {
				return ErrONTAssignmentConflict
			}
		case "23503":
			if pgErr.ConstraintName == "onts_customer_tenant_fkey" || pgErr.ConstraintName == "onts_customer_id_fkey" {
				return ErrONTCustomerTenantMismatch
			}
		}
	}
	return err
}

func (r *ontRepository) Create(ctx context.Context, ont *model.ONT) error {
	ont.SerialNumber = strings.TrimSpace(ont.SerialNumber)
	if ont.SerialNumber == "" {
		return ErrONTInvalidSerial
	}
	tx, err := r.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	ont.ID = id.New()
	if err := validateONTWrite(ctx, tx, ont); err != nil {
		return err
	}
	now := time.Now().Truncate(time.Microsecond)
	ont.CreatedAt = now
	ont.UpdatedAt = now
	ont.PPPoESyncRequired = ont.CustomerID != nil

	query := `
		INSERT INTO onts (
			id, tenant_id, customer_id, odp_port_id, serial_number, model, vendor,
			mac_address, ip_address, last_known_wifi_ssid, last_known_wifi_password,
			last_known_wifi_security, last_known_wifi_source, last_known_wifi_updated_at,
			last_known_connected_hosts, last_known_connected_host_count,
			last_known_connected_hosts_source, last_known_connected_hosts_updated_at,
			rx_power, tx_power, status, notes, last_online_at, created_at, updated_at, pppoe_sync_required, acs_ownership_verified
		) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22,$23,$24,$25,$26,$27)
	`

	_, err = tx.Exec(ctx, query,
		ont.ID, ont.TenantID, ont.CustomerID, ont.ODPPortID,
		ont.SerialNumber, ont.Model, ont.Vendor,
		ont.MACAddress, ont.IPAddress, ont.LastKnownWiFiSSID, ont.LastKnownWiFiPassword,
		ont.LastKnownWiFiSecurity, ont.LastKnownWiFiSource, ont.LastKnownWiFiUpdatedAt,
		ont.LastKnownConnectedHosts, ont.LastKnownConnectedHostCount,
		ont.LastKnownConnectedHostsSource, ont.LastKnownConnectedHostsUpdatedAt,
		ont.RxPower, ont.TxPower, ont.Status, ont.Notes,
		ont.LastOnlineAt, ont.CreatedAt, ont.UpdatedAt, ont.PPPoESyncRequired, ont.ACSOwnershipVerified,
	)
	if err != nil {
		return ontWriteError(err)
	}
	return ontWriteError(tx.Commit(ctx))
}

func (r *ontRepository) FindByID(ctx context.Context, tenantID, ontID string) (*model.ONT, error) {
	query := `
		SELECT o.id, o.tenant_id, o.customer_id, o.odp_port_id, o.serial_number,
		       o.model, o.vendor, o.mac_address, o.ip_address, o.last_known_wifi_ssid,
		       o.last_known_wifi_password, o.last_known_wifi_security, o.last_known_wifi_source,
		       o.last_known_wifi_updated_at, o.last_known_connected_hosts,
		       o.last_known_connected_host_count, o.last_known_connected_hosts_source,
		       o.last_known_connected_hosts_updated_at, o.rx_power, o.tx_power,
		       o.status, o.notes, o.last_online_at, o.provisioned_at, o.created_at, o.updated_at, o.pppoe_sync_required, o.acs_ownership_verified,
		       c.id, COALESCE(c.tenant_id,''), COALESCE(c.customer_code,''), COALESCE(c.name,''),
		       COALESCE(c.nik,''), COALESCE(c.phone,''), COALESCE(c.email,''), COALESCE(c.address,''),
		       c.latitude, c.longitude, COALESCE(c.connection_type,''), COALESCE(c.pppoe_username,''),
		       COALESCE(c.pppoe_password,''), COALESCE(c.ip_address,''), c.package_id, c.router_id,
		       c.odp_port_id, COALESCE(c.join_date,'0001-01-01'::date), COALESCE(c.billing_date,0),
		       COALESCE(c.billing_type,'fixed'), COALESCE(c.billing_deadline,20), c.custom_price,
		       COALESCE(c.discount,0), COALESCE(c.additional_fee,0), COALESCE(c.fee_description,''),
		       COALESCE(c.status,''), c.isolated_at, COALESCE(c.notes,''),
		       COALESCE(c.created_at,'0001-01-01 00:00:00+00'::timestamptz),
		       COALESCE(c.updated_at,'0001-01-01 00:00:00+00'::timestamptz)
		FROM onts o
		LEFT JOIN customers c ON c.id = o.customer_id AND c.tenant_id = o.tenant_id
		WHERE o.id = $1 AND o.tenant_id = $2
		LIMIT 1
	`

	var ont model.ONT
	var cust model.Customer
	var custID *string
	err := r.db.QueryRow(ctx, query, ontID, tenantID).Scan(
		&ont.ID, &ont.TenantID, &ont.CustomerID, &ont.ODPPortID,
		&ont.SerialNumber, &ont.Model, &ont.Vendor,
		&ont.MACAddress, &ont.IPAddress, &ont.LastKnownWiFiSSID,
		&ont.LastKnownWiFiPassword, &ont.LastKnownWiFiSecurity, &ont.LastKnownWiFiSource,
		&ont.LastKnownWiFiUpdatedAt, &ont.LastKnownConnectedHosts,
		&ont.LastKnownConnectedHostCount, &ont.LastKnownConnectedHostsSource,
		&ont.LastKnownConnectedHostsUpdatedAt, &ont.RxPower, &ont.TxPower,
		&ont.Status, &ont.Notes, &ont.LastOnlineAt, &ont.ProvisionedAt,
		&ont.CreatedAt, &ont.UpdatedAt, &ont.PPPoESyncRequired, &ont.ACSOwnershipVerified,
		&custID, &cust.TenantID, &cust.CustomerCode, &cust.Name, &cust.NIK,
		&cust.Phone, &cust.Email, &cust.Address, &cust.Latitude, &cust.Longitude,
		&cust.ConnectionType, &cust.PPPoEUsername, &cust.PPPoEPassword,
		&cust.IPAddress, &cust.PackageID, &cust.RouterID, &cust.ODPPortID,
		&cust.JoinDate, &cust.BillingDate, &cust.BillingType, &cust.BillingDeadline,
		&cust.CustomPrice, &cust.Discount, &cust.AdditionalFee, &cust.FeeDescription,
		&cust.Status, &cust.IsolatedAt, &cust.Notes, &cust.CreatedAt, &cust.UpdatedAt,
	)
	if err != nil {
		if err == pgx.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	if custID != nil {
		cust.ID = *custID
		ont.Customer = &cust
	}
	return &ont, nil
}

func (r *ontRepository) Update(ctx context.Context, ont *model.ONT) error {
	ont.SerialNumber = strings.TrimSpace(ont.SerialNumber)
	if ont.SerialNumber == "" {
		return ErrONTInvalidSerial
	}
	tx, err := r.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err := validateONTWrite(ctx, tx, ont); err != nil {
		return err
	}
	expectedUpdatedAt := ont.UpdatedAt
	updatedAt := time.Now().Truncate(time.Microsecond)

	query := `
		UPDATE onts SET
			customer_id = $1, odp_port_id = $2, serial_number = $3, model = $4,
			vendor = $5, mac_address = $6, ip_address = $7, last_known_wifi_ssid = $8,
			last_known_wifi_password = $9, last_known_wifi_security = $10,
			last_known_wifi_source = $11, last_known_wifi_updated_at = $12,
			last_known_connected_hosts = $13, last_known_connected_host_count = $14,
			last_known_connected_hosts_source = $15, last_known_connected_hosts_updated_at = $16,
			rx_power = $17, tx_power = $18, status = $19, notes = $20,
			last_online_at = $21, provisioned_at = $22, updated_at = $23, pppoe_sync_required = $26,
			acs_ownership_verified = CASE WHEN serial_number IS DISTINCT FROM $3::varchar THEN FALSE ELSE $28 END
		WHERE id = $24 AND tenant_id = $25 AND updated_at = $27
		RETURNING acs_ownership_verified
	`

	var ownershipVerified bool
	err = tx.QueryRow(ctx, query,
		ont.CustomerID, ont.ODPPortID, ont.SerialNumber, ont.Model,
		ont.Vendor, ont.MACAddress, ont.IPAddress, ont.LastKnownWiFiSSID,
		ont.LastKnownWiFiPassword, ont.LastKnownWiFiSecurity, ont.LastKnownWiFiSource,
		ont.LastKnownWiFiUpdatedAt, ont.LastKnownConnectedHosts, ont.LastKnownConnectedHostCount,
		ont.LastKnownConnectedHostsSource, ont.LastKnownConnectedHostsUpdatedAt,
		ont.RxPower, ont.TxPower, ont.Status, ont.Notes,
		ont.LastOnlineAt, ont.ProvisionedAt, updatedAt,
		ont.ID, ont.TenantID, ont.PPPoESyncRequired, expectedUpdatedAt, ont.ACSOwnershipVerified,
	).Scan(&ownershipVerified)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrONTAssignmentConflict
	}
	if err != nil {
		return ontWriteError(err)
	}
	if err := tx.Commit(ctx); err != nil {
		return ontWriteError(err)
	}
	ont.UpdatedAt = updatedAt
	ont.ACSOwnershipVerified = ownershipVerified
	return nil
}

func (r *ontRepository) Delete(ctx context.Context, tenantID, ontID string) error {
	query := `DELETE FROM onts WHERE id = $1 AND tenant_id = $2`
	_, err := r.db.Exec(ctx, query, ontID, tenantID)
	return err
}

func (r *ontRepository) List(ctx context.Context, tenantID string, filter ONTFilter) ([]model.ONT, int, error) {
	var conditions []string
	var args []interface{}
	argIdx := 1

	conditions = append(conditions, fmt.Sprintf("o.tenant_id = $%d", argIdx))
	args = append(args, tenantID)
	argIdx++

	if filter.Search != "" {
		conditions = append(conditions, fmt.Sprintf("(o.serial_number ILIKE $%d OR o.mac_address ILIKE $%d OR c.name ILIKE $%d)", argIdx, argIdx, argIdx))
		args = append(args, "%"+filter.Search+"%")
		argIdx++
	}

	if filter.Status != "" {
		conditions = append(conditions, fmt.Sprintf("o.status = $%d", argIdx))
		args = append(args, filter.Status)
		argIdx++
	}

	if filter.CustomerID != "" {
		conditions = append(conditions, fmt.Sprintf("o.customer_id = $%d", argIdx))
		args = append(args, filter.CustomerID)
		argIdx++
	}

	where := "WHERE " + strings.Join(conditions, " AND ")

	countQuery := fmt.Sprintf("SELECT COUNT(*) FROM onts o LEFT JOIN customers c ON c.id = o.customer_id AND c.tenant_id = o.tenant_id %s", where)
	var total int
	if err := r.db.QueryRow(ctx, countQuery, args...).Scan(&total); err != nil {
		return nil, 0, err
	}

	if filter.PerPage <= 0 {
		filter.PerPage = 20
	}
	if filter.Page <= 0 {
		filter.Page = 1
	}
	offset := (filter.Page - 1) * filter.PerPage

	dataQuery := fmt.Sprintf(`
		SELECT o.id, o.tenant_id, o.customer_id, o.odp_port_id, o.serial_number,
		       o.model, o.vendor, o.mac_address, o.ip_address, o.last_known_wifi_ssid,
		       o.last_known_wifi_password, o.last_known_wifi_security, o.last_known_wifi_source,
		       o.last_known_wifi_updated_at, o.last_known_connected_hosts,
		       o.last_known_connected_host_count, o.last_known_connected_hosts_source,
		       o.last_known_connected_hosts_updated_at, o.rx_power, o.tx_power,
		       o.status, o.notes, o.last_online_at, o.provisioned_at, o.created_at, o.updated_at, o.pppoe_sync_required, o.acs_ownership_verified,
		       c.id, COALESCE(c.tenant_id,''), COALESCE(c.customer_code,''), COALESCE(c.name,''),
		       COALESCE(c.nik,''), COALESCE(c.phone,''), COALESCE(c.email,''), COALESCE(c.address,''),
		       c.latitude, c.longitude, COALESCE(c.connection_type,''), COALESCE(c.pppoe_username,''),
		       COALESCE(c.pppoe_password,''), COALESCE(c.ip_address,''), c.package_id, c.router_id,
		       c.odp_port_id, COALESCE(c.join_date,'0001-01-01'::date), COALESCE(c.billing_date,0),
		       COALESCE(c.billing_type,'fixed'), COALESCE(c.billing_deadline,20), c.custom_price,
		       COALESCE(c.discount,0), COALESCE(c.additional_fee,0), COALESCE(c.fee_description,''),
		       COALESCE(c.status,''), c.isolated_at, COALESCE(c.notes,''),
		       COALESCE(c.created_at,'0001-01-01 00:00:00+00'::timestamptz),
		       COALESCE(c.updated_at,'0001-01-01 00:00:00+00'::timestamptz)
		FROM onts o
		LEFT JOIN customers c ON c.id = o.customer_id AND c.tenant_id = o.tenant_id
		%s
		ORDER BY o.created_at DESC
		LIMIT $%d OFFSET $%d
	`, where, argIdx, argIdx+1)

	args = append(args, filter.PerPage, offset)

	rows, err := r.db.Query(ctx, dataQuery, args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()

	var onts []model.ONT
	for rows.Next() {
		var ont model.ONT
		var cust model.Customer
		var custID *string
		if err := rows.Scan(
			&ont.ID, &ont.TenantID, &ont.CustomerID, &ont.ODPPortID,
			&ont.SerialNumber, &ont.Model, &ont.Vendor,
			&ont.MACAddress, &ont.IPAddress, &ont.LastKnownWiFiSSID,
			&ont.LastKnownWiFiPassword, &ont.LastKnownWiFiSecurity, &ont.LastKnownWiFiSource,
			&ont.LastKnownWiFiUpdatedAt, &ont.LastKnownConnectedHosts,
			&ont.LastKnownConnectedHostCount, &ont.LastKnownConnectedHostsSource,
			&ont.LastKnownConnectedHostsUpdatedAt, &ont.RxPower, &ont.TxPower,
			&ont.Status, &ont.Notes, &ont.LastOnlineAt, &ont.ProvisionedAt,
			&ont.CreatedAt, &ont.UpdatedAt, &ont.PPPoESyncRequired, &ont.ACSOwnershipVerified,
			&custID, &cust.TenantID, &cust.CustomerCode, &cust.Name, &cust.NIK,
			&cust.Phone, &cust.Email, &cust.Address, &cust.Latitude, &cust.Longitude,
			&cust.ConnectionType, &cust.PPPoEUsername, &cust.PPPoEPassword,
			&cust.IPAddress, &cust.PackageID, &cust.RouterID, &cust.ODPPortID,
			&cust.JoinDate, &cust.BillingDate, &cust.BillingType, &cust.BillingDeadline,
			&cust.CustomPrice, &cust.Discount, &cust.AdditionalFee, &cust.FeeDescription,
			&cust.Status, &cust.IsolatedAt, &cust.Notes, &cust.CreatedAt, &cust.UpdatedAt,
		); err != nil {
			return nil, 0, err
		}
		if custID != nil {
			cust.ID = *custID
			ont.Customer = &cust
		}
		onts = append(onts, ont)
	}

	return onts, total, rows.Err()
}

func (r *ontRepository) FindByCustomerID(ctx context.Context, tenantID, customerID string) (*model.ONT, error) {
	query := `
		SELECT id, tenant_id, customer_id, odp_port_id, serial_number, model, vendor,
		       mac_address, ip_address, last_known_wifi_ssid, last_known_wifi_password,
		       last_known_wifi_security, last_known_wifi_source, last_known_wifi_updated_at,
		       last_known_connected_hosts, last_known_connected_host_count,
		       last_known_connected_hosts_source, last_known_connected_hosts_updated_at,
		       rx_power, tx_power, status, notes, last_online_at, provisioned_at,
		       created_at, updated_at, pppoe_sync_required, acs_ownership_verified
		FROM onts
		WHERE customer_id = $1 AND tenant_id = $2
		LIMIT 1
	`

	var ont model.ONT
	err := r.db.QueryRow(ctx, query, customerID, tenantID).Scan(
		&ont.ID, &ont.TenantID, &ont.CustomerID, &ont.ODPPortID,
		&ont.SerialNumber, &ont.Model, &ont.Vendor,
		&ont.MACAddress, &ont.IPAddress, &ont.LastKnownWiFiSSID,
		&ont.LastKnownWiFiPassword, &ont.LastKnownWiFiSecurity, &ont.LastKnownWiFiSource,
		&ont.LastKnownWiFiUpdatedAt, &ont.LastKnownConnectedHosts,
		&ont.LastKnownConnectedHostCount, &ont.LastKnownConnectedHostsSource,
		&ont.LastKnownConnectedHostsUpdatedAt, &ont.RxPower, &ont.TxPower,
		&ont.Status, &ont.Notes, &ont.LastOnlineAt, &ont.ProvisionedAt,
		&ont.CreatedAt, &ont.UpdatedAt, &ont.PPPoESyncRequired, &ont.ACSOwnershipVerified,
	)
	if err != nil {
		if err == pgx.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	return &ont, nil
}

func (r *ontRepository) FindBySerialNumber(ctx context.Context, tenantID, serialNumber string) (*model.ONT, error) {
	query := `
		SELECT id, tenant_id, customer_id, odp_port_id, serial_number, model, vendor,
		       mac_address, ip_address, last_known_wifi_ssid, last_known_wifi_password,
		       last_known_wifi_security, last_known_wifi_source, last_known_wifi_updated_at,
		       last_known_connected_hosts, last_known_connected_host_count,
		       last_known_connected_hosts_source, last_known_connected_hosts_updated_at,
		       rx_power, tx_power, status, notes, last_online_at, provisioned_at,
		       created_at, updated_at, pppoe_sync_required, acs_ownership_verified
		FROM onts
		WHERE serial_number = $1 AND tenant_id = $2
		LIMIT 1
	`

	var ont model.ONT
	err := r.db.QueryRow(ctx, query, serialNumber, tenantID).Scan(
		&ont.ID, &ont.TenantID, &ont.CustomerID, &ont.ODPPortID,
		&ont.SerialNumber, &ont.Model, &ont.Vendor,
		&ont.MACAddress, &ont.IPAddress, &ont.LastKnownWiFiSSID,
		&ont.LastKnownWiFiPassword, &ont.LastKnownWiFiSecurity, &ont.LastKnownWiFiSource,
		&ont.LastKnownWiFiUpdatedAt, &ont.LastKnownConnectedHosts,
		&ont.LastKnownConnectedHostCount, &ont.LastKnownConnectedHostsSource,
		&ont.LastKnownConnectedHostsUpdatedAt, &ont.RxPower, &ont.TxPower,
		&ont.Status, &ont.Notes, &ont.LastOnlineAt, &ont.ProvisionedAt,
		&ont.CreatedAt, &ont.UpdatedAt, &ont.PPPoESyncRequired, &ont.ACSOwnershipVerified,
	)
	if err != nil {
		if err == pgx.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	return &ont, nil
}

// FindBySerialNumberGlobal fails closed on ambiguous legacy registrations.
func (r *ontRepository) FindBySerialNumberGlobal(ctx context.Context, serialNumber string) (*model.ONT, error) {
	rows, err := r.db.Query(ctx, `
		SELECT id, tenant_id, customer_id, odp_port_id, serial_number, model, vendor,
		       mac_address, ip_address, last_known_wifi_ssid, last_known_wifi_password,
		       last_known_wifi_security, last_known_wifi_source, last_known_wifi_updated_at,
		       last_known_connected_hosts, last_known_connected_host_count,
		       last_known_connected_hosts_source, last_known_connected_hosts_updated_at,
		       rx_power, tx_power, status, notes, last_online_at, provisioned_at,
		       created_at, updated_at, pppoe_sync_required, acs_ownership_verified
		FROM onts WHERE serial_number = $1 ORDER BY id LIMIT 2`, serialNumber)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result *model.ONT
	for rows.Next() {
		if result != nil {
			return nil, ErrONTSerialConflict
		}
		var ont model.ONT
		if err := rows.Scan(
			&ont.ID, &ont.TenantID, &ont.CustomerID, &ont.ODPPortID,
			&ont.SerialNumber, &ont.Model, &ont.Vendor, &ont.MACAddress, &ont.IPAddress,
			&ont.LastKnownWiFiSSID, &ont.LastKnownWiFiPassword, &ont.LastKnownWiFiSecurity,
			&ont.LastKnownWiFiSource, &ont.LastKnownWiFiUpdatedAt, &ont.LastKnownConnectedHosts,
			&ont.LastKnownConnectedHostCount, &ont.LastKnownConnectedHostsSource,
			&ont.LastKnownConnectedHostsUpdatedAt, &ont.RxPower, &ont.TxPower,
			&ont.Status, &ont.Notes, &ont.LastOnlineAt, &ont.ProvisionedAt,
			&ont.CreatedAt, &ont.UpdatedAt, &ont.PPPoESyncRequired, &ont.ACSOwnershipVerified,
		); err != nil {
			return nil, err
		}
		result = &ont
	}
	return result, rows.Err()
}

func (r *ontRepository) FindByODPPortID(ctx context.Context, odpPortID string) (*model.ONT, error) {
	query := `
		SELECT id, tenant_id, customer_id, odp_port_id, serial_number, model, vendor,
		       mac_address, ip_address, last_known_wifi_ssid, last_known_wifi_password,
		       last_known_wifi_security, last_known_wifi_source, last_known_wifi_updated_at,
		       last_known_connected_hosts, last_known_connected_host_count,
		       last_known_connected_hosts_source, last_known_connected_hosts_updated_at,
		       rx_power, tx_power, status, notes, last_online_at, provisioned_at,
		       created_at, updated_at, pppoe_sync_required, acs_ownership_verified
		FROM onts
		WHERE odp_port_id = $1
		LIMIT 1
	`

	var ont model.ONT
	err2 := r.db.QueryRow(ctx, query, odpPortID).Scan(
		&ont.ID, &ont.TenantID, &ont.CustomerID, &ont.ODPPortID,
		&ont.SerialNumber, &ont.Model, &ont.Vendor,
		&ont.MACAddress, &ont.IPAddress, &ont.LastKnownWiFiSSID,
		&ont.LastKnownWiFiPassword, &ont.LastKnownWiFiSecurity, &ont.LastKnownWiFiSource,
		&ont.LastKnownWiFiUpdatedAt, &ont.LastKnownConnectedHosts,
		&ont.LastKnownConnectedHostCount, &ont.LastKnownConnectedHostsSource,
		&ont.LastKnownConnectedHostsUpdatedAt, &ont.RxPower, &ont.TxPower,
		&ont.Status, &ont.Notes, &ont.LastOnlineAt, &ont.ProvisionedAt,
		&ont.CreatedAt, &ont.UpdatedAt, &ont.PPPoESyncRequired, &ont.ACSOwnershipVerified,
	)
	if err2 != nil {
		if err2 == pgx.ErrNoRows {
			return nil, nil
		}
		return nil, err2
	}
	return &ont, nil
}

func (r *ontRepository) UpdateCustomerByODPPortID(ctx context.Context, odpPortID string, customerID *string) error {
	ont, err := r.FindByODPPortID(ctx, odpPortID)
	if err != nil || ont == nil {
		return err
	}
	changed := (ont.CustomerID == nil) != (customerID == nil) ||
		(ont.CustomerID != nil && customerID != nil && *ont.CustomerID != *customerID)
	ont.CustomerID = customerID
	if changed {
		ont.ProvisionedAt = nil
		ont.PPPoESyncRequired = customerID != nil
		ont.LastKnownWiFiSSID = nil
		ont.LastKnownWiFiPassword = nil
		ont.LastKnownWiFiSecurity = nil
		ont.LastKnownWiFiSource = nil
		ont.LastKnownWiFiUpdatedAt = nil
		ont.LastKnownConnectedHosts = nil
		ont.LastKnownConnectedHostCount = nil
		ont.LastKnownConnectedHostsSource = nil
		ont.LastKnownConnectedHostsUpdatedAt = nil
	}
	return r.Update(ctx, ont)
}

// FindUnprovisioned returns all active ONTs linked to a customer but not yet provisioned via GenieACS.
func (r *ontRepository) FindUnprovisioned(ctx context.Context) ([]model.ONT, error) {
	query := `
		SELECT id, tenant_id, serial_number
		FROM onts
		WHERE customer_id IS NOT NULL
		  AND provisioned_at IS NULL
		  AND status = 'active'
		ORDER BY created_at ASC
		LIMIT 200
	`

	rows, err := r.db.Query(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var onts []model.ONT
	for rows.Next() {
		var ont model.ONT
		if err := rows.Scan(&ont.ID, &ont.TenantID, &ont.SerialNumber); err != nil {
			return nil, err
		}
		onts = append(onts, ont)
	}
	return onts, nil
}

// FindAllSerialNumbers returns a set of all serial numbers registered for a tenant.
// Used for O(1) deduplication during auto-discovery.
func (r *ontRepository) FindAllSerialNumbers(ctx context.Context, tenantID string) (map[string]bool, error) {
	query := `SELECT serial_number FROM onts WHERE tenant_id = $1`
	rows, err := r.db.Query(ctx, query, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	result := make(map[string]bool)
	for rows.Next() {
		var serial string
		if err := rows.Scan(&serial); err != nil {
			return nil, err
		}
		result[serial] = true
	}
	return result, nil
}

// FindUnlinked returns ONTs that have no customer_id yet (status="discovered").
// Used for auto-matching by PPPoE username.
func (r *ontRepository) FindUnlinked(ctx context.Context, tenantID string) ([]model.ONT, error) {
	query := `
		SELECT id, tenant_id, serial_number, updated_at
		FROM onts
		WHERE tenant_id = $1 AND customer_id IS NULL
		ORDER BY created_at ASC
		LIMIT 500
	`
	rows, err := r.db.Query(ctx, query, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var onts []model.ONT
	for rows.Next() {
		var ont model.ONT
		if err := rows.Scan(&ont.ID, &ont.TenantID, &ont.SerialNumber, &ont.UpdatedAt); err != nil {
			return nil, err
		}
		onts = append(onts, ont)
	}
	return onts, rows.Err()
}

// FindAllSerialNumbersGlobal returns all known serial numbers across ALL tenants.
// Prevents duplicate ONT entries when the same device is discovered by multiple tenants.
func (r *ontRepository) FindAllSerialNumbersGlobal(ctx context.Context) (map[string]bool, error) {
	query := `SELECT serial_number FROM onts`
	rows, err := r.db.Query(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	result := make(map[string]bool)
	for rows.Next() {
		var serial string
		if err := rows.Scan(&serial); err != nil {
			return nil, err
		}
		result[serial] = true
	}
	return result, nil
}

// FindUnlinkedGlobal returns all ONTs without a customer_id across ALL tenants.
// Used by global AutoMatchONTs so cross-tenant ONTs are not missed.
func (r *ontRepository) FindUnlinkedGlobal(ctx context.Context) ([]model.ONT, error) {
	query := `
		SELECT id, tenant_id, serial_number, updated_at
		FROM onts
		WHERE customer_id IS NULL
		ORDER BY created_at ASC
		LIMIT 500
	`
	rows, err := r.db.Query(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var onts []model.ONT
	for rows.Next() {
		var ont model.ONT
		if err := rows.Scan(&ont.ID, &ont.TenantID, &ont.SerialNumber, &ont.UpdatedAt); err != nil {
			return nil, err
		}
		onts = append(onts, ont)
	}
	return onts, rows.Err()
}

// LinkToCustomer attaches an unlinked device without replacing an existing binding.
func (r *ontRepository) LinkToCustomer(ctx context.Context, ontID, customerID, tenantID string) error {
	return r.ReplaceForCustomer(ctx, "", ontID, customerID, tenantID)
}

func (r *ontRepository) ReplaceForCustomer(ctx context.Context, oldONTID, newONTID, customerID, tenantID string) error {
	if newONTID == "" || oldONTID == newONTID {
		return ErrONTAssignmentConflict
	}
	tx, err := r.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err := lockONTCustomer(ctx, tx, customerID, tenantID); err != nil {
		return err
	}
	// Lock both devices in a stable order. A competing replacement must observe
	// the committed binding before it can detach either device.
	rows, err := tx.Query(ctx, `SELECT id, tenant_id, customer_id, status FROM onts WHERE id IN ($1,$2) ORDER BY id FOR UPDATE`, oldONTID, newONTID)
	if err != nil {
		return err
	}
	devices := make(map[string]model.ONT)
	for rows.Next() {
		var ont model.ONT
		if err := rows.Scan(&ont.ID, &ont.TenantID, &ont.CustomerID, &ont.Status); err != nil {
			rows.Close()
			return err
		}
		devices[ont.ID] = ont
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	newONT, ok := devices[newONTID]
	if !ok {
		return ErrONTAssignmentConflict
	}
	if newONT.CustomerID != nil {
		// Retried initial links are safe; a replacement must still match the
		// caller's expected old binding and cannot quietly become a no-op.
		if oldONTID == "" && newONT.TenantID == tenantID && *newONT.CustomerID == customerID {
			return ontWriteError(tx.Commit(ctx))
		}
		return ErrONTAssignmentConflict
	}
	if newONT.TenantID != tenantID && newONT.Status != "discovered" {
		return ErrONTAssignmentConflict
	}
	if oldONTID != "" {
		oldONT, ok := devices[oldONTID]
		if !ok || oldONT.TenantID != tenantID || oldONT.CustomerID == nil || *oldONT.CustomerID != customerID {
			return ErrONTAssignmentConflict
		}
	}
	var existingID string
	err = tx.QueryRow(ctx, `SELECT id FROM onts WHERE customer_id = $1 AND id <> $2 ORDER BY id LIMIT 1`, customerID, newONTID).Scan(&existingID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if (oldONTID == "" && err == nil) || (oldONTID != "" && (err != nil || existingID != oldONTID)) {
		return ErrONTAssignmentConflict
	}
	if oldONTID != "" {
		_, err = tx.Exec(ctx, `UPDATE onts SET customer_id = NULL, odp_port_id = NULL,
			status = 'discovered', provisioned_at = NULL, pppoe_sync_required = FALSE, updated_at = NOW(),
			last_known_wifi_ssid = NULL, last_known_wifi_password = NULL,
			last_known_wifi_security = NULL, last_known_wifi_source = NULL, last_known_wifi_updated_at = NULL,
			last_known_connected_hosts = NULL, last_known_connected_host_count = NULL,
			last_known_connected_hosts_source = NULL, last_known_connected_hosts_updated_at = NULL
			WHERE id = $1`, oldONTID)
		if err != nil {
			return ontWriteError(err)
		}
	}
	_, err = tx.Exec(ctx, `UPDATE onts SET customer_id = $1,
		odp_port_id = CASE WHEN tenant_id = $2 THEN odp_port_id ELSE NULL END, tenant_id = $2,
		status = 'active', provisioned_at = NULL, pppoe_sync_required = FALSE, updated_at = NOW(),
		last_known_wifi_ssid = NULL, last_known_wifi_password = NULL,
		last_known_wifi_security = NULL, last_known_wifi_source = NULL, last_known_wifi_updated_at = NULL,
		last_known_connected_hosts = NULL, last_known_connected_host_count = NULL,
		last_known_connected_hosts_source = NULL, last_known_connected_hosts_updated_at = NULL
		WHERE id = $3`, customerID, tenantID, newONTID)
	if err != nil {
		return ontWriteError(err)
	}
	return ontWriteError(tx.Commit(ctx))
}

func (r *ontRepository) CompletePPPoESync(ctx context.Context, tenantID, ontID, expectedUsername, expectedPassword string) error {
	tx, err := r.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var customerID *string
	err = tx.QueryRow(ctx, `SELECT customer_id FROM onts WHERE id = $1 AND tenant_id = $2`, ontID, tenantID).Scan(&customerID)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && customerID == nil) {
		return ErrONTAssignmentConflict
	}
	if err != nil {
		return err
	}
	var username, password string
	err = tx.QueryRow(ctx, `SELECT COALESCE(pppoe_username,''), COALESCE(pppoe_password,'') FROM customers WHERE id = $1 AND tenant_id = $2 FOR UPDATE`, *customerID, tenantID).Scan(&username, &password)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrONTCustomerTenantMismatch
	}
	if err != nil {
		return err
	}
	if username != expectedUsername || password != expectedPassword {
		return ErrONTAssignmentConflict
	}
	result, err := tx.Exec(ctx, `UPDATE onts SET pppoe_sync_required = FALSE, provisioned_at = NULL, updated_at = clock_timestamp() WHERE id = $1 AND tenant_id = $2 AND customer_id = $3`, ontID, tenantID, *customerID)
	if err != nil {
		return ontWriteError(err)
	}
	if result.RowsAffected() != 1 {
		return ErrONTAssignmentConflict
	}
	return ontWriteError(tx.Commit(ctx))
}

func (r *ontRepository) WithONTCommandLock(ctx context.Context, tenantID, ontID string, command func(current *model.ONT) error) error {
	tx, err := r.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	// Do not lock the customer here: customer updates already lock customer then
	// ONT. Read the snapshot on this connection so waiting commands cannot exhaust
	// the pool before the active callback obtains its binding snapshot.
	var current model.ONT
	err = tx.QueryRow(ctx, `SELECT id, tenant_id, serial_number, customer_id, updated_at, pppoe_sync_required, acs_ownership_verified FROM onts WHERE id = $1 AND tenant_id = $2 FOR UPDATE`, ontID, tenantID).Scan(&current.ID, &current.TenantID, &current.SerialNumber, &current.CustomerID, &current.UpdatedAt, &current.PPPoESyncRequired, &current.ACSOwnershipVerified)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrONTAssignmentConflict
	}
	if err != nil {
		return err
	}
	if err := command(&current); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// UnlinkFromCustomer melepas ONT dari pelanggannya (skenario ganti perangkat).
// Status kembali "discovered" dan provisioned_at dikosongkan supaya bila ONT
// ini dipakai lagi, provisioning berjalan ulang untuk pelanggan barunya.
func (r *ontRepository) UnlinkFromCustomer(ctx context.Context, ontID string) error {
	query := `
		UPDATE onts
		SET customer_id = NULL, odp_port_id = NULL, status = 'discovered', provisioned_at = NULL, pppoe_sync_required = FALSE, updated_at = NOW()
		    , last_known_wifi_ssid = NULL, last_known_wifi_password = NULL,
		    last_known_wifi_security = NULL, last_known_wifi_source = NULL, last_known_wifi_updated_at = NULL,
		    last_known_connected_hosts = NULL, last_known_connected_host_count = NULL,
		    last_known_connected_hosts_source = NULL, last_known_connected_hosts_updated_at = NULL
		WHERE id = $1
	`
	_, err := r.db.Exec(ctx, query, ontID)
	return err
}
