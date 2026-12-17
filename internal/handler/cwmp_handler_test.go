package handler

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/candrasyahputra/radius-server/internal/config"
	"github.com/candrasyahputra/radius-server/internal/model"
	"github.com/candrasyahputra/radius-server/internal/pkg/genieacs"
	"github.com/candrasyahputra/radius-server/internal/repository"
)

type cwmpTagCustomerRepo struct {
	repository.CustomerRepository
	customer model.Customer
}

func (r cwmpTagCustomerRepo) FindByPPPoEUsernameGlobal(context.Context, string) (*model.Customer, error) {
	copy := r.customer
	return &copy, nil
}

type cwmpTagONTRepo struct {
	repository.ONTRepository
	snapshot, current *model.ONT
	lockCalls         int
	locked            atomic.Bool
}

func (r *cwmpTagONTRepo) FindBySerialNumberGlobal(context.Context, string) (*model.ONT, error) {
	return r.snapshot, nil
}

func (r *cwmpTagONTRepo) WithONTCommandLock(_ context.Context, tenantID, ontID string, command func(*model.ONT) error) error {
	r.lockCalls++
	r.locked.Store(true)
	defer r.locked.Store(false)
	return command(r.current)
}

func TestCWMPInformRejectsKnownForeignOwnerBeforeNBI(t *testing.T) {
	owner := "customer-other"
	for _, ont := range []model.ONT{
		{ID: "ont", TenantID: "tenant-other", SerialNumber: "HWTC12345678"},
		{ID: "ont", TenantID: "tenant-1", SerialNumber: "HWTC12345678", CustomerID: &owner},
	} {
		t.Run(ont.TenantID, func(t *testing.T) {
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { requests.Add(1); w.WriteHeader(500) }))
			defer server.Close()
			repo := &cwmpTagONTRepo{snapshot: &ont}
			h := &CWMPHandler{customerRepo: cwmpTagCustomerRepo{customer: model.Customer{ID: "customer-1", TenantID: "tenant-1"}}, ontRepo: repo, genieacsClient: genieacs.NewClient(config.GenieACSConfig{URL: server.URL})}
			h.tagDeviceViaUsername([]byte(`<Envelope><Body><Inform><DeviceId><SerialNumber>HWTC12345678</SerialNumber></DeviceId><ParameterList><ParameterValueStruct><Name>InternetGatewayDevice.WANDevice.1.WANConnectionDevice.1.WANPPPConnection.1.Username</Name><Value>customer-user</Value></ParameterValueStruct></ParameterList></Inform></Body></Envelope>`))
			if requests.Load() != 0 || repo.lockCalls != 0 {
				t.Fatalf("foreign Inform reached ACS: requests=%d locks=%d", requests.Load(), repo.lockCalls)
			}
		})
	}
}

