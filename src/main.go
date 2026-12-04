package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/sethvargo/go-githubactions"
)

const (
	defaultBaseURL  = "https://api.notefile.net/v1"
	defaultTokenURL = "https://notehub.io/oauth2/token"
	firmwareDir     = "./firmware"
	previewPageSize = 100
	maxAttempts     = 5
)

var (
	minRetryDelay = 2 * time.Second
	maxRetryDelay = 60 * time.Second
)

func main() {
	ctx := context.Background()
	action := githubactions.New()

	config, err := configFromInputs(action.GetInput)
	if err != nil {
		fail(action, "Invalid inputs: %v", err)
	}
	for _, secret := range []string{config.Token, config.ClientSecret} {
		if secret != "" {
			action.AddMask(secret)
		}
	}
	if config.Token == "" {
		action.Warningf("client_id and client_secret are deprecated: create a Notehub personal access token and pass it as the token input instead")
	}

	log.Printf("Starting firmware deployment to Notehub...")
	log.Printf("Project UID: %s", config.ProjectUID)
	log.Printf("Firmware File: %s", config.FirmwareFile)

	filename, err := deployFirmware(ctx, NewNotehubClient(), config)
	if err != nil {
		fail(action, "Deployment failed: %v", err)
	}

	action.SetOutput("deployment_status", "success")
	action.SetOutput("firmware_filename", filename)
	log.Printf("✅ Firmware deployment completed successfully")
}

func fail(action *githubactions.Action, format string, args ...any) {
	action.SetOutput("deployment_status", "failure")
	action.Fatalf(format, args...)
}

// DeploymentConfig contains all the configuration for firmware deployment
type DeploymentConfig struct {
	ProjectUID       string
	FirmwareFile     string
	Token            string
	ClientID         string
	ClientSecret     string
	DeviceUID        string
	Tag              string
	SerialNumber     string
	FleetUID         string
	ProductUID       string
	NotecardFirmware string
	Location         string
	SKU              string
	AllDevices       bool
}

// configFromInputs reads and validates the action inputs.
func configFromInputs(getInput func(string) string) (*DeploymentConfig, error) {
	config := &DeploymentConfig{
		ProjectUID:       getInput("project_uid"),
		FirmwareFile:     getInput("firmware_file"),
		Token:            getInput("token"),
		ClientID:         getInput("client_id"),
		ClientSecret:     getInput("client_secret"),
		DeviceUID:        getInput("device_uid"),
		Tag:              getInput("tag"),
		SerialNumber:     getInput("serial_number"),
		FleetUID:         getInput("fleet_uid"),
		ProductUID:       getInput("product_uid"),
		NotecardFirmware: getInput("notecard_firmware"),
		Location:         getInput("location"),
		SKU:              getInput("sku"),
	}

	if raw := getInput("all_devices"); raw != "" {
		allDevices, err := strconv.ParseBool(raw)
		if err != nil {
			return nil, fmt.Errorf("all_devices must be true or false, got %q", raw)
		}
		config.AllDevices = allDevices
	}

	if err := config.Validate(); err != nil {
		return nil, err
	}
	return config, nil
}

// Validate checks that the inputs describe a deployment the action can run safely.
func (c *DeploymentConfig) Validate() error {
	if c.ProjectUID == "" {
		return errors.New("project_uid is required")
	}
	if c.FirmwareFile == "" {
		return errors.New("firmware_file is required")
	}
	if c.Token == "" && (c.ClientID == "" || c.ClientSecret == "") {
		return errors.New("token is required (or the deprecated client_id and client_secret)")
	}
	if strings.Contains(c.FleetUID, ",") {
		return errors.New("fleet_uid accepts a single fleet")
	}
	if len(c.DFUQuery()) == 0 && !c.AllDevices {
		return errors.New("no device filters set, which would update every device in the project: set a filter such as device_uid, tag or fleet_uid, or set all_devices: true")
	}
	return nil
}

