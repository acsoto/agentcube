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

package e2b

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/volcano-sh/agentcube/pkg/common/types"
)

// WMError represents a non-2xx HTTP response from WorkloadManager.
type WMError struct {
	StatusCode int
	Message    string
}

func (e *WMError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("workload-manager returned HTTP %d: %s", e.StatusCode, e.Message)
	}
	return fmt.Sprintf("workload-manager returned HTTP %d", e.StatusCode)
}

// WorkloadManagerClient forwards E2B write operations to WorkloadManager.
type WorkloadManagerClient interface {
	CreateSandbox(ctx context.Context, req *types.CreateE2BSandboxRequest) (*types.CreateE2BSandboxResponse, error)
	UpdateSandboxTTL(ctx context.Context, sessionID string, req *types.UpdateSandboxTTLRequest) (*types.UpdateSandboxTTLResponse, error)
	DeleteSandbox(ctx context.Context, sessionID string) error
}

// HTTPWorkloadManagerClient calls WorkloadManager's /v1/e2b/sandboxes HTTP API.
type HTTPWorkloadManagerClient struct {
	baseURL     string
	httpClient  *http.Client
	authTokenFn func() string
}

// NewHTTPWorkloadManagerClient creates a client targeting WorkloadManager.
func NewHTTPWorkloadManagerClient(baseURL string, httpClient *http.Client, authTokenFn func() string) *HTTPWorkloadManagerClient {
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	return &HTTPWorkloadManagerClient{
		baseURL:     strings.TrimRight(baseURL, "/"),
		httpClient:  httpClient,
		authTokenFn: authTokenFn,
	}
}

func (c *HTTPWorkloadManagerClient) CreateSandbox(ctx context.Context, req *types.CreateE2BSandboxRequest) (*types.CreateE2BSandboxResponse, error) {
	var out types.CreateE2BSandboxResponse
	if err := c.doJSON(ctx, http.MethodPost, "/v1/e2b/sandboxes", req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *HTTPWorkloadManagerClient) UpdateSandboxTTL(ctx context.Context, sessionID string, req *types.UpdateSandboxTTLRequest) (*types.UpdateSandboxTTLResponse, error) {
	var out types.UpdateSandboxTTLResponse
	path := "/v1/e2b/sandboxes/" + url.PathEscape(sessionID) + "/ttl"
	if err := c.doJSON(ctx, http.MethodPatch, path, req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *HTTPWorkloadManagerClient) DeleteSandbox(ctx context.Context, sessionID string) error {
	path := "/v1/e2b/sandboxes/" + url.PathEscape(sessionID)
	return c.doJSON(ctx, http.MethodDelete, path, nil, nil)
}

func (c *HTTPWorkloadManagerClient) doJSON(ctx context.Context, method, path string, reqBody any, respOut any) error {
	var bodyReader io.Reader
	if reqBody != nil {
		b, err := json.Marshal(reqBody)
		if err != nil {
			return fmt.Errorf("marshal request body: %w", err)
		}
		bodyReader = bytes.NewReader(b)
	}

	httpReq, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, bodyReader)
	if err != nil {
		return fmt.Errorf("create http request: %w", err)
	}
	if reqBody != nil {
		httpReq.Header.Set("Content-Type", "application/json")
	}
	if c.authTokenFn != nil {
		if token := c.authTokenFn(); token != "" {
			httpReq.Header.Set("Authorization", "Bearer "+token)
		}
	}

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return fmt.Errorf("call workload-manager %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return fmt.Errorf("read workload-manager response: %w", err)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return &WMError{
			StatusCode: resp.StatusCode,
			Message:    parseWMErrorMessage(respBytes),
		}
	}

	if respOut != nil && len(respBytes) > 0 {
		if err := json.Unmarshal(respBytes, respOut); err != nil {
			return fmt.Errorf("unmarshal workload-manager response: %w", err)
		}
	}
	return nil
}

func parseWMErrorMessage(body []byte) string {
	var payload struct {
		Error   string `json:"error"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(body, &payload); err == nil {
		if payload.Error != "" {
			return payload.Error
		}
		if payload.Message != "" {
			return payload.Message
		}
	}
	return strings.TrimSpace(string(body))
}
