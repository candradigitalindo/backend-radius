package radius

import (
	"context"
	"errors"
	"net"
	"testing"

	"github.com/candrasyahputra/radius-server/internal/model"
	"github.com/candrasyahputra/radius-server/internal/repository"
	"layeh.com/radius"
	"layeh.com/radius/rfc2865"
)

type authIPAM struct {
	repository.IPAMRepository
	existing     *model.IPAddress
	currentPool  *model.IPPool
	fallbackPool *model.IPPool
	allocated    *model.IPAddress
	lookupErr    error
	allocateErr  error
	selectedPool string
	fallbackUsed bool
}

func (f *authIPAM) FindByCustomerID(context.Context, string) (*model.IPAddress, error) {
	return f.existing, f.lookupErr
}
func (f *authIPAM) GetPool(context.Context, string, string) (*model.IPPool, error) {
	return f.currentPool, nil
}
func (f *authIPAM) FindPoolByRouterID(context.Context, string) (*model.IPPool, error) {
	f.fallbackUsed = true
	return f.fallbackPool, nil
}
func (f *authIPAM) ReleaseAndAssign(_ context.Context, _, pool, _ string) (*model.IPAddress, error) {
	f.selectedPool = pool
	return f.allocated, f.allocateErr
}

func authenticateWithIPAM(t *testing.T, ipam *authIPAM) *radius.Packet {
	t.Helper()
	router := "router"
	request := &radius.Request{Packet: radius.New(radius.CodeAccessRequest, []byte("shared-secret"))}
	if err := rfc2865.UserPassword_Set(request.Packet, []byte("password")); err != nil {
		t.Fatal(err)
	}
	writer := &capturedResponse{}
	server := &Server{ipamRepo: ipam}
	server.handleCustomerAuth(writer, request, &model.Customer{
		ID: "customer", TenantID: "tenant", RouterID: &router,
		PPPoEUsername: "customer", PPPoEPassword: "password", Status: "active",
		Package: &model.Package{Name: "Paket", IsActive: true},
	}, net.ParseIP("203.0.113.7"), authPAP, "mikrotik")
	if writer.packet == nil {
		t.Fatal("no RADIUS response")
	}
	return writer.packet
}

func TestIPAMAuthKeepsExistingPoolOnRouterWithMultiplePools(t *testing.T) {
	router := "router"
	ipam := &authIPAM{
		existing:     &model.IPAddress{PoolID: "pool-1", Address: "100.64.1.8"},
		currentPool:  &model.IPPool{ID: "pool-1", TenantID: "tenant", RouterID: &router},
		fallbackPool: &model.IPPool{ID: "pool-0", TenantID: "tenant", RouterID: &router},
		allocated:    &model.IPAddress{Address: "100.64.1.8"},
	}
	response := authenticateWithIPAM(t, ipam)
	if response.Code != radius.CodeAccessAccept || rfc2865.FramedIPAddress_Get(response).String() != "100.64.1.8" {
		t.Fatalf("unexpected response: code=%s ip=%s", response.Code, rfc2865.FramedIPAddress_Get(response))
	}
	if ipam.selectedPool != "pool-1" || ipam.fallbackUsed {
		t.Fatalf("existing pool changed: selected=%q fallback=%v", ipam.selectedPool, ipam.fallbackUsed)
	}
}

func TestIPAMAuthRejectsFailureAndExhaustion(t *testing.T) {
	for _, tc := range []struct {
		name               string
		lookup, allocation error
		address            *model.IPAddress
	}{
		{name: "lookup failure", lookup: errors.New("database unavailable")},
		{name: "allocation failure", allocation: errors.New("transaction aborted")},
		{name: "pool exhausted"},
		{name: "invalid allocation", address: &model.IPAddress{Address: "invalid"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ipam := &authIPAM{fallbackPool: &model.IPPool{ID: "pool", TenantID: "tenant"}, lookupErr: tc.lookup, allocateErr: tc.allocation, allocated: tc.address}
			response := authenticateWithIPAM(t, ipam)
			if response.Code != radius.CodeAccessReject {
				t.Fatalf("unsafe Access-Accept after %s: %s", tc.name, response.Code)
			}
		})
	}
}

func TestIPAMAuthAllowsNASAllocationWhenNoPoolConfigured(t *testing.T) {
	response := authenticateWithIPAM(t, &authIPAM{})
	if response.Code != radius.CodeAccessAccept {
		t.Fatalf("router without IPAM pool rejected: %s", response.Code)
	}
}
