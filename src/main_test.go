package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

const testProject = "app:12345678-1234-1234-1234-123456789012"

func inputs(values map[string]string) func(string) string {
	return func(name string) string { return values[name] }
}

func baseInputs() map[string]string {
	return map[string]string{
		"project_uid":   testProject,
		"firmware_file": "app.bin",
		"token":         "pat",
		"device_uid":    "dev:1",
	}
}

func TestConfigFromInputs(t *testing.T) {
	tests := []struct {
		name    string
		change  map[string]string
		wantErr string
	}{
		{name: "token and device", change: nil},
		{name: "missing project", change: map[string]string{"project_uid": ""}, wantErr: "project_uid is required"},
		{name: "missing firmware", change: map[string]string{"firmware_file": ""}, wantErr: "firmware_file is required"},
		{name: "no credentials", change: map[string]string{"token": ""}, wantErr: "token is required"},
		{name: "client id without secret", change: map[string]string{"token": "", "client_id": "id"}, wantErr: "token is required"},
		{name: "deprecated client credentials", change: map[string]string{"token": "", "client_id": "id", "client_secret": "secret"}},
		{name: "several fleets", change: map[string]string{"fleet_uid": "fleet:a,fleet:b"}, wantErr: "single fleet"},
		{name: "no filters", change: map[string]string{"device_uid": ""}, wantErr: "no device filters set"},
		{name: "blank filter", change: map[string]string{"device_uid": " , "}, wantErr: "no device filters set"},
		{name: "no filters with all_devices", change: map[string]string{"device_uid": "", "all_devices": "true"}},
		{name: "all_devices false", change: map[string]string{"device_uid": "", "all_devices": "false"}, wantErr: "no device filters set"},
		{name: "invalid all_devices", change: map[string]string{"all_devices": "yes please"}, wantErr: "all_devices must be true or false"},
		{name: "tag only", change: map[string]string{"device_uid": "", "tag": "production"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			values := baseInputs()
			for k, v := range tt.change {
				values[k] = v
			}

			config, err := configFromInputs(inputs(values))
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if config.ProjectUID != testProject {
					t.Errorf("ProjectUID = %q", config.ProjectUID)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("error = %v, want it to contain %q", err, tt.wantErr)
			}
		})
	}
}

