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
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/volcano-sh/agentcube/pkg/common/types"
)

func TestParseDataPlaneHost(t *testing.T) {
	port, id, ok := ParseDataPlaneHost("49983-sb-123-abc.e2b.local:8080")
	assert.True(t, ok)
	assert.Equal(t, 49983, port)
	assert.Equal(t, "sb-123-abc", id)

	_, _, ok = ParseDataPlaneHost("api.e2b.local")
	assert.False(t, ok)

	_, _, ok = ParseDataPlaneHost("localhost:8080")
	assert.False(t, ok)
}

func TestDataPlaneMiddleware_VMPoolProxyAndInitBlocked(t *testing.T) {
	var gotID, gotPort, gotPath string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotID = r.Header.Get(sandboxProxyIDHeader)
		gotPort = r.Header.Get(sandboxProxyPortHeader)
		gotPath = r.URL.Path
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("hello-vm"))
	}))
	defer upstream.Close()
	u, err := url.Parse(upstream.URL)
	require.NoError(t, err)

	now := time.Now().UTC()
	sb := makeE2BSandbox("sess-vm-1", types.SandboxStatusRunning, now.Add(-1*time.Minute), now.Add(5*time.Minute))
	sb.Backend = types.SandboxBackendVMPool
	sb.EntryPoints = []types.SandboxEntryPoint{{Protocol: "HTTP", Endpoint: u.Host}}

	engine := gin.New()
	h := NewHandler(&fakeStore{byID: map[string]*types.SandboxInfo{"sess-vm-1": sb}})
	h.nowFunc = func() time.Time { return now }
	engine.Use(h.DataPlaneMiddleware(upstream.Client().Transport))
	h.RegisterRoutes(engine)

	routerSrv := httptest.NewServer(engine)
	defer routerSrv.Close()

	// 1. Allowed data-plane request forwards with X-Sandbox-Id and X-Sandbox-Port
	req, err := http.NewRequest(http.MethodGet, routerSrv.URL+"/files?path=/tmp/a", nil)
	require.NoError(t, err)
	req.Host = "49983-sess-vm-1.e2b.local"
	resp, err := routerSrv.Client().Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, "sess-vm-1", gotID)
	assert.Equal(t, "49983", gotPort)
	assert.Equal(t, "/files", gotPath)

	// 2. /init on 49983 is blocked with 403
	initReq, err := http.NewRequest(http.MethodPost, routerSrv.URL+"/init", nil)
	require.NoError(t, err)
	initReq.Host = "49983-sess-vm-1.e2b.local"
	initResp, err := routerSrv.Client().Do(initReq)
	require.NoError(t, err)
	defer initResp.Body.Close()
	assert.Equal(t, http.StatusForbidden, initResp.StatusCode)
}
