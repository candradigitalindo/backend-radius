package service

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/candrasyahputra/radius-server/internal/config"
	"github.com/candrasyahputra/radius-server/internal/model"
	"github.com/candrasyahputra/radius-server/internal/pkg/genieacs"
	"github.com/candrasyahputra/radius-server/internal/repository"
)

const acsTestTenant = "tenant-a"
const acsTestSerial = "TEST-ONT-A"
const acsTestPPP = "InternetGatewayDevice.WANDevice.1.WANConnectionDevice.1.WANPPPConnection."

type acsSafetyONTRepo struct {
	repository.ONTRepository
	ont, global, existing   *model.ONT
	serials                 map[string]bool
	unlinked                []model.ONT
	updates, links, unlinks int
	replacements            [][4]string
	replaceErr              error
	unlinkedTenant          string
	created                 []model.ONT
}

func (r *acsSafetyONTRepo) Create(_ context.Context, ont *model.ONT) error {
	r.created = append(r.created, *ont)
	return nil
}

func (r *acsSafetyONTRepo) FindAllSerialNumbersGlobal(context.Context) (map[string]bool, error) {
	return map[string]bool{}, nil
}

func (r *acsSafetyONTRepo) FindBySerialNumber(_ context.Context, tenantID, serial string) (*model.ONT, error) {
	if r.ont == nil || r.ont.TenantID != tenantID || r.ont.SerialNumber != serial {
		return nil, nil
	}
	current := *r.ont
	return &current, nil
}

func (r *acsSafetyONTRepo) FindByID(_ context.Context, tenantID, ontID string) (*model.ONT, error) {
	if r.ont == nil || r.ont.ID != ontID || r.ont.TenantID != tenantID {
		return nil, nil
	}
	v := *r.ont
	return &v, nil
}
func (r *acsSafetyONTRepo) FindBySerialNumberGlobal(_ context.Context, serial string) (*model.ONT, error) {
	v := r.global
	if v == nil {
		v = r.ont
	}
	if v == nil || v.SerialNumber != serial {
		return nil, nil
	}
	copy := *v
	return &copy, nil
}
func (r *acsSafetyONTRepo) Update(_ context.Context, ont *model.ONT) error {
	r.updates++
	copy := *ont
	r.ont = &copy
	return nil
}
func (r *acsSafetyONTRepo) WithONTCommandLock(_ context.Context, _, _ string, command func(*model.ONT) error) error {
	if r.ont == nil {
		return repository.ErrONTAssignmentConflict
	}
	current := *r.ont
	return command(&current)
}
func (r *acsSafetyONTRepo) FindAllSerialNumbers(_ context.Context, tenantID string) (map[string]bool, error) {
	if tenantID != acsTestTenant {
		return map[string]bool{}, nil
	}
	if r.serials != nil {
		return r.serials, nil
	}
	return map[string]bool{acsTestSerial: true}, nil
}
func (r *acsSafetyONTRepo) FindUnlinkedGlobal(context.Context) ([]model.ONT, error) {
	r.unlinkedTenant = "global"
	return r.unlinked, nil
}
func (r *acsSafetyONTRepo) FindUnlinked(_ context.Context, tenantID string) ([]model.ONT, error) {
	r.unlinkedTenant = tenantID
	return r.unlinked, nil
}
func (r *acsSafetyONTRepo) FindByCustomerID(context.Context, string, string) (*model.ONT, error) {
	return r.existing, nil
}
func (r *acsSafetyONTRepo) LinkToCustomer(context.Context, string, string, string) error {
	r.links++
	return nil
}
func (r *acsSafetyONTRepo) UnlinkFromCustomer(context.Context, string) error { r.unlinks++; return nil }
func (r *acsSafetyONTRepo) ReplaceForCustomer(_ context.Context, oldID, newID, customerID, tenantID string) error {
	r.replacements = append(r.replacements, [4]string{oldID, newID, customerID, tenantID})
	return r.replaceErr
}

type acsSafetyCustomerRepo struct {
	repository.CustomerRepository
	customer *model.Customer
}

func (r *acsSafetyCustomerRepo) FindByPPPoEUsernameGlobal(_ context.Context, username string) (*model.Customer, error) {
	if r.customer != nil && r.customer.PPPoEUsername == username {
		return r.customer, nil
	}
	return nil, nil
}
func (r *acsSafetyCustomerRepo) FindByActiveSessionIP(context.Context, string) (*model.Customer, error) {
	return nil, nil
}

