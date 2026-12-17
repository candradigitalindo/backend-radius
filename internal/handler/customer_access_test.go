package handler

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v2"

	"github.com/candrasyahputra/radius-server/internal/model"
	"github.com/candrasyahputra/radius-server/internal/repository"
	"github.com/candrasyahputra/radius-server/internal/service"
)

type accessResponseCustomerRepo struct {
	repository.CustomerRepository
	customer model.Customer
}

func (r *accessResponseCustomerRepo) FindByID(context.Context, string, string) (*model.Customer, error) {
	copy := r.customer
	return &copy, nil
}

func (r *accessResponseCustomerRepo) Update(_ context.Context, customer *model.Customer) error {
	r.customer = *customer
	return nil
}

type accessResponseONTRepo struct {
	repository.ONTRepository
	linked bool
}

func (r accessResponseONTRepo) FindByCustomerID(context.Context, string, string) (*model.ONT, error) {
	if !r.linked {
		return nil, nil
	}
	return &model.ONT{ID: "ont-1", TenantID: "tenant-1", SerialNumber: "HWTC12345678"}, nil
}

func TestCustomerAccessResponseDistinguishesSavedFromDeviceConfirmed(t *testing.T) {
	for _, linked := range []bool{false, true} {
		t.Run(map[bool]string{false: "no linked modem", true: "linked modem awaits ACS"}[linked], func(t *testing.T) {
			customers := &accessResponseCustomerRepo{customer: model.Customer{ID: "customer-1", TenantID: "tenant-1", PPPoEUsername: "old-user", PPPoEPassword: "old-password"}}
			svc := service.NewCustomerService(customers, nil).WithGenieACS(accessResponseONTRepo{linked: linked}, nil)
			h := NewCustomerHandler(svc)
			app := fiber.New()
			app.Use(func(c *fiber.Ctx) error { c.Locals("tenant_id", "tenant-1"); return c.Next() })
			app.Put("/customers/:id/access", h.UpdateAccess)
			request := httptest.NewRequest("PUT", "/customers/customer-1/access", strings.NewReader(`{"pppoe_username":"new-user","pppoe_password":"new-password"}`))
			request.Header.Set("Content-Type", "application/json")
			response, err := app.Test(request)
			if err != nil {
				t.Fatal(err)
			}
			defer response.Body.Close()
			var payload map[string]any
			if err := json.NewDecoder(response.Body).Decode(&payload); err != nil {
				t.Fatal(err)
			}
			if payload["pppoe_username"] != "new-user" {
				t.Fatal("saved credentials missing from response")
			}
			if linked {
				if response.StatusCode != 202 || payload["device_sync_status"] != "pending" || payload["message"] == nil {
					t.Fatalf("pending update reported as complete: status=%d body=%+v", response.StatusCode, payload)
				}
			} else if response.StatusCode != 200 {
				t.Fatalf("ordinary saved update: status=%d body=%+v", response.StatusCode, payload)
			}
		})
	}
}
