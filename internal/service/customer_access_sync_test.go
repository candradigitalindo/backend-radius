package service

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/candrasyahputra/radius-server/internal/config"
	"github.com/candrasyahputra/radius-server/internal/model"
	"github.com/candrasyahputra/radius-server/internal/pkg/genieacs"
	"github.com/candrasyahputra/radius-server/internal/repository"
)

type accessSyncCustomerRepo struct {
	repository.CustomerRepository
	customer  model.Customer
	ont       *accessSyncONTRepo
	updateErr error
	persisted bool
}

func (r *accessSyncCustomerRepo) FindByID(context.Context, string, string) (*model.Customer, error) {
	copy := r.customer
	return &copy, nil
}

func (r *accessSyncCustomerRepo) Update(_ context.Context, customer *model.Customer) error {
	if r.updateErr != nil {
		return r.updateErr
	}
	if r.ont != nil && (r.customer.PPPoEUsername != customer.PPPoEUsername || r.customer.PPPoEPassword != customer.PPPoEPassword) {
		r.ont.ont.PPPoESyncRequired = true
		r.ont.ont.ProvisionedAt = nil
	}
	r.customer = *customer
	r.persisted = true
	return nil
}

type accessSyncONTRepo struct {
	repository.ONTRepository
	ont                     model.ONT
	customer                *accessSyncCustomerRepo
	completed               int
	completeErr             error
	currentCustomerOverride *model.Customer
}

func (r *accessSyncONTRepo) FindByID(context.Context, string, string) (*model.ONT, error) {
	copy := r.ont
	customer := r.customer.customer
	if r.currentCustomerOverride != nil {
		customer = *r.currentCustomerOverride
	}
	copy.Customer = &customer
	return &copy, nil
}

func (r *accessSyncONTRepo) FindByCustomerID(ctx context.Context, tenantID, customerID string) (*model.ONT, error) {
	return r.FindByID(ctx, tenantID, r.ont.ID)
}

func (r *accessSyncONTRepo) FindBySerialNumberGlobal(ctx context.Context, serial string) (*model.ONT, error) {
	return r.FindByID(ctx, r.ont.TenantID, r.ont.ID)
}

func (r *accessSyncONTRepo) WithONTCommandLock(_ context.Context, tenantID, ontID string, command func(current *model.ONT) error) error {
	current := r.ont
	return command(&current)
}

func (r *accessSyncONTRepo) CompletePPPoESync(_ context.Context, tenantID, ontID, username, password string) error {
	if r.completeErr != nil {
		return r.completeErr
	}
	if username != r.customer.customer.PPPoEUsername || password != r.customer.customer.PPPoEPassword {
		return repository.ErrONTAssignmentConflict
	}
	r.completed++
	r.ont.PPPoESyncRequired = false
	return nil
}

type accessSyncSessionRepo struct {
	repository.SessionRepository
	customer *accessSyncCustomerRepo
	calls    int
	username string
}

func (r *accessSyncSessionRepo) FindActiveByUsername(_ context.Context, tenantID, username string) (*model.RadiusSession, error) {
	if !r.customer.persisted {
		panic("working session disconnected before the customer update committed")
	}
	r.calls++
	r.username = username
	return nil, nil // Observe disconnect ordering without sending a RADIUS packet.
}

