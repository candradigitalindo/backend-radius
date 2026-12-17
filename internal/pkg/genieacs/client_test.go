package genieacs

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/candrasyahputra/radius-server/internal/config"
)

func TestRefreshTaskPayloadAndConnectionRequest(t *testing.T) {
	tests := []struct {
		name       string
		invoke     func(*Client) (*Task, error)
		wantName   string
		wantObject string
		wantPaths  []string
		wake       bool
	}{
		{"object", func(c *Client) (*Task, error) {
			return c.RefreshObject(context.Background(), "device-1", "InternetGatewayDevice.LANDevice.1.Hosts.Host.")
		}, "refreshObject", "InternetGatewayDevice.LANDevice.1.Hosts.Host", nil, true},
		{"root object", func(c *Client) (*Task, error) {
			return c.RefreshObject(context.Background(), "device-1", "")
		}, "refreshObject", "", nil, true},
		{"background", func(c *Client) (*Task, error) {
			return c.RefreshObjects(context.Background(), "device-1", []string{"InternetGatewayDevice.", "InternetGatewayDevice.DeviceInfo.UpTime"}, 0)
		}, "getParameterValues", "", []string{"InternetGatewayDevice", "InternetGatewayDevice.DeviceInfo.UpTime"}, false},
		{"reboot", func(c *Client) (*Task, error) {
			return c.Reboot(context.Background(), "device-1")
		}, "reboot", "", nil, true},
		{"wifi write", func(c *Client) (*Task, error) {
			return c.SetParameterValues(context.Background(), "device-1", []TaskParam{{Name: "InternetGatewayDevice.LANDevice.1.WLANConfiguration.1.SSID", Value: "new-name", Type: "xsd:string"}})
		}, "setParameterValues", "", nil, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			posts := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet {
					assertPendingTaskQuery(t, r, "device-1")
					_, _ = w.Write([]byte(`[]`))
					return
				}
				posts++
				if got := r.URL.Query().Has("connection_request"); got != tt.wake {
					t.Errorf("connection_request=%v, want %v", got, tt.wake)
				}
				var body map[string]json.RawMessage
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
				}
				var task Task
				encoded, _ := json.Marshal(body)
				if err := json.Unmarshal(encoded, &task); err != nil {
					t.Error(err)
				}
				if task.Name != tt.wantName || task.ObjectName != tt.wantObject || !reflect.DeepEqual(task.ParameterNames, tt.wantPaths) {
					t.Errorf("unexpected task: %#v", task)
				}
				if tt.wantName == "refreshObject" {
					if _, ok := body["objectName"]; !ok {
						t.Error("root refresh requires an explicit objectName, including when empty")
					}
				}
				_, _ = w.Write([]byte(`{"_id":"task-1"}`))
			}))
			defer srv.Close()
			c := NewClient(config.GenieACSConfig{URL: srv.URL})
			task, err := tt.invoke(c)
			if err != nil || task == nil || !task.Completed || posts != 1 {
				t.Fatalf("task=%#v err=%v posts=%d", task, err, posts)
			}
		})
	}
}

func assertPendingTaskQuery(t *testing.T, r *http.Request, deviceID string) {
	t.Helper()
	var query map[string]string
	if err := json.Unmarshal([]byte(r.URL.Query().Get("query")), &query); err != nil {
		t.Errorf("invalid task query: %v", err)
	}
	if r.URL.Path != "/tasks" || query["device"] != deviceID || len(query) != 1 || r.URL.Query().Get("limit") != "1" || r.URL.Query().Get("projection") == "" {
		t.Errorf("unbounded or incorrectly scoped preflight: %s", r.URL.String())
	}
}

func TestPendingTaskBlocksCommandsAndReusesReadWithoutWaking(t *testing.T) {
	for _, existing := range []Task{
		{ID: "same-read", Name: "getParameterValues", ParameterNames: []string{"Device.DeviceInfo.UpTime"}},
		{ID: "different-read", Name: "getParameterValues", ParameterNames: []string{"Device.DeviceInfo.SoftwareVersion"}},
		{ID: "legacy-invalid-read", Name: "getParameterValues", ParameterNames: []string{"InternetGatewayDevice."}},
		{ID: "old-write", Name: "setParameterValues"},
	} {
		for _, name := range []string{"getParameterValues", "refreshObject", "setParameterValues", "reboot"} {
			t.Run(existing.ID+"/"+name, func(t *testing.T) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Method != http.MethodGet {
						t.Errorf("pending queue must not be changed or woken: %s", r.Method)
						w.WriteHeader(http.StatusInternalServerError)
						return
					}
					assertPendingTaskQuery(t, r, "device-1")
					_ = json.NewEncoder(w).Encode([]Task{existing})
				}))
				defer srv.Close()
				c := NewClient(config.GenieACSConfig{URL: srv.URL})
				task, err := c.CreateTask(context.Background(), "device-1", Task{Name: name}, 5000)
				if name == "getParameterValues" || name == "refreshObject" {
					if err != nil || task == nil || task.ID != existing.ID || task.Completed {
						t.Fatalf("read must reuse pending task without claiming completion: task=%#v err=%v", task, err)
					}
				} else if !errors.Is(err, ErrPendingTasks) || task != nil {
					t.Fatalf("command must be blocked: task=%#v err=%v", task, err)
				}
			})
		}
	}
}

