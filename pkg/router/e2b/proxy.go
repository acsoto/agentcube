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
	"errors"
	"net"
	"net/http"
	"net/http/httputil"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	"k8s.io/klog/v2"

	"github.com/volcano-sh/agentcube/pkg/store"
)

const (
	envdPort               = 49983
	sandboxProxyIDHeader   = "X-Sandbox-Id"
	sandboxProxyPortHeader = "X-Sandbox-Port"
)

// ParseDataPlaneHost parses an E2B data-plane Host header of the form
// "<port>-<sandboxID>.<domain>[:<routerPort>]" and returns (port, sandboxID, true).
func ParseDataPlaneHost(host string) (int, string, bool) {
	h := strings.TrimSpace(host)
	if h == "" {
		return 0, "", false
	}
	if stripped, _, err := net.SplitHostPort(h); err == nil {
		h = stripped
	}
	dotIdx := strings.IndexByte(h, '.')
	if dotIdx <= 0 {
		return 0, "", false
	}
	label := h[:dotIdx]
	dashIdx := strings.IndexByte(label, '-')
	if dashIdx <= 0 || dashIdx >= len(label)-1 {
		return 0, "", false
	}
	port, err := strconv.Atoi(label[:dashIdx])
	if err != nil || port <= 0 || port > 65535 {
		return 0, "", false
	}
	sandboxID := label[dashIdx+1:]
	return port, sandboxID, true
}

// DataPlaneMiddleware intercepts E2B data-plane requests whose Host matches
// "<port>-<sandboxID>.*" and streams them to either sandbox-proxy (VM pool track,
// injecting X-Sandbox-Id and X-Sandbox-Port) or directly to the sandbox Pod IP.
func (h *Handler) DataPlaneMiddleware(transport http.RoundTripper) gin.HandlerFunc {
	return func(c *gin.Context) {
		port, sandboxID, ok := ParseDataPlaneHost(c.Request.Host)
		if !ok {
			c.Next()
			return
		}
		h.serveDataPlane(c, port, sandboxID, transport)
		c.Abort()
	}
}

func (h *Handler) serveDataPlane(c *gin.Context, port int, sandboxID string, transport http.RoundTripper) {
	// Block external access to internal envd lifecycle endpoints.
	if port == envdPort && (c.Request.URL.Path == "/init" || c.Request.URL.Path == "/freeze") {
		respondError(c, http.StatusForbidden, "forbidden path on envd port")
		return
	}

	ctx := c.Request.Context()
	sb, err := h.storeClient.GetSandboxBySessionID(ctx, sandboxID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			respondError(c, http.StatusNotFound, "sandbox not found")
			return
		}
		klog.Errorf("E2B data-plane lookup %s failed: %v", sandboxID, err)
		respondError(c, http.StatusInternalServerError, "internal server error")
		return
	}

	now := h.now()
	if !isVisibleE2BSandbox(sb, now) || len(sb.EntryPoints) == 0 {
		respondError(c, http.StatusNotFound, "sandbox not found")
		return
	}

	if err := h.storeClient.UpdateSessionLastActivity(ctx, sandboxID, now); err != nil {
		klog.V(2).Infof("E2B data-plane activity refresh for %s failed: %v", sandboxID, err)
	}

	var targetHost string
	isVMPool := sb.IsVMPool()
	if isVMPool {
		targetHost = sb.EntryPoints[0].Endpoint
	} else {
		podIP := sb.EntryPoints[0].Endpoint
		if host, _, err := net.SplitHostPort(podIP); err == nil {
			podIP = host
		}
		targetHost = net.JoinHostPort(podIP, strconv.Itoa(port))
	}

	proxy := &httputil.ReverseProxy{
		Transport:     transport,
		FlushInterval: -1,
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Scheme = "http"
			pr.Out.URL.Host = targetHost
			pr.Out.Host = targetHost
			if isVMPool {
				pr.Out.Header.Set(sandboxProxyIDHeader, sandboxID)
				pr.Out.Header.Set(sandboxProxyPortHeader, strconv.Itoa(port))
			}
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, proxyErr error) {
			klog.Errorf("E2B data-plane proxy to %s (%s:%d) failed: %v", targetHost, sandboxID, port, proxyErr)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte(`{"code":502,"message":"bad gateway"}`))
		},
	}
	proxy.ServeHTTP(c.Writer, c.Request)
}