type acsSafetyNBI struct {
	t                                       *testing.T
	mu                                      sync.Mutex
	devices                                 []map[string]any
	tasks                                   []genieacs.Task
	taskStatus                              int
	posts                                   []genieacs.Task
	queries                                 []map[string]any
	taskQueries                             []map[string]any
	requests, deviceReads, deviceReadFailAt int
	wakes                                   int
	onDeviceRead                            func()
}

func acsSafetyClient(t *testing.T, nbi *acsSafetyNBI) *genieacs.Client {
	t.Helper()
	nbi.t = t
	srv := httptest.NewServer(http.HandlerFunc(nbi.handle))
	t.Cleanup(srv.Close)
	return genieacs.NewClient(config.GenieACSConfig{URL: srv.URL})
}
func (n *acsSafetyNBI) handle(w http.ResponseWriter, r *http.Request) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.requests++
	var query map[string]any
	if raw := r.URL.Query().Get("query"); raw != "" {
		if err := json.Unmarshal([]byte(raw), &query); err != nil {
			n.t.Errorf("malformed NBI query: %v", err)
		}
	}
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/devices":
		n.deviceReads++
		if n.onDeviceRead != nil {
			n.onDeviceRead()
		}
		n.queries = append(n.queries, query)
		if n.deviceReadFailAt > 0 && n.deviceReads >= n.deviceReadFailAt {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		found := make([]map[string]any, 0)
		for _, d := range n.devices {
			if id, ok := query["_id"].(string); ok && id != d["_id"] {
				continue
			}
			if serial, ok := query["_deviceId._SerialNumber"].(string); ok && serial != d["_deviceId"].(map[string]any)["_SerialNumber"] {
				continue
			}
			found = append(found, d)
		}
		_ = json.NewEncoder(w).Encode(found)
	case r.Method == http.MethodGet && r.URL.Path == "/tasks":
		n.taskQueries = append(n.taskQueries, query)
		tasks := n.tasks
		if tasks == nil {
			tasks = []genieacs.Task{}
		}
		if r.URL.Query().Get("limit") == "1" && len(tasks) > 1 {
			tasks = tasks[:1]
		}
		_ = json.NewEncoder(w).Encode(tasks)
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/tasks"):
		var task genieacs.Task
		if err := json.NewDecoder(r.Body).Decode(&task); err != nil {
			n.t.Error(err)
		}
		n.posts = append(n.posts, task)
		if r.URL.Query().Has("connection_request") {
			n.wakes++
		}
		task.ID = "new-task"
		status := n.taskStatus
		if status == 0 {
			status = http.StatusOK
		}
		if status == http.StatusAccepted {
			n.tasks = append(n.tasks, task)
		}
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(task)
	case r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/tags/"):
		w.WriteHeader(http.StatusOK)
	default:
		n.t.Errorf("unexpected fake NBI request: %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
	}
}
func acsSafetyDevice(serial, id string, last time.Time, values map[string]any) map[string]any {
	d := map[string]any{"_id": id, "_deviceId": map[string]any{"_SerialNumber": serial, "_Manufacturer": "TestVendor"}, "_lastInform": last.Format(time.RFC3339Nano)}
	for path, value := range values {
		parts := strings.Split(path, ".")
		node := d
		for _, part := range parts[:len(parts)-1] {
			next, ok := node[part].(map[string]any)
			if !ok {
				next = map[string]any{}
				node[part] = next
			}
			node = next
		}
		node[parts[len(parts)-1]] = map[string]any{"_value": value, "_type": "xsd:string"}
	}
	return d
}
func acsSafetyONT() *model.ONT {
	return &model.ONT{ID: "ont-a", TenantID: acsTestTenant, SerialNumber: acsTestSerial, Status: "active", ACSOwnershipVerified: true}
}
func acsSafetyCustomer() *model.Customer {
	return &model.Customer{ID: "customer-a", TenantID: acsTestTenant, PPPoEUsername: "subscriber-a", PPPoEPassword: "new-secret"}
}

