package handler

import (
	"bytes"
	"context"
	"encoding/xml"
	"io"
	"log"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/gofiber/fiber/v2"

	"github.com/candrasyahputra/radius-server/internal/model"
	"github.com/candrasyahputra/radius-server/internal/pkg/genieacs"
	"github.com/candrasyahputra/radius-server/internal/repository"
)

// CWMPHandler proxies TR-069 requests and identifies tenant via PPPoE username in XML body.
type CWMPHandler struct {
	genieacsClient *genieacs.Client
	customerRepo   repository.CustomerRepository
	ontRepo        repository.ONTRepository
	cwmpUpstream   string
	httpClient     *http.Client
}

func NewCWMPHandler(genieacsClient *genieacs.Client, tenantRepo repository.TenantRepository, customerRepo repository.CustomerRepository, ontRepo repository.ONTRepository, cwmpUpstream string) *CWMPHandler {
	return &CWMPHandler{
		genieacsClient: genieacsClient,
		customerRepo:   customerRepo,
		ontRepo:        ontRepo,
		cwmpUpstream:   strings.TrimRight(cwmpUpstream, "/"),
		httpClient:     &http.Client{Timeout: 120 * time.Second},
	}
}

func (h *CWMPHandler) Handle(c *fiber.Ctx) error {
	if c.Method() != fiber.MethodPost {
		return c.Status(fiber.StatusOK).Send(nil)
	}

	body := make([]byte, len(c.Body()))
	copy(body, c.Body())

	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, h.cwmpUpstream+"/", bytes.NewReader(body))
	if err != nil {
		log.Printf("CWMP proxy: create request error: %v", err)
		return c.SendStatus(fiber.StatusBadGateway)
	}

	c.Request().Header.VisitAll(func(k, v []byte) {
		key := string(k)
		if !strings.EqualFold(key, "Host") {
			req.Header.Set(key, string(v))
		}
	})
	req.Header.Set("X-Real-IP", c.IP())
	req.Header.Set("X-Forwarded-For", c.IP())

	resp, err := h.httpClient.Do(req)
	if err != nil {
		log.Printf("CWMP proxy: upstream error: %v", err)
		return c.SendStatus(fiber.StatusBadGateway)
	}
	defer resp.Body.Close()

	respBody, _ := io.ReadAll(resp.Body)
	for k, vs := range resp.Header {
		for _, v := range vs {
			c.Set(k, v)
		}
	}

	// Auto-identify tenant via body XML content
	go h.tagDeviceViaUsername(body)

	return c.Status(resp.StatusCode).Send(respBody)
}

func (h *CWMPHandler) tagDeviceViaUsername(body []byte) {
	serial, username := parseCWMPInform(body)
	if serial == "" {
		return
	}
	if username == "" {
		// Fallback: many ONTs (e.g. ZTE F460 / GM219 / F663) do not include PPPoE
		// Username in the Inform XML. If this serial already has verified ownership
		// in PostgreSQL, ensure its GenieACS tenant tag is present (metadata only,
		// zero TR-069 writes to the CPE).
		h.tagVerifiedONTBySerial(serial)
		return
	}

	// Find which tenant this username belongs to
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	customer, err := h.customerRepo.FindByPPPoEUsernameGlobal(ctx, username)
	cancel()

	if err != nil || customer == nil {
		return // username not found in any tenant
	}
	var registered *model.ONT
	if h.ontRepo != nil {
		lookupCtx, lookupCancel := context.WithTimeout(context.Background(), 10*time.Second)
		registered, err = h.ontRepo.FindBySerialNumberGlobal(lookupCtx, serial)
		lookupCancel()
		if err != nil || !informONTMatchesCustomer(registered, customer) {
			return
		}
	}

	tenantID := customer.TenantID
	tag := "tenant:" + tenantID

	for attempt := 1; attempt <= 10; attempt++ {
		time.Sleep(1 * time.Second)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		device, err := h.genieacsClient.FindDeviceBySerialNumber(ctx, serial)
		cancel()

		if err != nil || device == nil {
			continue
		}

		for _, t := range device.Tags {
			if t == tag {
				return
			}
		}

		tagCtx, tagCancel := context.WithTimeout(context.Background(), 10*time.Second)
		err = h.tagInformDevice(tagCtx, serial, device, customer, registered)
		tagCancel()
		if err != nil {
			return
		}
		// Customer assignment is handled by the transactional auto-match worker.
		// A public Inform must never rebind a device after releasing its row lock.
		return
	}
}