// DFUQuery returns the device filters as Notehub API query parameters.
func (c *DeploymentConfig) DFUQuery() url.Values {
	query := url.Values{}
	addCommaSeparatedParams(query, "deviceUID", c.DeviceUID)
	addCommaSeparatedParams(query, "tag", c.Tag)
	addCommaSeparatedParams(query, "serialNumber", c.SerialNumber)
	addCommaSeparatedParams(query, "fleetUID", c.FleetUID)
	addCommaSeparatedParams(query, "productUID", c.ProductUID)
	addCommaSeparatedParams(query, "notecardFirmware", c.NotecardFirmware)
	addCommaSeparatedParams(query, "location", c.Location)
	addCommaSeparatedParams(query, "sku", c.SKU)
	return query
}

// addCommaSeparatedParams adds each comma-separated value as its own query parameter
func addCommaSeparatedParams(queryParams url.Values, paramName, value string) {
	for _, v := range strings.Split(value, ",") {
		if v = strings.TrimSpace(v); v != "" {
			queryParams.Add(paramName, v)
		}
	}
}

// NotehubClient handles API communication with Notehub
type NotehubClient struct {
	httpClient  *http.Client
	accessToken string
	baseURL     string
	tokenURL    string
}

// OAuth2TokenResponse represents the response from OAuth2 token endpoint
type OAuth2TokenResponse struct {
	AccessToken string `json:"access_token"`
	TokenType   string `json:"token_type"`
	ExpiresIn   int    `json:"expires_in"`
}

// FirmwareUploadResponse represents the response from firmware upload
type FirmwareUploadResponse struct {
	Filename string `json:"filename"`
}

// DFURequest represents the payload for triggering device firmware update
type DFURequest struct {
	Filename string `json:"filename"`
}

// DevicesResponse is the part of the device list response the action reads
type DevicesResponse struct {
	Devices []struct {
		UID string `json:"uid"`
	} `json:"devices"`
	HasMore bool `json:"has_more"`
}

// NewNotehubClient creates a new Notehub API client
func NewNotehubClient() *NotehubClient {
	return &NotehubClient{
		httpClient: &http.Client{
			Timeout: 2 * time.Minute,
		},
		baseURL:  defaultBaseURL,
		tokenURL: defaultTokenURL,
	}
}

// SetToken uses a personal access token for every request
func (c *NotehubClient) SetToken(token string) {
	c.accessToken = token
}

// Authenticate exchanges deprecated OAuth2 client credentials for an access token
func (c *NotehubClient) Authenticate(ctx context.Context, clientID, clientSecret string) error {
	log.Printf("Obtaining OAuth2 bearer token from Notehub...")

	data := url.Values{}
	data.Set("grant_type", "client_credentials")
	data.Set("client_id", clientID)
	data.Set("client_secret", clientSecret)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.tokenURL, strings.NewReader(data.Encode()))
	if err != nil {
		return fmt.Errorf("failed to create OAuth2 request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	body, err := c.do(req)
	if err != nil {
		return fmt.Errorf("OAuth2 request failed: %w", err)
	}

	var tokenResp OAuth2TokenResponse
	if err := json.Unmarshal(body, &tokenResp); err != nil {
		return fmt.Errorf("failed to parse OAuth2 response: %w", err)
	}
	if tokenResp.AccessToken == "" {
		return fmt.Errorf("OAuth2 response missing access token")
	}

	c.accessToken = tokenResp.AccessToken
	log.Printf("✅ OAuth2 token obtained successfully")
	return nil
}

// UploadFirmware uploads a firmware binary file to Notehub
func (c *NotehubClient) UploadFirmware(ctx context.Context, projectUID, firmwareFile string) (*FirmwareUploadResponse, error) {
	log.Printf("Uploading firmware to Notehub...")

	fileData, err := os.ReadFile(firmwareFile)
	if err != nil {
		return nil, fmt.Errorf("failed to read firmware file: %w", err)
	}

	filename := filepath.Base(firmwareFile)
	log.Printf("  - Project: %s", projectUID)
	log.Printf("  - File: %s", filename)
	log.Printf("  - Size: %d bytes", len(fileData))

	uploadURL := fmt.Sprintf("%s/projects/%s/firmware/host/%s", c.baseURL, projectUID, url.PathEscape(filename))
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, uploadURL, bytes.NewReader(fileData))
	if err != nil {
		return nil, fmt.Errorf("failed to create upload request: %w", err)
	}
	req.Header.Set("Content-Type", "application/octet-stream")

	body, err := c.do(req)
	if err != nil {
		return nil, fmt.Errorf("firmware upload failed: %w", err)
	}

	var uploadResp FirmwareUploadResponse
	if err := json.Unmarshal(body, &uploadResp); err != nil {
		return nil, fmt.Errorf("failed to parse upload response: %w", err)
	}
	if uploadResp.Filename == "" {
		return nil, fmt.Errorf("upload response missing filename: %s", string(body))
	}

	log.Printf("✅ Firmware upload successful")
	log.Printf("✅ Captured uploaded filename: %s", uploadResp.Filename)
	return &uploadResp, nil
}