func TestCustomerAccessSyncIsDurableUntilDeviceConfirmation(t *testing.T) {
	for _, tc := range []struct {
		name               string
		status             int
		pendingTask        bool
		alreadyPending     bool
		newerCredentials   bool
		dbErr, completeErr error
		wantPending        bool
		wantTasks          int
	}{
		{name: "confirmed device", status: 200, wantTasks: 1},
		{name: "queued device", status: 202, wantPending: true, wantTasks: 1},
		{name: "older task blocks command", pendingTask: true, wantPending: true},
		{name: "retry unchanged saved credentials remains pending", pendingTask: true, alreadyPending: true, wantPending: true},
		{name: "newer credentials supersede request before ACS", newerCredentials: true, wantPending: true},
		{name: "ACS failure keeps retry", status: 503, wantPending: true, wantTasks: 1},
		{name: "concurrent credentials changed", status: 200, completeErr: repository.ErrONTAssignmentConflict, wantPending: true, wantTasks: 1},
		{name: "database update rejected", dbErr: errors.New("write rejected")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			customerID := "customer-1"
			customers := &accessSyncCustomerRepo{customer: model.Customer{
				ID: customerID, TenantID: "tenant-1", ConnectionType: "pppoe", PPPoEUsername: "old-user", PPPoEPassword: "old-password",
				Router: &model.Router{},
			}, updateErr: tc.dbErr}
			onts := &accessSyncONTRepo{customer: customers, ont: model.ONT{ID: "ont-1", TenantID: "tenant-1", CustomerID: &customerID, SerialNumber: "HWTC12345678", ACSOwnershipVerified: true}, completeErr: tc.completeErr}
			if tc.newerCredentials {
				onts.currentCustomerOverride = &model.Customer{ID: customerID, TenantID: "tenant-1", PPPoEUsername: "newer-user", PPPoEPassword: "newer-password"}
			}
			if tc.alreadyPending {
				customers.customer.PPPoEUsername, customers.customer.PPPoEPassword = "new-user", "new-password"
				onts.ont.PPPoESyncRequired = true
			}
			customers.ont = onts
			sessions := &accessSyncSessionRepo{customer: customers}
			tasks := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.Method == "GET" && r.URL.Path == "/devices":
					w.Write([]byte(`[{"_id":"device-1","_deviceId":{"_SerialNumber":"HWTC12345678"},"_tags":["tenant:tenant-1"],"InternetGatewayDevice":{"WANDevice":{"1":{"WANConnectionDevice":{"1":{"WANPPPConnection":{"2":{"Username":{"_value":"old-user"}}}}}}}}}]`))
				case r.Method == "GET" && r.URL.Path == "/tasks":
					if tc.pendingTask {
						w.Write([]byte(`[{"_id":"older-task","device":"device-1"}]`))
					} else {
						w.Write([]byte(`[]`))
					}
				case r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/tasks"):
					tasks++
					if !customers.persisted {
						t.Error("ACS command sent before credentials committed")
					}
					var task genieacs.Task
					if err := json.NewDecoder(r.Body).Decode(&task); err != nil {
						t.Error(err)
					}
					if len(task.Parametervalues) != 2 || !strings.Contains(task.Parametervalues[0].Name, ".WANPPPConnection.2.") || task.Parametervalues[0].Value != "new-user" || task.Parametervalues[1].Value != "new-password" {
						t.Errorf("incorrect WAN or credentials: %+v", task)
					}
					w.WriteHeader(tc.status)
					w.Write([]byte(`{"_id":"new-task"}`))
				default:
					t.Errorf("unexpected NBI request %s %s", r.Method, r.URL.Path)
					w.WriteHeader(404)
				}
			}))
			defer server.Close()
			genie := NewGenieACSService(genieacs.NewClient(config.GenieACSConfig{URL: server.URL}), onts, customers)
			svc := NewCustomerService(customers, sessions).WithGenieACS(onts, genie)
			updated, err := svc.UpdateAccess(context.Background(), "tenant-1", customerID, UpdateCustomerAccessInput{PPPoEUsername: "new-user", PPPoEPassword: "new-password"})
			if tc.dbErr != nil {
				if !errors.Is(err, tc.dbErr) || tasks != 0 || sessions.calls != 0 || customers.persisted {
					t.Fatalf("rejected update changed device/session: err=%v tasks=%d sessions=%d", err, tasks, sessions.calls)
				}
				return
			}
			if err != nil || updated == nil {
				t.Fatalf("persisted update returned error: %v", err)
			}
			if tasks != tc.wantTasks {
				t.Fatalf("tasks=%d want=%d", tasks, tc.wantTasks)
			}
			if tc.wantPending {
				if updated.DeviceSyncStatus != "pending" || updated.DeviceSyncMessage == "" || !onts.ont.PPPoESyncRequired || onts.completed != 0 || sessions.calls != 0 {
					t.Fatalf("pending update lost retry/session: customer=%+v ONT=%+v sessions=%d", updated, onts.ont, sessions.calls)
				}
			} else if updated.DeviceSyncStatus != "synced" || onts.ont.PPPoESyncRequired || onts.completed != 1 || sessions.calls != 1 || sessions.username != "old-user" {
				t.Fatalf("confirmed update not acknowledged: status=%s sync=%v completed=%d sessions=%d username=%s", updated.DeviceSyncStatus, onts.ont.PPPoESyncRequired, onts.completed, sessions.calls, sessions.username)
			}
		})
	}
}
