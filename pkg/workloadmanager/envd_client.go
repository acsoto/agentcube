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
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	envdPort                   = 49983
	defaultEnvdVersion         = "0.2.4"
	defaultEnvdInitMaxAttempts = 5
	defaultEnvdInitBaseBackoff = 200 * time.Millisecond
	defaultEnvdInitHTTPTimeout = 10 * time.Second

	sandboxProxyIDHeader   = "X-Sandbox-Id"
	sandboxProxyPortHeader = "X-Sandbox-Port"
)

// EnvdClient initializes envd inside a newly created sandbox (either directly
// via Pod IP on the Pod track or via sandbox-proxy on the VM pool track).
type EnvdClient interface {
	Init(ctx context.Context, endpoint string, sandboxID string, accessToken string, envVars map[string]string, viaProxy bool) (string, error)
}

type envdInitRequest struct {
	AccessToken string            `json:"accessToken,omitempty"`
	EnvVars     map[string]string `json:"envVars,omitempty"`
}

type httpEnvdClient struct {
	httpClient  *http.Client
	maxAttempts int
	baseBackoff time.Duration
}

func newHTTPEnvdClient() EnvdClient {
	return &httpEnvdClient{
		httpClient: &http.Client{
			Timeout: defaultEnvdInitHTTPTimeout,
		},
		maxAttempts: defaultEnvdInitMaxAttempts,
		baseBackoff: defaultEnvdInitBaseBackoff,
	}
}

func (c *httpEnvdClient) Init(ctx context.Context, endpoint string, sandboxID string, accessToken string, envVars map[string]string, viaProxy bool) (string, error) {
	payload, err := json.Marshal(envdInitRequest{
		AccessToken: accessToken,
		EnvVars:     envVars,
	})
	if err != nil {
		return "", fmt.Errorf("marshal envd init request: %w", err)
	}

	targetURL := endpoint
	if !strings.HasPrefix(targetURL, "http://") && !strings.HasPrefix(targetURL, "https://") {
		if viaProxy {
			targetURL = "http://" + targetURL
		} else {
			targetURL = "http://" + net.JoinHostPort(targetURL, strconv.Itoa(envdPort))
		}
	}
	targetURL = strings.TrimRight(targetURL, "/") + "/init"

	maxAttempts := c.maxAttempts
	if maxAttempts <= 0 {
		maxAttempts = 1
	}

	var lastErr error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		version, retryable, err := c.doInitOnce(ctx, targetURL, sandboxID, payload, viaProxy)
		if err == nil {
			if version == "" {
				version = defaultEnvdVersion
			}
			return version, nil
		}
		lastErr = err
		if !retryable || attempt == maxAttempts || ctx.Err() != nil {
			break
		}
		delay := c.baseBackoff * time.Duration(attempt)
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return "", ctx.Err()
		case <-timer.C:
		}
	}
	return "", lastErr
}

func (c *httpEnvdClient) doInitOnce(ctx context.Context, targetURL, sandboxID string, payload []byte, viaProxy bool) (string, bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(payload))
	if err != nil {
		return "", false, fmt.Errorf("build envd init request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if viaProxy {
		req.Header.Set(sandboxProxyIDHeader, sandboxID)
		req.Header.Set(sandboxProxyPortHeader, strconv.Itoa(envdPort))
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		if isContextError(err) {
			return "", false, err
		}
		return "", true, fmt.Errorf("call envd /init: %w", err)
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode == http.StatusNoContent || resp.StatusCode == http.StatusOK {
		return strings.TrimSpace(resp.Header.Get("X-Envd-Version")), false, nil
	}

	retryable := resp.StatusCode == http.StatusNotFound ||
		resp.StatusCode == http.StatusBadGateway ||
		resp.StatusCode == http.StatusServiceUnavailable
	return "", retryable, fmt.Errorf("envd /init returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
}

func generateEnvdAccessToken() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generate envd access token: %w", err)
	}
	return hex.EncodeToString(buf), nil
}
