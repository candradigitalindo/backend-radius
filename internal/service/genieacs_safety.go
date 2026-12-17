package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/candrasyahputra/radius-server/internal/model"
	"github.com/candrasyahputra/radius-server/internal/pkg/genieacs"
	"github.com/candrasyahputra/radius-server/internal/repository"
)

var (
	ErrACSOwnership           = errors.New("Perangkat tidak dimiliki tenant ini")
	ErrACSProvisionPending    = errors.New("Konfigurasi modem menunggu konfirmasi perangkat")
	ErrACSWANAmbiguous        = errors.New("Koneksi PPPoE modem belum dapat ditentukan dengan aman")
	ErrACSCredentialsMismatch = errors.New("Kredensial modem berbeda; periksa penautan perangkat sebelum provisioning")
	ErrACSInvalidQuery        = errors.New("Filter perangkat tidak valid")
)

func tenantDeviceQuery(serials map[string]bool, query string) (string, error) {
	names := make([]string, 0, len(serials))
	for serial := range serials {
		names = append(names, serial)
	}
	sort.Strings(names)
	scope := map[string]any{"_deviceId._SerialNumber": map[string]any{"$in": names}}
	if query == "" {
		raw, err := json.Marshal(scope)
		return string(raw), err
	}
	if len(query) > 4096 {
		return "", ErrACSInvalidQuery
	}
	var filter map[string]any
	if json.Unmarshal([]byte(query), &filter) != nil || filter == nil || !safeMongoFilter(filter) {
		return "", ErrACSInvalidQuery
	}
	raw, err := json.Marshal(map[string]any{"$and": []any{scope, filter}})
	return string(raw), err
}
func safeMongoFilter(value any) bool {
	switch v := value.(type) {
	case map[string]any:
		for k, child := range v {
			if strings.HasPrefix(k, "$") {
				switch k {
				case "$and", "$or", "$nor", "$in", "$nin", "$eq", "$ne", "$gt", "$gte", "$lt", "$lte", "$exists", "$regex", "$options":
				default:
					return false
				}
			}
			if !safeMongoFilter(child) {
				return false
			}
		}
	case []any:
		for _, child := range v {
			if !safeMongoFilter(child) {
				return false
			}
		}
	}
	return true
}
func (s *GenieACSService) ownedDevice(ctx context.Context, tenantID string, ont *model.ONT) (*genieacs.Device, error) {
	if ont == nil || ont.TenantID != tenantID || !acsCustomerOwns(ctx, ont) {
		return nil, ErrONTNotFound
	}
	global, err := s.ontRepo.FindBySerialNumberGlobal(ctx, ont.SerialNumber)
	if err != nil {
		return nil, err
	}
	if global == nil || global.ID != ont.ID || global.TenantID != tenantID {
		return nil, ErrACSOwnership
	}
	if ont.Customer != nil && ont.Customer.TenantID != tenantID {
		return nil, ErrACSOwnership
	}
	d, err := s.client.FindDeviceBySerialNumber(ctx, ont.SerialNumber)
	if err != nil {
		return nil, err
	}
	if d == nil {
		return nil, ErrGenieACSDeviceNotFound
	}
	if d.SerialNumber != ont.SerialNumber {
		return nil, ErrACSOwnership
	}
	for _, tag := range d.Tags {
		if strings.HasPrefix(tag, "tenant:") && tag != "tenant:"+tenantID {
			return nil, ErrACSOwnership
		}
	}
	if !ont.ACSOwnershipVerified {
		proven := false
		for _, tag := range d.Tags {
			if tag == "tenant:"+tenantID {
				proven = true
			}
		}
		if !proven && ont.CustomerID != nil && s.customerRepo != nil {
			username := findPPPoEUsername(d)
			if username != "" && recentlyInformed(d, 30*time.Minute) {
				customer, e := s.customerRepo.FindByPPPoEUsernameGlobal(ctx, username)
				proven = e == nil && customer != nil && customer.ID == *ont.CustomerID && customer.TenantID == tenantID
			}
		}
		if !proven {
			return nil, ErrACSOwnership
		}
		ont.ACSOwnershipVerified = true
		if err := s.ontRepo.Update(ctx, ont); err != nil {
			return nil, err
		}
	}
	return d, nil
}

