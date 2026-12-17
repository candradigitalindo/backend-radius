package radius

import (
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	"layeh.com/radius"
	"layeh.com/radius/rfc2865"
	"layeh.com/radius/rfc2866"
)

func TestDisconnectUserRequiresAuthenticACK(t *testing.T) {
	tests := []struct {
		name   string
		code   radius.Code
		mutate func(*radius.Packet)
		wire   func([]byte) []byte
		quiet  bool
		want   string
	}{
		{name: "ack", code: radius.CodeDisconnectACK},
		{name: "nak", code: radius.CodeDisconnectNAK, want: "response code=42"},
		{name: "unexpected code", code: radius.CodeAccessAccept, want: "response code=2"},
		{name: "malformed", code: radius.CodeDisconnectACK, wire: func([]byte) []byte { return []byte{41} }, want: "parse Disconnect-Response"},
		{name: "wrong identifier", code: radius.CodeDisconnectACK, mutate: func(p *radius.Packet) { p.Identifier++ }, want: "mismatched identifier"},
		{name: "invalid authenticator", code: radius.CodeDisconnectACK, wire: func(b []byte) []byte { b[4] ^= 1; return b }, want: "invalid authenticator"},
		{name: "no response", quiet: true, want: "read Disconnect-Response"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			conn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.ParseIP("127.0.0.1")})
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			const secret = "test-disconnect-secret"
			serverErr := make(chan error, 1)
			go func() {
				_ = conn.SetReadDeadline(time.Now().Add(7 * time.Second))
				b := make([]byte, radius.MaxPacketLength)
				n, peer, err := conn.ReadFromUDP(b)
				if err != nil {
					serverErr <- err
					return
				}
				req, err := radius.Parse(b[:n], []byte(secret))
				if err != nil {
					serverErr <- err
					return
				}
				if req.Code != radius.CodeDisconnectRequest || !radius.IsAuthenticRequest(b[:n], []byte(secret)) ||
					rfc2865.UserName_GetString(req) != "customer" || rfc2866.AcctSessionID_GetString(req) != "session-123" {
					serverErr <- fmt.Errorf("request must authenticate and target the exact username and session")
					return
				}
				if tt.quiet {
					serverErr <- nil
					return
				}
				resp := req.Response(tt.code)
				if tt.mutate != nil {
					tt.mutate(resp)
				}
				wire, err := resp.Encode()
				if err == nil {
					if tt.wire != nil {
						wire = tt.wire(wire)
					}
					_, err = conn.WriteToUDP(wire, peer)
				}
				serverErr <- err
			}()
			err = DisconnectUser("127.0.0.1", conn.LocalAddr().(*net.UDPAddr).Port, secret, "customer", "session-123")
			if tt.want == "" && err != nil {
				t.Fatalf("DisconnectUser: %v", err)
			}
			if tt.want != "" && (err == nil || !strings.Contains(err.Error(), tt.want)) {
				t.Fatalf("DisconnectUser error = %v, want containing %q", err, tt.want)
			}
			if err := <-serverErr; err != nil {
				t.Fatalf("test NAS: %v", err)
			}
		})
	}
}
