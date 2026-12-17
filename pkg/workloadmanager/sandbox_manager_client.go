/*
Copyright The Volcano Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package workloadmanager

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	defaultSandboxManagerNodePort       = 30090
	defaultSandboxManagerCreateTimeout  = 2 * time.Minute
	defaultSandboxManagerDeleteTimeout  = 15 * time.Second
)

// SandboxManagerCreateRequest matches POST /v1/sandboxes on sandbox-manager.
type SandboxManagerCreateRequest struct {
	SandboxID string  `json:"sandboxId"`
	Image     string  `json:"image,omitempty"`
	CPUs      float64 `json:"cpus,omitempty"`
	Memory    string  `json:"memory,omitempty"`
}

// SandboxManagerCreateResponse matches the 200 OK body of POST /v1/sandboxes.
type SandboxManagerCreateResponse struct {
	SandboxID  string `json:"sandboxId"`
	Status     string `json:"status"`
	Entrypoint string `json:"entrypoint"`
}

// SandboxManagerError represents a non-2xx HTTP response from sandbox-manager.
type SandboxManagerError struct {
	StatusCode int
	Message    string
}

func (e *SandboxManagerError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("sandbox-manager returned HTTP %d: %s", e.StatusCode, e.Message)
	}
	return fmt.Sprintf("sandbox-manager returned HTTP %d", e.StatusCode)
}

// IsRetryableCandidateError reports whether the node rejected placement before
// creating a VM (503 quota not ready or 409 capacity/TAP exhausted on first try).
func (e *SandboxManagerError) IsRetryableCandidateError() bool {
	return e.StatusCode == http.StatusServiceUnavailable || e.StatusCode == http.StatusConflict
}

// IsBadRequest reports whether the request payload itself was invalid (400).
func (e *SandboxManagerError) IsBadRequest() bool {
	return e.StatusCode == http.StatusBadRequest
}

// SandboxManagerClient invokes node-local sandbox-manager HTTP APIs.
type SandboxManagerClient interface {
	CreateSandbox(ctx context.Context, nodeIP string, req *SandboxManagerCreateRequest) (*SandboxManagerCreateResponse, error)
	DeleteSandbox(ctx context.Context, nodeIP string, sandboxID string) error
}

type httpSandboxManagerClient struct {
	nodePort     int
	createClient *http.Client
	deleteClient *http.Client
}

func newHTTPSandboxManagerClient(nodePort int) SandboxManagerClient {
	if nodePort <= 0 {
		nodePort = defaultSandboxManagerNodePort
	}
	return &httpSandboxManagerClient{
		nodePort: nodePort,
		createClient: &http.Client{
			Timeout: defaultSandboxManagerCreateTimeout,
		},
		deleteClient: &http.Client{
			Timeout: defaultSandboxManagerDeleteTimeout,
		},
	}
}

func (c *httpSandboxManagerClient) baseURL(nodeIP string) string {
	return "http://" + net.JoinHostPort(nodeIP, strconv.Itoa(c.nodePort))
}

func (c *httpSandboxManagerClient) CreateSandbox(ctx context.Context, nodeIP string, req *SandboxManagerCreateRequest) (*SandboxManagerCreateResponse, error) {
	bodyBytes, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("marshal sandbox-manager create request: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL(nodeIP)+"/v1/sandboxes", bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, fmt.Errorf("build sandbox-manager create request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")

	resp, err := c.createClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("call sandbox-manager create on %s: %w", nodeIP, err)
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("read sandbox-manager create response: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		return nil, &SandboxManagerError{
			StatusCode: resp.StatusCode,
			Message:    parseSandboxManagerErrorMessage(respBody),
		}
	}

	var out SandboxManagerCreateResponse
	if err := json.Unmarshal(respBody, &out); err != nil {
		return nil, fmt.Errorf("unmarshal sandbox-manager create response: %w", err)
	}
	if out.Status != sandboxStatusReady {
		return nil, fmt.Errorf("sandbox-manager returned unexpected status %q for %s", out.Status, req.SandboxID)
	}
	if req.SandboxID != "" && out.SandboxID != req.SandboxID {
		return nil, fmt.Errorf("sandbox-manager returned mismatched sandboxId %q (want %q)", out.SandboxID, req.SandboxID)
	}
	if out.Entrypoint == "" {
		return nil, fmt.Errorf("sandbox-manager returned empty entrypoint for %s", req.SandboxID)
	}
	return &out, nil
}

func (c *httpSandboxManagerClient) DeleteSandbox(ctx context.Context, nodeIP string, sandboxID string) error {
	endpoint := c.baseURL(nodeIP) + "/v1/sandboxes/" + url.PathEscape(sandboxID)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodDelete, endpoint, nil)
	if err != nil {
		return fmt.Errorf("build sandbox-manager delete request: %w", err)
	}

	resp, err := c.deleteClient.Do(httpReq)
	if err != nil {
		return fmt.Errorf("call sandbox-manager delete on %s: %w", nodeIP, err)
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return fmt.Errorf("read sandbox-manager delete response: %w", err)
	}

	// Both 200 OK and 404 Not Found are treated as idempotent delete success.
	if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusNotFound {
		return nil
	}
	return &SandboxManagerError{
		StatusCode: resp.StatusCode,
		Message:    parseSandboxManagerErrorMessage(respBody),
	}
}

func parseSandboxManagerErrorMessage(body []byte) string {
	var errPayload struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(body, &errPayload); err == nil && errPayload.Error != "" {
		return errPayload.Error
	}
	return strings.TrimSpace(string(body))
}