func (h *CWMPHandler) tagVerifiedONTBySerial(serial string) {
	if h.ontRepo == nil || h.genieacsClient == nil {
		return
	}
	lookupCtx, lookupCancel := context.WithTimeout(context.Background(), 10*time.Second)
	registered, err := h.ontRepo.FindBySerialNumberGlobal(lookupCtx, serial)
	lookupCancel()
	if err != nil || registered == nil || !registered.ACSOwnershipVerified || registered.TenantID == "" || registered.SerialNumber != serial {
		return
	}

	tag := "tenant:" + registered.TenantID
	for attempt := 1; attempt <= 5; attempt++ {
		time.Sleep(1 * time.Second)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		device, err := h.genieacsClient.FindDeviceBySerialNumber(ctx, serial)
		cancel()
		if err != nil || device == nil {
			continue
		}
		for _, existing := range device.Tags {
			if existing == tag {
				return
			}
			if strings.HasPrefix(existing, "tenant:") && existing != tag {
				return // never override foreign tenant tag
			}
		}
		tagCtx, tagCancel := context.WithTimeout(context.Background(), 10*time.Second)
		_ = h.ontRepo.WithONTCommandLock(tagCtx, registered.TenantID, registered.ID, func(current *model.ONT) error {
			if current == nil || current.ID != registered.ID || current.TenantID != registered.TenantID || current.SerialNumber != serial || !current.ACSOwnershipVerified || !current.UpdatedAt.Equal(registered.UpdatedAt) {
				return repository.ErrONTAssignmentConflict
			}
			return h.genieacsClient.AddTag(tagCtx, device.ID, tag)
		})
		tagCancel()
		return
	}
}

func informONTMatchesCustomer(ont *model.ONT, customer *model.Customer) bool {
	return customer != nil && (ont == nil || (ont.TenantID == customer.TenantID && (ont.CustomerID == nil || *ont.CustomerID == customer.ID)))
}

func (h *CWMPHandler) tagInformDevice(ctx context.Context, serial string, device *genieacs.Device, customer *model.Customer, registered *model.ONT) error {
	if device == nil || device.SerialNumber != serial || customer == nil || customer.ID == "" || customer.TenantID == "" {
		return repository.ErrONTAssignmentConflict
	}
	for _, tag := range device.Tags {
		if strings.HasPrefix(tag, "tenant:") && tag != "tenant:"+customer.TenantID {
			return repository.ErrONTAssignmentConflict
		}
	}
	if registered == nil && h.ontRepo != nil {
		// Discovery may have created a local record while the NBI lookup ran.
		var err error
		registered, err = h.ontRepo.FindBySerialNumberGlobal(ctx, serial)
		if err != nil {
			return err
		}
	}
	if !informONTMatchesCustomer(registered, customer) {
		return repository.ErrONTAssignmentConflict
	}
	if registered != nil && registered.SerialNumber != serial {
		return repository.ErrONTAssignmentConflict
	}
	tag := "tenant:" + customer.TenantID
	if registered == nil {
		return h.genieacsClient.AddTag(ctx, device.ID, tag)
	}
	return h.ontRepo.WithONTCommandLock(ctx, registered.TenantID, registered.ID, func(current *model.ONT) error {
		if current == nil || current.ID != registered.ID || current.TenantID != registered.TenantID || current.SerialNumber != serial || !current.UpdatedAt.Equal(registered.UpdatedAt) || !informONTMatchesCustomer(current, customer) {
			return repository.ErrONTAssignmentConflict
		}
		if (current.CustomerID == nil) != (registered.CustomerID == nil) || (current.CustomerID != nil && *current.CustomerID != *registered.CustomerID) {
			return repository.ErrONTAssignmentConflict
		}
		return h.genieacsClient.AddTag(ctx, device.ID, tag)
	})
}

func extractSerialFromInform(body []byte) string {
	serial, _ := parseCWMPInform(body)
	return serial
}

func extractUsernameFromInform(body []byte) string {
	_, username := parseCWMPInform(body)
	return username
}

var informPPPoEUsernamePath = regexp.MustCompile(`^InternetGatewayDevice\.WANDevice\.[1-9][0-9]*\.WANConnectionDevice\.[1-9][0-9]*\.WANPPPConnection\.[1-9][0-9]*\.Username$`)

func parseCWMPInform(body []byte) (serial, username string) {
	// Match XML local names so valid SOAP/CWMP namespace prefixes do not affect
	// parsing. Identity must come from Inform, never unrelated RPC/header values.
	var envelope struct {
		XMLName xml.Name `xml:"Envelope"`
		Body    struct {
			Inform *struct {
				DeviceID struct {
					SerialNumber string `xml:"SerialNumber"`
				} `xml:"DeviceId"`
				Parameters []struct {
					Name  string `xml:"Name"`
					Value string `xml:"Value"`
				} `xml:"ParameterList>ParameterValueStruct"`
			} `xml:"Inform"`
		} `xml:"Body"`
	}
	if err := xml.Unmarshal(body, &envelope); err != nil || envelope.Body.Inform == nil {
		return "", ""
	}
	inform := envelope.Body.Inform
	serial = strings.TrimSpace(inform.DeviceID.SerialNumber)
	for _, parameter := range inform.Parameters {
		if informPPPoEUsernamePath.MatchString(strings.TrimSpace(parameter.Name)) {
			if value := strings.TrimSpace(parameter.Value); value != "" {
				return serial, value
			}
		}
	}
	return serial, ""
}