// MatchingDevices lists the devices the DFU filters select, up to one page
func (c *NotehubClient) MatchingDevices(ctx context.Context, config *DeploymentConfig) (*DevicesResponse, error) {
	query := config.DFUQuery()
	query.Set("pageSize", strconv.Itoa(previewPageSize))
	devicesURL := fmt.Sprintf("%s/projects/%s/devices?%s", c.baseURL, config.ProjectUID, query.Encode())

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, devicesURL, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create device list request: %w", err)
	}

	body, err := c.do(req)
	if err != nil {
		return nil, fmt.Errorf("device list request failed: %w", err)
	}

	var devices DevicesResponse
	if err := json.Unmarshal(body, &devices); err != nil {
		return nil, fmt.Errorf("failed to parse device list response: %w", err)
	}
	return &devices, nil
}

// TriggerDFU initiates a device firmware update for targeted devices
func (c *NotehubClient) TriggerDFU(ctx context.Context, config *DeploymentConfig, filename string) error {
	log.Printf("Triggering device firmware update...")

	dfuURL := fmt.Sprintf("%s/projects/%s/dfu/host/update", c.baseURL, config.ProjectUID)
	if query := config.DFUQuery(); len(query) > 0 {
		dfuURL += "?" + query.Encode()
	}
	log.Printf("DFU URL: %s", dfuURL)

	payloadBytes, err := json.Marshal(DFURequest{Filename: filename})
	if err != nil {
		return fmt.Errorf("failed to marshal DFU payload: %w", err)
	}
	log.Printf("Payload: %s", string(payloadBytes))

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, dfuURL, bytes.NewReader(payloadBytes))
	if err != nil {
		return fmt.Errorf("failed to create DFU request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	body, err := c.do(req)
	if err != nil {
		return fmt.Errorf("device firmware update failed: %w", err)
	}

	log.Printf("✅ Device firmware update triggered successfully")
	log.Printf("Response: %s", string(body))
	return nil
}

// do sends the request with the access token, if any, and returns the body of a 2xx response.
// It retries rate-limited requests after the delay Notehub asks for.
func (c *NotehubClient) do(req *http.Request) ([]byte, error) {
	if c.accessToken != "" {
		req.Header.Set("Authorization", "Bearer "+c.accessToken)
	}

	for attempt := 1; ; attempt++ {
		status, retryAfter, body, err := c.send(req)
		if err != nil {
			return nil, err
		}
		if status >= 200 && status < 300 {
			return body, nil
		}
		if status != http.StatusTooManyRequests || attempt == maxAttempts {
			return nil, fmt.Errorf("status %d: %s", status, strings.TrimSpace(string(body)))
		}

		log.Printf("Notehub rate limit reached, retrying in %s", retryAfter)
		select {
		case <-req.Context().Done():
			return nil, req.Context().Err()
		case <-time.After(retryAfter):
		}
		if req.GetBody != nil {
			if req.Body, err = req.GetBody(); err != nil {
				return nil, fmt.Errorf("failed to rewind request body: %w", err)
			}
		}
	}
}

func (c *NotehubClient) send(req *http.Request) (int, time.Duration, []byte, error) {
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return 0, 0, nil, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return 0, 0, nil, fmt.Errorf("failed to read response: %w", err)
	}
	return resp.StatusCode, retryDelay(resp.Header.Get("Retry-After")), body, nil
}