func TestCWMPTagRequiresStableRegisteredOwnership(t *testing.T) {
	owner, otherOwner := "customer-1", "customer-other"
	version := time.Unix(100, 0)
	base := model.ONT{ID: "ont-1", TenantID: "tenant-1", SerialNumber: "HWTC12345678", CustomerID: &owner, UpdatedAt: version}
	for _, tc := range []struct {
		name                                                             string
		change                                                           func(*model.ONT)
		unregistered, unlinked, foreignTag, wrongSerial, appearedForeign bool
		wantWrites                                                       int
	}{
		{name: "registered same owner", wantWrites: 1},
		{name: "registered unlinked same tenant", unlinked: true, wantWrites: 1},
		{name: "owner changed during NBI lookup", change: func(o *model.ONT) { o.CustomerID = &otherOwner }},
		{name: "tenant changed during NBI lookup", change: func(o *model.ONT) { o.TenantID = "tenant-other" }},
		{name: "version changed during NBI lookup", change: func(o *model.ONT) { o.UpdatedAt = version.Add(time.Second) }},
		{name: "serial changed during NBI lookup", change: func(o *model.ONT) { o.SerialNumber = "OTHER12345678" }},
		{name: "foreign ACS tenant tag", foreignTag: true},
		{name: "NBI returned wrong serial", wrongSerial: true},
		{name: "new device without DB record", unregistered: true, wantWrites: 1},
		{name: "foreign DB record appeared during NBI lookup", unregistered: true, appearedForeign: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			snapshot, current := base, base
			if tc.unlinked {
				snapshot.CustomerID = nil
				current.CustomerID = nil
			}
			if tc.change != nil {
				tc.change(&current)
			}
			repo := &cwmpTagONTRepo{snapshot: &snapshot, current: &current}
			registered := &snapshot
			if tc.unregistered {
				registered = nil
				repo.snapshot = nil
			}
			if tc.appearedForeign {
				foreign := base
				foreign.TenantID = "tenant-other"
				repo.snapshot = &foreign
			}
			var writes atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				writes.Add(1)
				if !tc.unregistered && !repo.locked.Load() {
					t.Error("registered tag write happened outside the binding lock")
				}
				if r.Method != "POST" || r.URL.Path != "/devices/device-1/tags/tenant:tenant-1" {
					t.Errorf("unexpected tag request %s %s", r.Method, r.URL.Path)
				}
				w.WriteHeader(200)
			}))
			defer server.Close()
			h := &CWMPHandler{ontRepo: repo, genieacsClient: genieacs.NewClient(config.GenieACSConfig{URL: server.URL})}
			device := &genieacs.Device{ID: "device-1", SerialNumber: base.SerialNumber}
			if tc.foreignTag {
				device.Tags = []string{"tenant:tenant-other"}
			}
			if tc.wrongSerial {
				device.SerialNumber = "OTHER12345678"
			}
			err := h.tagInformDevice(context.Background(), base.SerialNumber, device, &model.Customer{ID: owner, TenantID: base.TenantID}, registered)
			if int(writes.Load()) != tc.wantWrites {
				t.Fatalf("tag writes=%d want=%d err=%v", writes.Load(), tc.wantWrites, err)
			}
			if tc.wantWrites == 0 && !errors.Is(err, repository.ErrONTAssignmentConflict) {
				t.Fatalf("expected ownership conflict, got %v", err)
			}
			if tc.wantWrites == 1 && err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestCWMPInformExtractsIdentityFromXML(t *testing.T) {
	const pppPath = "InternetGatewayDevice.WANDevice.2.WANConnectionDevice.3.WANPPPConnection.2.Username"
	for _, tc := range []struct {
		name, rpc, serial, username string
	}{
		{
			name: "PPP username after connection-request username",
			rpc: `<c:Inform><DeviceId><SerialNumber>HWTC12345678</SerialNumber></DeviceId><ParameterList>
<ParameterValueStruct><Name>InternetGatewayDevice.ManagementServer.ConnectionRequestUsername</Name><Value>wrong-user</Value></ParameterValueStruct>
<ParameterValueStruct><Name>` + pppPath + `</Name><Value xsi:type="xsd:string">right-user</Value></ParameterValueStruct>
</ParameterList></c:Inform>`,
			serial: "HWTC12345678", username: "right-user",
		},
		{
			name: "arbitrary prefixes and XML entities",
			rpc: `<c:Inform><c:DeviceId><c:SerialNumber> HWTC&amp;1234 </c:SerialNumber></c:DeviceId><c:ParameterList>
<c:ParameterValueStruct><c:Name>` + pppPath + `</c:Name><c:Value xsi:type="xsd:string"> user&amp;branch&#64;isp </c:Value></c:ParameterValueStruct>
</c:ParameterList></c:Inform>`,
			serial: "HWTC&1234", username: "user&branch@isp",
		},
		{
			name: "empty instance followed by configured instance",
			rpc: `<c:Inform><DeviceId><SerialNumber>serial-123</SerialNumber></DeviceId><ParameterList>
<ParameterValueStruct><Name>InternetGatewayDevice.WANDevice.1.WANConnectionDevice.1.WANPPPConnection.1.Username</Name><Value></Value></ParameterValueStruct>
<ParameterValueStruct><Name>` + pppPath + `</Name><Value><![CDATA[user&branch]]></Value></ParameterValueStruct>
</ParameterList></c:Inform>`,
			serial: "serial-123", username: "user&branch",
		},
		{
			name: "unrelated username paths are ignored",
			rpc: `<c:Inform><DeviceId><SerialNumber>serial-123</SerialNumber></DeviceId><ParameterList>
<ParameterValueStruct><Name>InternetGatewayDevice.ManagementServer.Username</Name><Value>acs-user</Value></ParameterValueStruct>
<ParameterValueStruct><Name>` + pppPath + `.Extra</Name><Value>wrong-user</Value></ParameterValueStruct>
</ParameterList></c:Inform>`,
			serial: "serial-123",
		},
		{
			name: "serial outside DeviceId is ignored",
			rpc: `<c:Inform><SerialNumber>wrong-serial</SerialNumber><ParameterList>
<ParameterValueStruct><Name>` + pppPath + `</Name><Value>right-user</Value></ParameterValueStruct>
</ParameterList></c:Inform>`,
			username: "right-user",
		},
		{
			name: "non-Inform RPC is ignored",
			rpc: `<c:GetParameterValuesResponse><DeviceId><SerialNumber>wrong-serial</SerialNumber></DeviceId><ParameterList>
<ParameterValueStruct><Name>` + pppPath + `</Name><Value>wrong-user</Value></ParameterValueStruct>
</ParameterList></c:GetParameterValuesResponse>`,
		},
		{name: "malformed XML is ignored", rpc: `<c:Inform><DeviceId><SerialNumber>bad`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := []byte(fmt.Sprintf(`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" xmlns:c="urn:dslforum-org:cwmp-1-2" xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance" xmlns:xsd="http://www.w3.org/2001/XMLSchema"><s:Header><SerialNumber>header-serial</SerialNumber></s:Header><s:Body>%s</s:Body></s:Envelope>`, tc.rpc))
			serial, username := parseCWMPInform(body)
			if serial != tc.serial || username != tc.username {
				t.Fatalf("identity=(%q, %q), want (%q, %q)", serial, username, tc.serial, tc.username)
			}
		})
	}
}