func TestACSNestedMetricsReachSyncAndDiagnostics(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	values := map[string]any{
		"InternetGatewayDevice.DeviceInfo.SoftwareVersion":                                      "test-firmware",
		"InternetGatewayDevice.DeviceInfo.UpTime":                                               "1234",
		"InternetGatewayDevice.WANDevice.2.WANConnectionDevice.1.WANPONInterfaceConfig.RXPower": "-23.5",
		"InternetGatewayDevice.WANDevice.2.WANConnectionDevice.1.WANPONInterfaceConfig.TXPower": 2.25,
	}
	repo := &acsSafetyONTRepo{ont: acsSafetyONT()}
	nbi := &acsSafetyNBI{devices: []map[string]any{acsSafetyDevice(acsTestSerial, "device-a", now, values)}}
	s := NewGenieACSService(acsSafetyClient(t, nbi), repo, nil)
	info, err := s.GetDeviceDiagnostics(context.Background(), acsTestTenant, "ont-a")
	if err != nil {
		t.Fatal(err)
	}
	if info.SoftwareVersion != "test-firmware" || info.Uptime == nil || *info.Uptime != 1234 || info.RxPower == nil || *info.RxPower != -23.5 || info.TxPower == nil || *info.TxPower != 2.25 {
		t.Fatalf("nested diagnostics lost: %#v", info)
	}
	ont, err := s.SyncONT(context.Background(), acsTestTenant, "ont-a")
	if err != nil {
		t.Fatal(err)
	}
	if ont.RxPower == nil || *ont.RxPower != -23.5 || ont.TxPower == nil || *ont.TxPower != 2.25 || ont.LastOnlineAt == nil || !ont.LastOnlineAt.Equal(now) {
		t.Fatalf("nested metrics not persisted: %#v", ont)
	}
	if len(nbi.posts) != 0 {
		t.Fatal("cached diagnostics/sync unexpectedly submitted tasks")
	}
}

func TestACSMetricsRejectNonFiniteValues(t *testing.T) {
	for _, value := range []any{"NaN", "+Inf", "-Inf", math.NaN(), math.Inf(1), math.Inf(-1)} {
		if number, ok := numericValue(value); ok {
			t.Errorf("accepted a non-finite device metric: input=%v result=%v", value, number)
		}
	}
}