// retryDelay reads a Retry-After value in seconds, within sensible bounds
func retryDelay(header string) time.Duration {
	seconds, err := strconv.Atoi(strings.TrimSpace(header))
	if err != nil || seconds < 1 {
		return minRetryDelay
	}
	if delay := time.Duration(seconds) * time.Second; delay < maxRetryDelay {
		return delay
	}
	return maxRetryDelay
}

// deployFirmware runs the deployment and returns the filename Notehub stored the firmware under
func deployFirmware(ctx context.Context, client *NotehubClient, config *DeploymentConfig) (string, error) {
	firmwareFile := filepath.Join(firmwareDir, config.FirmwareFile)
	if _, err := os.Stat(firmwareFile); err != nil {
		return "", fmt.Errorf("firmware file not found: %s", firmwareFile)
	}

	if config.Token != "" {
		client.SetToken(config.Token)
	} else if err := client.Authenticate(ctx, config.ClientID, config.ClientSecret); err != nil {
		return "", fmt.Errorf("authentication failed: %w", err)
	}

	devices, err := client.MatchingDevices(ctx, config)
	if err != nil {
		return "", err
	}
	if len(devices.Devices) == 0 {
		return "", errors.New("no devices in the project match the filters")
	}
	logTargets(devices)

	uploadResp, err := client.UploadFirmware(ctx, config.ProjectUID, firmwareFile)
	if err != nil {
		return "", err
	}

	if err := client.TriggerDFU(ctx, config, uploadResp.Filename); err != nil {
		return "", fmt.Errorf("DFU trigger failed: %w", err)
	}

	logDeploymentSummary(config, uploadResp.Filename)
	return uploadResp.Filename, nil
}

func logTargets(devices *DevicesResponse) {
	count := strconv.Itoa(len(devices.Devices))
	if devices.HasMore {
		count += "+"
	}
	log.Printf("Devices matching the filters: %s", count)
	for i, d := range devices.Devices {
		if i == 10 {
			log.Printf("  ...")
			break
		}
		log.Printf("  - %s", d.UID)
	}
}

// logDeploymentSummary prints a comprehensive deployment summary
func logDeploymentSummary(config *DeploymentConfig, filename string) {
	log.Printf("=== Deployment Summary ===")
	log.Printf("Project UID: %s", config.ProjectUID)
	log.Printf("Firmware File: %s", config.FirmwareFile)
	log.Printf("Uploaded Filename: %s", filename)

	filters := []struct{ name, value string }{
		{"Target Device UID", config.DeviceUID},
		{"Target Tag", config.Tag},
		{"Target Serial", config.SerialNumber},
		{"Fleet UID", config.FleetUID},
		{"Product UID", config.ProductUID},
		{"Notecard Firmware", config.NotecardFirmware},
		{"Location", config.Location},
		{"SKU", config.SKU},
	}
	for _, f := range filters {
		if f.value != "" {
			log.Printf("%s: %s", f.name, f.value)
		}
	}
	if config.AllDevices && len(config.DFUQuery()) == 0 {
		log.Printf("Target: all devices in the project")
	}

	log.Printf("Deployment Status: SUCCESS")
}
