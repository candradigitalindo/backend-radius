package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v2"

	"github.com/candrasyahputra/radius-server/internal/config"
	"github.com/candrasyahputra/radius-server/internal/model"
	"github.com/candrasyahputra/radius-server/internal/pkg/genieacs"
	"github.com/candrasyahputra/radius-server/internal/repository"
	"github.com/candrasyahputra/radius-server/internal/service"
)

type portalDeviceCustomerRepository struct{ repository.CustomerRepository }

func (portalDeviceCustomerRepository) FindByID(context.Context, string, string) (*model.Customer, error) {
	return &model.Customer{ID: "customer-1", TenantID: "tenant-1"}, nil
}

type reassignedPortalONTRepo struct {
	repository.ONTRepository
	former, current model.ONT
}

func (r reassignedPortalONTRepo) FindByCustomerID(context.Context, string, string) (*model.ONT, error) {
	copy := r.former
	return &copy, nil
}

func (r reassignedPortalONTRepo) FindByID(context.Context, string, string) (*model.ONT, error) {
	copy := r.current
	return &copy, nil
}

func (r reassignedPortalONTRepo) FindBySerialNumberGlobal(context.Context, string) (*model.ONT, error) {
	copy := r.current
	return &copy, nil
}

func TestPortalCannotControlOrReadAnotherCustomersReassignedONT(t *testing.T) {
	formerCustomer, currentCustomer := "customer-1", "customer-2"
	for _, action := range []struct {
		method, path string
		status       int
	}{
		{"GET", "/portal/device", 200},
		{"PUT", "/portal/device/wifi", 404},
		{"POST", "/portal/device/reboot", 404},
	} {
		t.Run(action.path, func(t *testing.T) {
			calls := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls++; w.WriteHeader(500) }))
			defer server.Close()
			repo := reassignedPortalONTRepo{
				former:  model.ONT{ID: "ont-1", TenantID: "tenant-1", SerialNumber: "HWTC12345678", CustomerID: &formerCustomer},
				current: model.ONT{ID: "ont-1", TenantID: "tenant-1", SerialNumber: "HWTC12345678", CustomerID: &currentCustomer},
			}
			genie := service.NewGenieACSService(genieacs.NewClient(config.GenieACSConfig{URL: server.URL}), repo, nil)
			h := &PortalHandler{customerRepo: portalDeviceCustomerRepository{}, ontRepo: repo, genieacsSvc: genie}
			app := fiber.New()
			app.Use(func(c *fiber.Ctx) error {
				c.Locals("tenant_id", "tenant-1")
				c.Locals("user_id", formerCustomer)
				return c.Next()
			})
			app.Get("/portal/device", h.GetDevice)
			app.Put("/portal/device/wifi", h.SetDeviceWiFi)
			app.Post("/portal/device/reboot", h.RebootDevice)
			request := httptest.NewRequest(action.method, action.path, strings.NewReader(`{"ssid":"Changed WiFi","password":"new-password"}`))
			request.Header.Set("Content-Type", "application/json")
			response, err := app.Test(request)
			if err != nil {
				t.Fatal(err)
			}
			defer response.Body.Close()
			if response.StatusCode != action.status || calls != 0 {
				t.Fatalf("former customer reached reassigned device: HTTP=%d NBI calls=%d", response.StatusCode, calls)
			}
			if action.method == "GET" {
				var body map[string]any
				if err := json.NewDecoder(response.Body).Decode(&body); err != nil {
					t.Fatal(err)
				}
				if body["status"] != nil {
					t.Fatal("former customer received current device status")
				}
			}
		})
	}
}

type portalDeviceONTRepository struct{ repository.ONTRepository }

func (portalDeviceONTRepository) FindByCustomerID(context.Context, string, string) (*model.ONT, error) {
	return &model.ONT{ID: "ont-id", TenantID: "tenant-1", SerialNumber: "HWTC12345678"}, nil
}

type portalDeviceService struct {
	serial     string
	configured bool
	ssid       string
	password   string
	security   string
	actionErr  error
}

func (s *portalDeviceService) GetDeviceStatus(_ context.Context, tenantID, serial string) (*service.DeviceInfo, error) {
	s.serial = serial
	return &service.DeviceInfo{SerialNumber: serial, DataRealtime: true}, nil
}

func (s *portalDeviceService) SetWiFiSSID(_ context.Context, tenantID, ontID, ssid, password, security string) error {
	s.configured = true
	s.ssid, s.password, s.security = ssid, password, security
	return s.actionErr
}