func TestACSPPPWritesSelectExistingInstanceAndFailClosed(t *testing.T) {
	for _, tt := range []struct {
		name     string
		values   map[string]any
		wantBase string
		wantErr  bool
	}{
		{"instance-two", map[string]any{acsTestPPP + "1.Username": "", acsTestPPP + "2.Username": "subscriber-a"}, acsTestPPP + "2", false},
		{"dynamic-high-instance", map[string]any{"InternetGatewayDevice.WANDevice.17.WANConnectionDevice.3.WANPPPConnection.22.Username": "subscriber-a"}, "InternetGatewayDevice.WANDevice.17.WANConnectionDevice.3.WANPPPConnection.22", false},
		{"ambiguous", map[string]any{acsTestPPP + "1.Username": "other-one", acsTestPPP + "2.Username": "other-two"}, "", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ont := acsSafetyONT()
			ont.Customer = acsSafetyCustomer()
			repo := &acsSafetyONTRepo{ont: ont}
			nbi := &acsSafetyNBI{devices: []map[string]any{acsSafetyDevice(acsTestSerial, "device-a", time.Now(), tt.values)}}
			s := NewGenieACSService(acsSafetyClient(t, nbi), repo, nil)
			err := s.SetPPPoECredentials(context.Background(), acsTestTenant, "ont-a", "changed-user", "changed-secret")
			if tt.wantErr {
				if !errors.Is(err, ErrACSWANAmbiguous) || len(nbi.posts) != 0 {
					t.Fatalf("ambiguous WAN wrote configuration: err=%v tasks=%#v", err, nbi.posts)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(nbi.posts) != 1 {
				t.Fatalf("expected one PPP write, got %#v", nbi.posts)
			}
			params := nbi.posts[0].Parametervalues
			if len(params) != 2 {
				t.Fatalf("unexpected PPP params: %#v", params)
			}
			for _, p := range params {
				if !strings.HasPrefix(p.Name, tt.wantBase+".") {
					t.Fatalf("wrote wrong PPP instance: %s", p.Name)
				}
			}
		})
	}
}

func TestACSUnspecifiedWiFiSecurityPreservesCurrentMode(t *testing.T) {
	for _, mode := range []string{"None", "WPAand11i"} {
		t.Run(mode, func(t *testing.T) {
			repo := &acsSafetyONTRepo{ont: acsSafetyONT()}
			nbi := &acsSafetyNBI{devices: []map[string]any{acsSafetyDevice(acsTestSerial, "device-a", time.Now(), map[string]any{"InternetGatewayDevice.LANDevice.1.WLANConfiguration.1.BeaconType": mode})}}
			s := NewGenieACSService(acsSafetyClient(t, nbi), repo, nil)
			if err := s.SetWiFiSSID(context.Background(), acsTestTenant, "ont-a", "renamed", "", ""); err != nil {
				t.Fatal(err)
			}
			found := false
			for _, p := range nbi.posts[0].Parametervalues {
				if strings.HasSuffix(p.Name, ".BeaconType") {
					found = true
					if p.Value != mode {
						t.Fatalf("security changed from %s to %v", mode, p.Value)
					}
				}
				if strings.HasSuffix(p.Name, ".PreSharedKey") {
					t.Fatal("empty password unexpectedly overwrote existing key")
				}
			}
			if !found {
				t.Fatal("no security parameter in WiFi request")
			}
		})
	}
}

func TestACSGlobalOwnershipBlocksWritesBeforeNBI(t *testing.T) {
	for _, name := range []string{"reboot", "wifi", "pppoe", "provision"} {
		t.Run(name, func(t *testing.T) {
			local := acsSafetyONT()
			foreign := *local
			foreign.ID = "foreign-ont"
			foreign.TenantID = "tenant-b"
			repo := &acsSafetyONTRepo{ont: local, global: &foreign}
			nbi := &acsSafetyNBI{}
			s := NewGenieACSService(acsSafetyClient(t, nbi), repo, nil)
			var err error
			switch name {
			case "reboot":
				err = s.RebootDevice(context.Background(), acsTestTenant, local.ID)
			case "wifi":
				err = s.SetWiFiSSID(context.Background(), acsTestTenant, local.ID, "ssid", "password123", "11i")
			case "pppoe":
				err = s.SetPPPoECredentials(context.Background(), acsTestTenant, local.ID, "user", "secret")
			case "provision":
				err = s.ProvisionONT(context.Background(), acsTestTenant, local.ID)
			}
			if !errors.Is(err, ErrACSOwnership) || nbi.requests != 0 {
				t.Fatalf("ownership failure reached NBI: err=%v requests=%d", err, nbi.requests)
			}
		})
	}
}

func TestACSBindingChangesDuringDeviceReadBlockTaskSubmission(t *testing.T) {
	for _, change := range []string{"serial", "customer", "version"} {
		t.Run(change, func(t *testing.T) {
			repo := &acsSafetyONTRepo{ont: acsSafetyONT()}
			nbi := &acsSafetyNBI{devices: []map[string]any{acsSafetyDevice(acsTestSerial, "device-a", time.Now(), nil)}}
			nbi.onDeviceRead = func() {
				current := *repo.ont
				switch change {
				case "serial":
					current.SerialNumber = "REPLACEMENT-ONT"
				case "customer":
					customerID := "replacement-customer"
					current.CustomerID = &customerID
				case "version":
					current.UpdatedAt = time.Now()
				}
				repo.ont = &current
			}
			s := NewGenieACSService(acsSafetyClient(t, nbi), repo, nil)
			err := s.RebootDevice(context.Background(), acsTestTenant, "ont-a")
			if !errors.Is(err, repository.ErrONTAssignmentConflict) || len(nbi.posts) != 0 || len(nbi.taskQueries) != 0 {
				t.Fatalf("stale binding reached task preflight or submission: err=%v queries=%#v tasks=%#v", err, nbi.taskQueries, nbi.posts)
			}
		})
	}
}

func TestACSPortalCustomerScopeDeniesOtherCustomerBeforeNBI(t *testing.T) {
	ont := acsSafetyONT()
	customerID := "customer-a"
	ont.CustomerID = &customerID
	repo := &acsSafetyONTRepo{ont: ont}
	nbi := &acsSafetyNBI{}
	s := NewGenieACSService(acsSafetyClient(t, nbi), repo, nil)
	ctx := WithACSCustomer(context.Background(), "customer-b")
	err := s.RebootDevice(ctx, acsTestTenant, "ont-a")
	if (!errors.Is(err, ErrACSOwnership) && !errors.Is(err, ErrONTNotFound)) || nbi.requests != 0 {
		t.Fatalf("portal customer mismatch reached NBI: err=%v requests=%d", err, nbi.requests)
	}
}

func TestACSPortalTransferDuringDeviceReadBlocksCommand(t *testing.T) {
	ont := acsSafetyONT()
	customerID := "customer-a"
	ont.CustomerID = &customerID
	repo := &acsSafetyONTRepo{ont: ont}
	nbi := &acsSafetyNBI{devices: []map[string]any{acsSafetyDevice(acsTestSerial, "device-a", time.Now(), nil)}}
	nbi.onDeviceRead = func() {
		current := *repo.ont
		newCustomerID := "customer-b"
		current.CustomerID = &newCustomerID
		repo.ont = &current
	}
	s := NewGenieACSService(acsSafetyClient(t, nbi), repo, nil)
	ctx := WithACSCustomer(context.Background(), customerID)
	err := s.RebootDevice(ctx, acsTestTenant, "ont-a")
	if (!errors.Is(err, ErrACSOwnership) && !errors.Is(err, repository.ErrONTAssignmentConflict)) || len(nbi.posts) != 0 || len(nbi.taskQueries) != 0 {
		t.Fatalf("transferred portal binding reached task submission: err=%v tasks=%#v", err, nbi.posts)
	}
}

func TestACSPortalTransferDuringStatusReadDoesNotReturnCredentials(t *testing.T) {
	ont := acsSafetyONT()
	customerID := "customer-a"
	ont.CustomerID = &customerID
	repo := &acsSafetyONTRepo{ont: ont}
	nbi := &acsSafetyNBI{devices: []map[string]any{acsSafetyDevice(acsTestSerial, "device-a", time.Now(), map[string]any{
		"InternetGatewayDevice.LANDevice.1.WLANConfiguration.1.SSID":          "private-network",
		"InternetGatewayDevice.LANDevice.1.WLANConfiguration.1.KeyPassphrase": "private-password",
	})}, taskStatus: http.StatusAccepted}
	nbi.onDeviceRead = func() {
		if nbi.deviceReads < 2 {
			return
		}
		current := *repo.ont
		newCustomerID := "customer-b"
		current.CustomerID = &newCustomerID
		repo.ont = &current
	}
	s := NewGenieACSService(acsSafetyClient(t, nbi), repo, nil)
	ctx := WithACSCustomer(context.Background(), customerID)
	info, err := s.GetDeviceStatus(ctx, acsTestTenant, acsTestSerial)
	if err == nil || info != nil {
		t.Fatalf("portal status returned credentials after transfer: info=%#v err=%v", info, err)
	}
	if repo.updates != 0 || repo.ont.CustomerID == nil || *repo.ont.CustomerID != "customer-b" {
		t.Fatal("status cache update overwrote the new customer binding")
	}
}

func TestACSRawListsScopeQueriesAndFilterForeignResponses(t *testing.T) {
	repo := &acsSafetyONTRepo{ont: acsSafetyONT()}
	nbi := &acsSafetyNBI{devices: []map[string]any{acsSafetyDevice(acsTestSerial, "device-a", time.Now(), nil), acsSafetyDevice("FOREIGN", "device-b", time.Now(), nil)}, tasks: []genieacs.Task{{ID: "own", Device: "device-a"}, {ID: "foreign", Device: "device-b"}}}
	s := NewGenieACSService(acsSafetyClient(t, nbi), repo, nil)
	devices, err := s.ListDevices(context.Background(), acsTestTenant, `{"$or":[{"_id":"device-a"},{"_id":"device-b"}]}`)
	if err != nil {
		t.Fatal(err)
	}
	if len(devices) != 1 || devices[0].ID != "device-a" {
		t.Fatalf("foreign device leaked: %#v", devices)
	}
	clauses, ok := nbi.queries[0]["$and"].([]any)
	if !ok || len(clauses) != 2 {
		t.Fatalf("unscoped caller filter: %#v", nbi.queries[0])
	}
	scope := clauses[0].(map[string]any)["_deviceId._SerialNumber"].(map[string]any)["$in"].([]any)
	if len(scope) != 1 || scope[0] != acsTestSerial {
		t.Fatalf("wrong tenant serial scope: %#v", scope)
	}
	tasks, err := s.ListTasks(context.Background(), acsTestTenant, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(tasks) != 1 || tasks[0].ID != "own" {
		t.Fatalf("foreign task leaked: %#v", tasks)
	}
	ids := nbi.taskQueries[0]["device"].(map[string]any)["$in"].([]any)
	if len(ids) != 1 || ids[0] != "device-a" {
		t.Fatalf("tasks not scoped: %#v", nbi.taskQueries[0])
	}
	before := nbi.requests
	if _, err := s.ListDevices(context.Background(), acsTestTenant, `{"$where":"return true"}`); !errors.Is(err, ErrACSInvalidQuery) || nbi.requests != before {
		t.Fatalf("unsafe query reached NBI: %v", err)
	}
}

func TestACSQueuedProvisionDoesNotMarkSuccess(t *testing.T) {
	repo := &acsSafetyONTRepo{ont: acsSafetyONT()}
	nbi := &acsSafetyNBI{devices: []map[string]any{acsSafetyDevice(acsTestSerial, "device-a", time.Now(), nil)}, taskStatus: http.StatusAccepted}
	s := NewGenieACSService(acsSafetyClient(t, nbi), repo, nil)
	err := s.ProvisionONT(context.Background(), acsTestTenant, "ont-a")
	if !errors.Is(err, ErrACSProvisionPending) || repo.updates != 0 || repo.ont.ProvisionedAt != nil {
		t.Fatalf("queued provisioning reported success: err=%v updates=%d ont=%#v", err, repo.updates, repo.ont)
	}
}

func TestACSProvisionNeverOverwritesWiFiAfterUnconfirmedSSID(t *testing.T) {
	for _, tt := range []struct {
		name                   string
		taskStatus, readFailAt int
	}{
		{"refresh-queued", http.StatusAccepted, 0}, {"followup-read-failed", http.StatusOK, 2}, {"ssid-unreported", http.StatusOK, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ont := acsSafetyONT()
			ont.Customer = acsSafetyCustomer()
			ont.Customer.CustomerCode = "TEST-CUSTOMER"
			repo := &acsSafetyONTRepo{ont: ont}
			nbi := &acsSafetyNBI{devices: []map[string]any{acsSafetyDevice(acsTestSerial, "device-a", time.Now(), map[string]any{acsTestPPP + "2.Username": "subscriber-a"})}, taskStatus: tt.taskStatus, deviceReadFailAt: tt.readFailAt}
			s := NewGenieACSService(acsSafetyClient(t, nbi), repo, nil)
			if err := s.ProvisionONT(context.Background(), acsTestTenant, "ont-a"); err == nil {
				t.Fatal("unconfirmed SSID allowed provisioning success")
			}
			for _, task := range nbi.posts {
				if task.Name == "setParameterValues" {
					t.Fatalf("configuration overwritten after unconfirmed SSID: %#v", task)
				}
			}
			if repo.updates != 0 || repo.ont.ProvisionedAt != nil {
				t.Fatal("unconfirmed provision persisted success")
			}
		})
	}
}

func TestACSAutoMatchRejectsStaleDevicesAndAvoidsRepeatedRefresh(t *testing.T) {
	t.Run("stale-cached-username", func(t *testing.T) {
		ont := acsSafetyONT()
		repo := &acsSafetyONTRepo{ont: ont, unlinked: []model.ONT{*ont}}
		nbi := &acsSafetyNBI{devices: []map[string]any{acsSafetyDevice(acsTestSerial, "device-a", time.Now().Add(-2*time.Hour), map[string]any{acsTestPPP + "2.Username": "subscriber-a"})}}
		s := NewGenieACSService(acsSafetyClient(t, nbi), repo, &acsSafetyCustomerRepo{customer: acsSafetyCustomer()})
		result, err := s.AutoMatchONTs(context.Background(), "")
		if err != nil {
			t.Fatal(err)
		}
		if result.Matched != 0 || repo.links != 0 || len(repo.replacements) != 0 || len(nbi.posts) != 0 {
			t.Fatalf("stale device matched or refreshed: result=%#v links=%d tasks=%#v", result, repo.links, nbi.posts)
		}
	})
	t.Run("recent-missing-username", func(t *testing.T) {
		ont := acsSafetyONT()
		repo := &acsSafetyONTRepo{ont: ont, unlinked: []model.ONT{*ont}}
		nbi := &acsSafetyNBI{devices: []map[string]any{acsSafetyDevice(acsTestSerial, "device-a", time.Now(), map[string]any{acsTestPPP + "2.Enable": true})}, taskStatus: http.StatusAccepted}
		s := NewGenieACSService(acsSafetyClient(t, nbi), repo, &acsSafetyCustomerRepo{})
		for range 2 {
			if _, err := s.AutoMatchONTs(context.Background(), ""); err != nil {
				t.Fatal(err)
			}
		}
		if len(nbi.posts) != 1 || nbi.wakes != 0 || repo.unlinkedTenant != "global" {
			t.Fatalf("background refresh duplicated or woke device: tasks=%#v wakes=%d scope=%s", nbi.posts, nbi.wakes, repo.unlinkedTenant)
		}
	})
}

func TestACSAutoMatchReplacesThroughAtomicRepositoryOperation(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(map[bool]string{false: "success", true: "conflict"}[fail], func(t *testing.T) {
			ont := acsSafetyONT()
			old := &model.ONT{ID: "old-ont", TenantID: acsTestTenant, SerialNumber: "OLD-ONT"}
			repo := &acsSafetyONTRepo{ont: ont, existing: old, unlinked: []model.ONT{*ont}}
			if fail {
				repo.replaceErr = repository.ErrONTAssignmentConflict
			}
			nbi := &acsSafetyNBI{devices: []map[string]any{acsSafetyDevice(acsTestSerial, "device-a", time.Now(), map[string]any{acsTestPPP + "2.Username": "subscriber-a"}), acsSafetyDevice("OLD-ONT", "device-old", time.Now().Add(-2*time.Hour), nil)}}
			s := NewGenieACSService(acsSafetyClient(t, nbi), repo, &acsSafetyCustomerRepo{customer: acsSafetyCustomer()})
			result, err := s.AutoMatchONTs(context.Background(), "")
			if err != nil {
				t.Fatal(err)
			}
			if len(repo.replacements) != 1 || repo.replacements[0] != [4]string{"old-ont", "ont-a", "customer-a", acsTestTenant} || repo.unlinks != 0 || repo.links != 0 {
				t.Fatalf("replacement was not atomic: replaces=%#v unlinks=%d links=%d", repo.replacements, repo.unlinks, repo.links)
			}
			want := 1
			if fail {
				want = 0
			}
			if result.Matched != want {
				t.Fatalf("unexpected match result: %#v", result)
			}
		})
	}
}