func TestTaskPreflightFailureDoesNotSubmit(t *testing.T) {
	for _, response := range []struct {
		body string
		code int
	}{{"not-json", http.StatusOK}, {`{}`, http.StatusOK}, {`null`, http.StatusOK}, {`[]`, http.StatusInternalServerError}} {
		t.Run(response.body+http.StatusText(response.code), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet {
					t.Error("submitted task after failed preflight")
				}
				w.WriteHeader(response.code)
				_, _ = w.Write([]byte(response.body))
			}))
			defer srv.Close()
			c := NewClient(config.GenieACSConfig{URL: srv.URL})
			if _, err := c.Reboot(context.Background(), "device-1"); err == nil {
				t.Fatal("expected preflight error")
			}
		})
	}
}

func TestCreateTaskQueuedResponseIsNotCompleted(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			_, _ = w.Write([]byte(`[]`))
			return
		}
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{"_id":"pending","name":"reboot"}`))
	}))
	defer srv.Close()
	c := NewClient(config.GenieACSConfig{URL: srv.URL})
	task, err := c.Reboot(context.Background(), "device-1")
	if err != nil || task == nil || task.Completed {
		t.Fatalf("queued task cannot confirm execution: task=%#v err=%v", task, err)
	}
}

func TestDeviceQueriesEscapeIdentifiers(t *testing.T) {
	identifier := "a\"\\b\n,$ne"
	for _, key := range []string{"_id", "_deviceId._SerialNumber"} {
		t.Run(key, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var query map[string]string
				if err := json.Unmarshal([]byte(r.URL.Query().Get("query")), &query); err != nil || len(query) != 1 || query[key] != identifier {
					t.Errorf("identifier was not safely encoded: query=%#v err=%v", query, err)
				}
				_, _ = w.Write([]byte(`[]`))
			}))
			defer srv.Close()
			c := NewClient(config.GenieACSConfig{URL: srv.URL})
			var err error
			if key == "_id" {
				_, err = c.GetDevice(context.Background(), identifier)
			} else {
				_, err = c.FindDeviceBySerialNumber(context.Background(), identifier)
			}
			if err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestDeviceLookupsFailClosedOnAmbiguousOrMismatchedResponses(t *testing.T) {
	for _, tt := range []struct {
		name     string
		bySerial bool
		response string
		wantErr  error
	}{
		{"duplicate serial", true, `[{"_id":"a","_deviceId":{"_SerialNumber":"wanted"}},{"_id":"b","_deviceId":{"_SerialNumber":"wanted"}}]`, ErrAmbiguousDeviceSerial},
		{"different serial", true, `[{"_id":"a","_deviceId":{"_SerialNumber":"foreign"}}]`, nil},
		{"different id", false, `[{"_id":"foreign","_deviceId":{"_SerialNumber":"serial"}}]`, nil},
		{"multiple ids", false, `[{"_id":"wanted"},{"_id":"foreign"}]`, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(tt.response))
			}))
			defer srv.Close()
			c := NewClient(config.GenieACSConfig{URL: srv.URL})
			var device *Device
			var err error
			if tt.bySerial {
				device, err = c.FindDeviceBySerialNumber(context.Background(), "wanted")
			} else {
				device, err = c.GetDevice(context.Background(), "wanted")
			}
			if err == nil || device != nil || (tt.wantErr != nil && !errors.Is(err, tt.wantErr)) {
				t.Fatalf("unsafe lookup accepted: device=%#v err=%v", device, err)
			}
		})
	}
}

func TestConcurrentReadsCreateOnlyOnePendingTask(t *testing.T) {
	var mu sync.Mutex
	posts := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Method == http.MethodGet {
			if posts == 0 {
				_, _ = w.Write([]byte(`[]`))
			} else {
				_, _ = w.Write([]byte(`[{"_id":"pending","name":"getParameterValues"}]`))
			}
			return
		}
		posts++
		if r.URL.Query().Has("connection_request") {
			t.Error("background read must not wake the device")
		}
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{"_id":"pending","name":"getParameterValues"}`))
	}))
	defer srv.Close()
	c := NewClient(config.GenieACSConfig{URL: srv.URL})
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if task, err := c.RefreshObjects(context.Background(), "device-1", []string{"Device.DeviceInfo.UpTime"}, 0); err != nil || task == nil || task.Completed {
				t.Errorf("task=%#v err=%v", task, err)
			}
		}()
	}
	wg.Wait()
	if posts != 1 {
		t.Fatalf("created %d duplicate pending tasks", posts)
	}
}

func TestTaskLockWaitHonorsContext(t *testing.T) {
	c := NewClient(config.GenieACSConfig{})
	unlock, err := c.lockDeviceTasks(context.Background(), "device-1")
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := c.lockDeviceTasks(ctx, "device-1"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("lock wait ignored context: %v", err)
	}
}