// Read paths are discovered from existing objects; never invent a WAN instance.
func connectionBases(d *genieacs.Device, kind string) []string {
	var root map[string]any
	if raw := d.Raw["InternetGatewayDevice"]; len(raw) > 0 {
		_ = json.Unmarshal(raw, &root)
	}
	var bases []string
	wans, _ := root["WANDevice"].(map[string]any)
	for wi, wv := range wans {
		if _, err := strconv.Atoi(wi); err != nil {
			continue
		}
		wan, _ := wv.(map[string]any)
		connections, _ := wan["WANConnectionDevice"].(map[string]any)
		for ci, cv := range connections {
			if _, err := strconv.Atoi(ci); err != nil {
				continue
			}
			conn, _ := cv.(map[string]any)
			instances, _ := conn[kind].(map[string]any)
			for pi := range instances {
				if _, err := strconv.Atoi(pi); err != nil {
					continue
				}
				bases = append(bases, "InternetGatewayDevice.WANDevice."+wi+".WANConnectionDevice."+ci+"."+kind+"."+pi)
			}
		}
	}
	if len(bases) == 0 {
		seen := map[string]bool{}
		for path := range d.Parameters {
			suffix := ".Username"
			if kind == "WANIPConnection" {
				suffix = ".ExternalIPAddress"
			}
			if strings.Contains(path, "."+kind+".") && strings.HasSuffix(path, suffix) {
				base := strings.TrimSuffix(path, suffix)
				if !seen[base] {
					seen[base] = true
					bases = append(bases, base)
				}
			}
		}
	}
	sort.Strings(bases)
	return bases
}
func pppBases(d *genieacs.Device) []string { return connectionBases(d, "WANPPPConnection") }
func selectPPPoEBase(d *genieacs.Device, expected string) (string, error) {
	bases := pppBases(d)
	var matches, configured []string
	for _, b := range bases {
		u := genieStrVal(d.GetNestedValue(b + ".Username"))
		if u != "" {
			configured = append(configured, b)
		}
		if expected != "" && u == expected {
			matches = append(matches, b)
		}
	}
	if len(matches) == 1 {
		return matches[0], nil
	}
	if len(matches) > 1 {
		return "", ErrACSWANAmbiguous
	}
	if len(configured) == 1 {
		return configured[0], nil
	}
	if len(configured) == 0 && len(bases) == 1 {
		return bases[0], nil
	}
	return "", ErrACSWANAmbiguous
}
func pppParams(base, username, password string, enable bool) []genieacs.TaskParam {
	params := []genieacs.TaskParam{{Name: base + ".Username", Value: username, Type: "xsd:string"}, {Name: base + ".Password", Value: password, Type: "xsd:string"}}
	if enable {
		params = append(params, genieacs.TaskParam{Name: base + ".Enable", Value: true, Type: "xsd:boolean"})
	}
	return params
}
func taskCompleted(task *genieacs.Task, err error) error {
	if err != nil {
		return err
	}
	if task == nil || !task.Completed {
		return ErrACSProvisionPending
	}
	return nil
}

func populateDeviceMetrics(d *genieacs.Device, info *DeviceInfo) {
	info.SoftwareVersion = genieStrVal(d.GetNestedValue("InternetGatewayDevice.DeviceInfo.SoftwareVersion"))
	if n, ok := numericValue(d.GetNestedValue("InternetGatewayDevice.DeviceInfo.UpTime")); ok {
		v := int64(n)
		info.Uptime = &v
	}
	for w := 1; w <= 4; w++ {
		for c := 1; c <= 4; c++ {
			base := fmt.Sprintf("InternetGatewayDevice.WANDevice.%d.WANConnectionDevice.%d.WANPONInterfaceConfig", w, c)
			if info.RxPower == nil {
				if n, ok := numericValue(d.GetNestedValue(base + ".RXPower")); ok {
					info.RxPower = &n
				}
			}
			if info.TxPower == nil {
				if n, ok := numericValue(d.GetNestedValue(base + ".TXPower")); ok {
					info.TxPower = &n
				}
			}
		}
	}
}
func numericValue(v any) (float64, bool) {
	var f float64
	var err error
	switch n := v.(type) {
	case float64:
		f = n
	case int64:
		f = float64(n)
	case int:
		f = float64(n)
	case json.Number:
		f, err = n.Float64()
	case string:
		f, err = strconv.ParseFloat(n, 64)
	default:
		return 0, false
	}
	return f, err == nil && !math.IsNaN(f) && !math.IsInf(f, 0)
}

func currentWiFiSecurity(d *genieacs.Device, security string) (string, error) {
	if security == "" {
		security = genieStrVal(d.GetNestedValue("InternetGatewayDevice.LANDevice.1.WLANConfiguration.1.BeaconType"))
	}
	switch security {
	case "None", "WPA", "11i", "WPAand11i":
		return security, nil
	default:
		return "", errors.New("Mode keamanan WiFi belum diketahui atau tidak didukung")
	}
}
func recentlyInformed(d *genieacs.Device, maxAge time.Duration) bool {
	t, err := time.Parse(time.RFC3339Nano, d.LastInform)
	return err == nil && time.Since(t) >= -time.Minute && time.Since(t) < maxAge
}

// Serialize submissions across processes and against binding changes without
// borrowing a second connection from the database pool while holding the lock.
func (s *GenieACSService) submitONTTask(ctx context.Context, tenantID string, ont *model.ONT, submit func(context.Context) (*genieacs.Task, error)) (*genieacs.Task, error) {
	commandCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var task *genieacs.Task
	err := s.ontRepo.WithONTCommandLock(commandCtx, tenantID, ont.ID, func(current *model.ONT) error {
		if current == nil || current.SerialNumber != ont.SerialNumber || !current.UpdatedAt.Equal(ont.UpdatedAt) || !sameCustomer(current.CustomerID, ont.CustomerID) || !acsCustomerOwns(commandCtx, current) {
			return repository.ErrONTAssignmentConflict
		}
		var err error
		task, err = submit(commandCtx)
		return err
	})
	return task, err
}
func sameCustomer(a, b *string) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

type acsCustomerKey struct{}

// WithACSCustomer carries the portal customer's identity through device lookups
// and command locks; staff actions remain authorized by tenant permissions.
func WithACSCustomer(ctx context.Context, customerID string) context.Context {
	return context.WithValue(ctx, acsCustomerKey{}, customerID)
}
func acsCustomerOwns(ctx context.Context, ont *model.ONT) bool {
	expected, restricted := ctx.Value(acsCustomerKey{}).(string)
	return !restricted || (expected != "" && ont != nil && ont.CustomerID != nil && *ont.CustomerID == expected)
}
func (s *GenieACSService) refreshONTParams(ctx context.Context, tenantID string, ont *model.ONT, deviceID string, paths []string, timeoutMs int) bool {
	task, err := s.submitONTTask(ctx, tenantID, ont, func(commandCtx context.Context) (*genieacs.Task, error) {
		return s.client.RefreshObjects(commandCtx, deviceID, paths, timeoutMs)
	})
	return err == nil && task != nil && task.Completed
}