func TestDFUQuery(t *testing.T) {
	tests := []struct {
		name   string
		config DeploymentConfig
		want   string
	}{
		{
			name:   "single tag uses the tag parameter",
			config: DeploymentConfig{Tag: "production"},
			want:   "tag=production",
		},
		{
			name:   "comma-separated values become repeated parameters",
			config: DeploymentConfig{DeviceUID: "dev:1, dev:2", Tag: "a,,b,"},
			want:   "deviceUID=dev%3A1&deviceUID=dev%3A2&tag=a&tag=b",
		},
		{
			name: "every filter",
			config: DeploymentConfig{
				DeviceUID:        "dev:1",
				Tag:              "t",
				SerialNumber:     "SN1",
				FleetUID:         "fleet:1",
				ProductUID:       "com.acme:p",
				NotecardFirmware: "8.1",
				Location:         "London",
				SKU:              "NOTE-WBNAW",
			},
			want: "deviceUID=dev%3A1&fleetUID=fleet%3A1&location=London&notecardFirmware=8.1&productUID=com.acme%3Ap&serialNumber=SN1&sku=NOTE-WBNAW&tag=t",
		},
		{
			name:   "no filters",
			config: DeploymentConfig{},
			want:   "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.config.DFUQuery().Encode(); got != tt.want {
				t.Errorf("DFUQuery() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestAddCommaSeparatedParams(t *testing.T) {
	tests := []struct {
		value string
		want  []string
	}{
		{"one", []string{"one"}},
		{"a,b,c", []string{"a", "b", "c"}},
		{" a , b ", []string{"a", "b"}},
		{"a,,b,", []string{"a", "b"}},
		{"", nil},
		{" , ", nil},
	}

	for _, tt := range tests {
		query := url.Values{}
		addCommaSeparatedParams(query, "p", tt.value)
		if got := query["p"]; !reflect.DeepEqual(got, tt.want) {
			t.Errorf("addCommaSeparatedParams(%q) = %v, want %v", tt.value, got, tt.want)
		}
	}
}

type recordedRequest struct {
	Method string
	Path   string
	Query  url.Values
	Auth   string
	Body   string
}

type fakeNotehub struct {
	server   *httptest.Server
	requests []recordedRequest
	devices  []string
	failDFU  bool
	// rateLimited makes this many requests fail with 429 before any succeed
	rateLimited int
}

func newFakeNotehub(t *testing.T, devices ...string) *fakeNotehub {
	t.Helper()
	f := &fakeNotehub{devices: devices}
	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		f.requests = append(f.requests, recordedRequest{
			Method: r.Method,
			Path:   r.URL.Path,
			Query:  r.URL.Query(),
			Auth:   r.Header.Get("Authorization"),
			Body:   string(body),
		})

		if f.rateLimited > 0 {
			f.rateLimited--
			w.Header().Set("Retry-After", "1")
			http.Error(w, `{"err":"rate limit exceeded"}`, http.StatusTooManyRequests)
			return
		}

		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/oauth2/token":
			form, _ := url.ParseQuery(string(body))
			if form.Get("grant_type") != "client_credentials" || form.Get("client_id") != "id" || form.Get("client_secret") != "secret" {
				http.Error(w, `{"error":"invalid_client"}`, http.StatusUnauthorized)
				return
			}
			json.NewEncoder(w).Encode(map[string]any{"access_token": "exchanged", "expires_in": 1800})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/projects/"+testProject+"/devices":
			list := []map[string]string{}
			for _, d := range f.devices {
				list = append(list, map[string]string{"uid": d})
			}
			json.NewEncoder(w).Encode(map[string]any{"devices": list, "has_more": false})
		case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/v1/projects/"+testProject+"/firmware/host/"):
			name := strings.TrimSuffix(filepath.Base(r.URL.Path), ".bin")
			json.NewEncoder(w).Encode(map[string]any{"filename": name + "$20261204120000.bin"})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/projects/"+testProject+"/dfu/host/update":
			if f.failDFU {
				http.Error(w, `{"err":"update already in progress"}`, http.StatusBadRequest)
				return
			}
			w.Write([]byte("null"))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(f.server.Close)
	return f
}

func (f *fakeNotehub) client() *NotehubClient {
	c := NewNotehubClient()
	c.baseURL = f.server.URL + "/v1"
	c.tokenURL = f.server.URL + "/oauth2/token"
	return c
}

func (f *fakeNotehub) calls() []string {
	var calls []string
	for _, r := range f.requests {
		calls = append(calls, r.Method+" "+r.Path)
	}
	return calls
}

// inFirmwareWorkspace runs the test from a temporary directory holding firmware/app.bin
func inFirmwareWorkspace(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "firmware"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "firmware", "app.bin"), []byte("firmware bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chdir(wd) })
}

func mustConfig(t *testing.T, change map[string]string) *DeploymentConfig {
	t.Helper()
	values := baseInputs()
	for k, v := range change {
		values[k] = v
	}
	config, err := configFromInputs(inputs(values))
	if err != nil {
		t.Fatal(err)
	}
	return config
}

func TestDeployFirmware_Token(t *testing.T) {
	inFirmwareWorkspace(t)
	fake := newFakeNotehub(t, "dev:1")
	config := mustConfig(t, map[string]string{"device_uid": "", "tag": "production,beta"})

	filename, err := deployFirmware(context.Background(), fake.client(), config)
	if err != nil {
		t.Fatal(err)
	}
	if filename != "app$20261204120000.bin" {
		t.Errorf("filename = %q", filename)
	}

	wantCalls := []string{
		"GET /v1/projects/" + testProject + "/devices",
		"PUT /v1/projects/" + testProject + "/firmware/host/app.bin",
		"POST /v1/projects/" + testProject + "/dfu/host/update",
	}
	if got := fake.calls(); !reflect.DeepEqual(got, wantCalls) {
		t.Fatalf("calls = %v, want %v", got, wantCalls)
	}
	for _, r := range fake.requests {
		if r.Auth != "Bearer pat" {
			t.Errorf("%s %s Authorization = %q, want the personal access token", r.Method, r.Path, r.Auth)
		}
	}

	preview, upload, dfu := fake.requests[0], fake.requests[1], fake.requests[2]
	if got := preview.Query["tag"]; !reflect.DeepEqual(got, []string{"production", "beta"}) {
		t.Errorf("device list tag = %v", got)
	}
	if upload.Body != "firmware bytes" {
		t.Errorf("upload body = %q", upload.Body)
	}
	if got := dfu.Query["tag"]; !reflect.DeepEqual(got, []string{"production", "beta"}) {
		t.Errorf("DFU tag = %v", got)
	}
	if _, ok := dfu.Query["tags"]; ok {
		t.Error("DFU request sent the tags parameter, which Notehub ignores")
	}
	if dfu.Body != `{"filename":"app$20261204120000.bin"}` {
		t.Errorf("DFU body = %s", dfu.Body)
	}
}

func TestDeployFirmware_DeprecatedClientCredentials(t *testing.T) {
	inFirmwareWorkspace(t)
	fake := newFakeNotehub(t, "dev:1")
	config := mustConfig(t, map[string]string{"token": "", "client_id": "id", "client_secret": "secret"})

	if _, err := deployFirmware(context.Background(), fake.client(), config); err != nil {
		t.Fatal(err)
	}
	if got := fake.calls()[0]; got != "POST /oauth2/token" {
		t.Fatalf("first call = %s, want the token exchange", got)
	}
	for _, r := range fake.requests[1:] {
		if r.Auth != "Bearer exchanged" {
			t.Errorf("%s %s Authorization = %q, want the exchanged token", r.Method, r.Path, r.Auth)
		}
	}
}

func TestDeployFirmware_BadClientCredentials(t *testing.T) {
	inFirmwareWorkspace(t)
	fake := newFakeNotehub(t, "dev:1")
	config := mustConfig(t, map[string]string{"token": "", "client_id": "id", "client_secret": "wrong"})

	_, err := deployFirmware(context.Background(), fake.client(), config)
	if err == nil || !strings.Contains(err.Error(), "authentication failed") || !strings.Contains(err.Error(), "status 401") {
		t.Fatalf("error = %v", err)
	}
	if len(fake.requests) != 1 {
		t.Errorf("calls = %v, want only the token exchange", fake.calls())
	}
}

func TestDeployFirmware_NoMatchingDevices(t *testing.T) {
	inFirmwareWorkspace(t)
	fake := newFakeNotehub(t)
	config := mustConfig(t, map[string]string{"device_uid": "", "tag": "no-such-tag"})

	_, err := deployFirmware(context.Background(), fake.client(), config)
	if err == nil || !strings.Contains(err.Error(), "no devices in the project match") {
		t.Fatalf("error = %v", err)
	}
	if got := fake.calls(); len(got) != 1 {
		t.Errorf("calls = %v, want only the device list", got)
	}
}

func TestDeployFirmware_AllDevices(t *testing.T) {
	inFirmwareWorkspace(t)
	fake := newFakeNotehub(t, "dev:1", "dev:2")
	config := mustConfig(t, map[string]string{"device_uid": "", "all_devices": "true"})

	if _, err := deployFirmware(context.Background(), fake.client(), config); err != nil {
		t.Fatal(err)
	}
	dfu := fake.requests[len(fake.requests)-1]
	if len(dfu.Query) != 0 {
		t.Errorf("DFU query = %v, want no filters", dfu.Query)
	}
}

func TestDeployFirmware_MissingFile(t *testing.T) {
	inFirmwareWorkspace(t)
	fake := newFakeNotehub(t, "dev:1")
	config := mustConfig(t, map[string]string{"firmware_file": "missing.bin"})

	_, err := deployFirmware(context.Background(), fake.client(), config)
	if err == nil || !strings.Contains(err.Error(), "firmware file not found: firmware/missing.bin") {
		t.Fatalf("error = %v", err)
	}
	if len(fake.requests) != 0 {
		t.Errorf("calls = %v, want none", fake.calls())
	}
}

func TestDeployFirmware_DFUError(t *testing.T) {
	inFirmwareWorkspace(t)
	fake := newFakeNotehub(t, "dev:1")
	fake.failDFU = true
	config := mustConfig(t, nil)

	_, err := deployFirmware(context.Background(), fake.client(), config)
	if err == nil || !strings.Contains(err.Error(), "status 400") || !strings.Contains(err.Error(), "update already in progress") {
		t.Fatalf("error = %v", err)
	}
	if strings.HasSuffix(err.Error(), "\n") {
		t.Errorf("error ends with a newline: %q", err.Error())
	}
}

func fastRetries(t *testing.T) {
	t.Helper()
	minDelay, maxDelay := minRetryDelay, maxRetryDelay
	minRetryDelay, maxRetryDelay = time.Millisecond, time.Millisecond
	t.Cleanup(func() { minRetryDelay, maxRetryDelay = minDelay, maxDelay })
}

func TestDeployFirmware_RetriesRateLimit(t *testing.T) {
	inFirmwareWorkspace(t)
	fastRetries(t)
	fake := newFakeNotehub(t, "dev:1")
	config := mustConfig(t, nil)

	// The device list is limited once and the upload twice
	fake.rateLimited = 1
	client := fake.client()
	devices, err := client.MatchingDevices(context.Background(), config)
	if err != nil || len(devices.Devices) != 1 {
		t.Fatalf("MatchingDevices = %v, %v", devices, err)
	}
	client.SetToken("pat")
	fake.rateLimited = 2
	if _, err := client.UploadFirmware(context.Background(), testProject, "firmware/app.bin"); err != nil {
		t.Fatal(err)
	}

	uploads := fake.requests[2:]
	if len(uploads) != 3 {
		t.Fatalf("upload attempts = %d, want 3", len(uploads))
	}
	for i, r := range uploads {
		if r.Body != "firmware bytes" {
			t.Errorf("upload attempt %d body = %q, want the full firmware", i+1, r.Body)
		}
		if r.Auth != "Bearer pat" {
			t.Errorf("upload attempt %d Authorization = %q", i+1, r.Auth)
		}
	}
}

func TestDeployFirmware_GivesUpOnRateLimit(t *testing.T) {
	inFirmwareWorkspace(t)
	fastRetries(t)
	fake := newFakeNotehub(t, "dev:1")
	fake.rateLimited = 100
	config := mustConfig(t, nil)

	_, err := deployFirmware(context.Background(), fake.client(), config)
	if err == nil || !strings.Contains(err.Error(), "status 429") {
		t.Fatalf("error = %v", err)
	}
	if len(fake.requests) != maxAttempts {
		t.Errorf("attempts = %d, want %d", len(fake.requests), maxAttempts)
	}
}

func TestRetryDelay(t *testing.T) {
	tests := []struct {
		header string
		want   time.Duration
	}{
		{"3", 3 * time.Second},
		{" 1 ", time.Second},
		{"", 2 * time.Second},
		{"0", 2 * time.Second},
		{"soon", 2 * time.Second},
		{"Wed, 21 Oct 2026 07:28:00 GMT", 2 * time.Second},
		{"3600", 60 * time.Second},
	}
	for _, tt := range tests {
		if got := retryDelay(tt.header); got != tt.want {
			t.Errorf("retryDelay(%q) = %s, want %s", tt.header, got, tt.want)
		}
	}
}

func TestNewNotehubClient(t *testing.T) {
	c := NewNotehubClient()
	if c.baseURL != "https://api.notefile.net/v1" {
		t.Errorf("baseURL = %q", c.baseURL)
	}
	if c.tokenURL != "https://notehub.io/oauth2/token" {
		t.Errorf("tokenURL = %q", c.tokenURL)
	}
	if c.accessToken != "" {
		t.Error("new client should have no token")
	}
}