func (s *portalDeviceService) RebootDevice(context.Context, string, string) error { return s.actionErr }

func newPortalDeviceTestApp(svc *portalDeviceService) *fiber.App {
	h := &PortalHandler{
		customerRepo: portalDeviceCustomerRepository{},
		ontRepo:      portalDeviceONTRepository{},
		genieacsSvc:  svc,
	}
	app := fiber.New()
	app.Use(func(c *fiber.Ctx) error {
		c.Locals("tenant_id", "tenant-1")
		c.Locals("user_id", "customer-1")
		return c.Next()
	})
	app.Get("/portal/device", h.GetDevice)
	app.Put("/portal/device/wifi", h.SetDeviceWiFi)
	app.Post("/portal/device/reboot", h.RebootDevice)
	return app
}

func TestPortalActionsReportPendingDeviceCommands(t *testing.T) {
	for _, action := range []struct{ method, path string }{{"PUT", "/portal/device/wifi"}, {"POST", "/portal/device/reboot"}} {
		for _, tc := range []struct {
			name   string
			err    error
			status int
		}{
			{"queued", service.ErrACSProvisionPending, 202},
			{"blocked by earlier task", genieacs.ErrPendingTasks, 409},
		} {
			t.Run(action.path+"/"+tc.name, func(t *testing.T) {
				request := httptest.NewRequest(action.method, action.path, strings.NewReader(`{"ssid":"WiFi","password":"valid-password"}`))
				request.Header.Set("Content-Type", "application/json")
				response, err := newPortalDeviceTestApp(&portalDeviceService{actionErr: tc.err}).Test(request)
				if err != nil {
					t.Fatal(err)
				}
				defer response.Body.Close()
				var payload map[string]any
				if err := json.NewDecoder(response.Body).Decode(&payload); err != nil {
					t.Fatal(err)
				}
				if response.StatusCode != tc.status || payload["status"] != "pending" {
					t.Fatalf("queued command reported as applied: HTTP %d body=%+v", response.StatusCode, payload)
				}
			})
		}
	}
}

func TestPortalDeviceStatusUsesSerialNumber(t *testing.T) {
	svc := &portalDeviceService{}
	response, err := newPortalDeviceTestApp(svc).Test(httptest.NewRequest("GET", "/portal/device", nil))
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != 200 || svc.serial != "HWTC12345678" {
		t.Fatalf("status=%d lookup serial=%q", response.StatusCode, svc.serial)
	}
	var payload struct {
		Status service.DeviceInfo `json:"status"`
	}
	if err := json.NewDecoder(response.Body).Decode(&payload); err != nil {
		t.Fatal(err)
	}
	if !payload.Status.DataRealtime || payload.Status.SerialNumber != "HWTC12345678" {
		t.Fatalf("device status was not returned: %+v", payload.Status)
	}
}

func TestPortalWiFiValidatesChangesAndPreservesUnspecifiedSettings(t *testing.T) {
	for _, tc := range []struct {
		name, ssid, password string
		status               int
	}{
		{"SSID only", "Renamed WiFi", "", 200},
		{"new password", "Renamed WiFi", "new-password", 200},
		{"maximum lengths", strings.Repeat("s", 32), strings.Repeat("p", 63), 200},
		{"empty SSID", "", "new-password", 400},
		{"long SSID", strings.Repeat("s", 33), "new-password", 400},
		{"multibyte SSID limit", strings.Repeat("é", 17), "new-password", 400},
		{"short password", "WiFi", "short", 400},
		{"long password", "WiFi", strings.Repeat("p", 64), 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := &portalDeviceService{}
			body, err := json.Marshal(map[string]string{"ssid": tc.ssid, "password": tc.password})
			if err != nil {
				t.Fatal(err)
			}
			request := httptest.NewRequest("PUT", "/portal/device/wifi", strings.NewReader(string(body)))
			request.Header.Set("Content-Type", "application/json")
			response, err := newPortalDeviceTestApp(svc).Test(request)
			if err != nil {
				t.Fatal(err)
			}
			defer response.Body.Close()
			if response.StatusCode != tc.status {
				t.Fatalf("status=%d, want %d", response.StatusCode, tc.status)
			}
			if tc.status == 200 {
				if !svc.configured || svc.ssid != tc.ssid || svc.password != tc.password || svc.security != "" {
					t.Fatalf("WiFi request changed unspecified security/password: %+v", svc)
				}
			} else if svc.configured {
				t.Fatal("invalid request reached the device service")
			}
		})
	}
}
