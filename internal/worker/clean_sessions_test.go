package worker

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/hibiken/asynq"
	"layeh.com/radius"
	"layeh.com/radius/rfc2865"
	"layeh.com/radius/rfc2866"

	"github.com/candrasyahputra/radius-server/internal/model"
	"github.com/candrasyahputra/radius-server/internal/repository"
)

type staleSessionRepository struct {
	repository.SessionRepository
	tenantID string
	stale    []repository.StaleSession
	err      error
}

func (r *staleSessionRepository) CleanAllStaleSessionsWithCustomers(_ context.Context, tenantID string) ([]repository.StaleSession, error) {
	r.tenantID = tenantID
	return r.stale, r.err
}

type retainedIPAMRepository struct {
	repository.IPAMRepository
	released []string
}

func (r *retainedIPAMRepository) ReleaseAllByCustomerID(_ context.Context, customerID string) error {
	r.released = append(r.released, customerID)
	return nil
}

type staleRouterRepository struct {
	repository.RouterRepository
	router *model.Router
}

func (r *staleRouterRepository) FindByIDOnly(context.Context, string) (*model.Router, error) {
	return r.router, nil
}

func cleanSessionsTask(t *testing.T) *asynq.Task {
	t.Helper()
	payload, err := json.Marshal(CleanSessionsPayload{TenantID: "tenant"})
	if err != nil {
		t.Fatal(err)
	}
	return asynq.NewTask(TaskCleanSessions, payload)
}

func TestCleanSessionsRetainsIPReservations(t *testing.T) {
	customerID, routerID := "customer", "router"
	for _, kind := range []string{"router unavailable", "CoA unconfigured"} {
		t.Run(kind, func(t *testing.T) {
			sessions := &staleSessionRepository{stale: []repository.StaleSession{
				{SessionID: "old-session", Username: "subscriber", CustomerID: &customerID, RouterID: &routerID},
				{SessionID: "older-session", Username: "subscriber", CustomerID: &customerID, RouterID: &routerID},
			}}
			ipam := &retainedIPAMRepository{}
			h := &Handlers{SessionRepo: sessions, IPAMRepo: ipam}
			if kind == "CoA unconfigured" {
				h.RouterRepo = &staleRouterRepository{router: &model.Router{ID: routerID}}
			}
			if err := h.HandleCleanSessions(context.Background(), cleanSessionsTask(t)); err != nil {
				t.Fatal(err)
			}
			if sessions.tenantID != "tenant" {
				t.Fatalf("cleaned tenant %q, want tenant", sessions.tenantID)
			}
			if len(ipam.released) != 0 {
				t.Fatalf("stale accounting released customer reservations: %v", ipam.released)
			}
		})
	}
}

func TestCleanSessionsUsesRouterTunnelForDisconnect(t *testing.T) {
	conn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.ParseIP("127.0.0.1")})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	customerID, routerID := "customer", "router"
	ipam := &retainedIPAMRepository{}
	h := &Handlers{
		SessionRepo: &staleSessionRepository{stale: []repository.StaleSession{{
			SessionID: "old-session", Username: "subscriber", CustomerID: &customerID,
			RouterID: &routerID, NASIPAddress: "192.0.2.1",
		}}},
		IPAMRepo: ipam,
		RouterRepo: &staleRouterRepository{router: &model.Router{
			ID: routerID, VPNPublicKey: "configured-key", VPNIP: "127.0.0.1",
			CoAPort: conn.LocalAddr().(*net.UDPAddr).Port, RADIUSSecret: "test-secret",
		}},
	}
	if err := h.HandleCleanSessions(context.Background(), cleanSessionsTask(t)); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 4096)
	n, addr, err := conn.ReadFromUDP(buf)
	if err != nil {
		t.Fatalf("disconnect did not reach configured tunnel: %v", err)
	}
	packet, err := radius.Parse(buf[:n], []byte("test-secret"))
	if err != nil {
		t.Fatal(err)
	}
	if packet.Code != radius.CodeDisconnectRequest || rfc2865.UserName_GetString(packet) != "subscriber" || rfc2866.AcctSessionID_GetString(packet) != "old-session" {
		t.Fatalf("disconnect must target the stale session: %#v", packet)
	}
	ack, err := packet.Response(radius.CodeDisconnectACK).Encode()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.WriteToUDP(ack, addr); err != nil {
		t.Fatal(err)
	}
	if len(ipam.released) != 0 {
		t.Fatalf("cleanup released customer reservations: %v", ipam.released)
	}
}

func TestCleanSessionsReturnsRepositoryError(t *testing.T) {
	want := errors.New("database unavailable")
	h := &Handlers{SessionRepo: &staleSessionRepository{err: want}}
	if err := h.HandleCleanSessions(context.Background(), cleanSessionsTask(t)); !errors.Is(err, want) {
		t.Fatalf("got %v, want wrapped repository error", err)
	}
}