func TestACSDiscoveryRequiresVerifiedTenantAndKeepsManualScope(t *testing.T) {
	for _, tt := range []struct {
		name              string
		tags              []string
		username, owner   string
		stale, globalRead bool
	}{
		{"unclaimed", nil, "", "", false, true},
		{"stale-unclaimed", nil, "", "", true, false},
		{"own-tag", []string{"tenant:" + acsTestTenant}, "", acsTestTenant, false, false},
		{"foreign-tag", []string{"tenant:tenant-b"}, "", "tenant-b", false, false},
		{"own-pppoe", nil, "subscriber-a", acsTestTenant, false, false},
		{"foreign-pppoe", nil, "subscriber-b", "tenant-b", false, false},
		{"conflicting-tags", []string{"tenant:" + acsTestTenant, "tenant:tenant-b"}, "", "", false, false},
		{"tag-pppoe-conflict", []string{"tenant:" + acsTestTenant}, "subscriber-b", "", false, false},
	} {
		for _, system := range []bool{false, true} {
			scope := "manual"
			if system {
				scope = "global"
			}
			t.Run(tt.name+"/"+scope, func(t *testing.T) {
				last := time.Now()
				if tt.stale {
					last = last.Add(-2 * time.Hour)
				}
				values := map[string]any{}
				if tt.username != "" {
					values[acsTestPPP+"2.Username"] = tt.username
				}
				device := acsSafetyDevice(acsTestSerial, "device-a", last, values)
				device["_tags"] = tt.tags
				customer := acsSafetyCustomer()
				if tt.username == "subscriber-b" {
					customer.TenantID = "tenant-b"
					customer.PPPoEUsername = "subscriber-b"
				}
				repo := &acsSafetyONTRepo{}
				nbi := &acsSafetyNBI{devices: []map[string]any{device}, taskStatus: http.StatusAccepted}
				s := NewGenieACSService(acsSafetyClient(t, nbi), repo, &acsSafetyCustomerRepo{customer: customer})
				var result *DiscoveryResult
				var err error
				if system {
					result, err = s.DiscoverONTsGlobal(context.Background())
				} else {
					result, err = s.DiscoverONTs(context.Background(), acsTestTenant)
				}
				if err != nil {
					t.Fatal(err)
				}
				want := 0
				if tt.owner != "" && (system || tt.owner == acsTestTenant) {
					want = 1
				}
				if result.NewDiscovered != want || len(repo.created) != want {
					t.Fatalf("incorrect discovery scope: result=%#v created=%#v", result, repo.created)
				}
				if want == 1 && repo.created[0].TenantID != tt.owner {
					t.Fatalf("device assigned to arbitrary tenant: %#v", repo.created[0])
				}
				if want == 1 && !repo.created[0].ACSOwnershipVerified {
					t.Fatal("verified discovery did not persist its ownership proof")
				}
				reads := 0
				if system && tt.globalRead {
					reads = 1
				}
				if len(nbi.posts) != reads || nbi.wakes != 0 {
					t.Fatalf("unexpected discovery task or wake: tasks=%#v wakes=%d", nbi.posts, nbi.wakes)
				}
			})
		}
	}
}

func TestACSNewRegistrationsRequireOwnershipProofBeforeCommands(t *testing.T) {
	for _, tt := range []struct {
		name     string
		linked   bool
		username string
		tags     []string
		allowed  bool
	}{
		{"unlinked-unclaimed", false, "foreign-user", nil, false},
		{"linked-foreign-pppoe", true, "foreign-user", nil, false},
		{"matching-tenant-tag", false, "", []string{"tenant:" + acsTestTenant}, true},
		{"matching-linked-pppoe", true, "subscriber-a", nil, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ont := acsSafetyONT()
			ont.ACSOwnershipVerified = false
			customer := acsSafetyCustomer()
			if tt.linked {
				customerID := customer.ID
				ont.CustomerID = &customerID
				ont.Customer = customer
			}
			device := acsSafetyDevice(acsTestSerial, "device-a", time.Now(), map[string]any{acsTestPPP + "2.Username": tt.username})
			device["_tags"] = tt.tags
			repo := &acsSafetyONTRepo{ont: ont}
			nbi := &acsSafetyNBI{devices: []map[string]any{device}}
			s := NewGenieACSService(acsSafetyClient(t, nbi), repo, &acsSafetyCustomerRepo{customer: customer})
			err := s.RebootDevice(context.Background(), acsTestTenant, "ont-a")
			if !tt.allowed {
				if !errors.Is(err, ErrACSOwnership) || len(nbi.posts) != 0 || len(nbi.taskQueries) != 0 || repo.ont.ACSOwnershipVerified {
					t.Fatalf("unproven registration accepted: err=%v tasks=%#v verified=%v", err, nbi.posts, repo.ont.ACSOwnershipVerified)
				}
				return
			}
			if err != nil || len(nbi.posts) != 1 || !repo.ont.ACSOwnershipVerified {
				t.Fatalf("verified claim rejected: err=%v tasks=%#v ont=%#v", err, nbi.posts, repo.ont)
			}
		})
	}
}

func TestACSNewPPPoEProofMustResolveToTheLinkedCustomer(t *testing.T) {
	ont := acsSafetyONT()
	ont.ACSOwnershipVerified = false
	ont.Customer = acsSafetyCustomer()
	customerID := ont.Customer.ID
	ont.CustomerID = &customerID
	foreign := acsSafetyCustomer()
	foreign.ID = "foreign-customer"
	foreign.TenantID = "tenant-b"
	repo := &acsSafetyONTRepo{ont: ont}
	nbi := &acsSafetyNBI{devices: []map[string]any{acsSafetyDevice(acsTestSerial, "device-a", time.Now(), map[string]any{acsTestPPP + "2.Username": "subscriber-a"})}}
	s := NewGenieACSService(acsSafetyClient(t, nbi), repo, &acsSafetyCustomerRepo{customer: foreign})
	err := s.RebootDevice(context.Background(), acsTestTenant, "ont-a")
	if !errors.Is(err, ErrACSOwnership) || len(nbi.posts) != 0 || repo.ont.ACSOwnershipVerified {
		t.Fatalf("foreign global PPP identity accepted as ownership proof: err=%v tasks=%#v ont=%#v", err, nbi.posts, repo.ont)
	}
}
