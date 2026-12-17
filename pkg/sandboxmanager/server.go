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

package sandboxmanager

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"k8s.io/klog/v2"
)

const (
	// DefaultAPIBindAddress is the default listen address for the sandbox-manager HTTP API.
	DefaultAPIBindAddress = ":8090"
)

// APIServer exposes node-local sandbox lifecycle HTTP endpoints and implements manager.Runnable.
type APIServer struct {
	bindAddr string
	launcher SandboxLauncher
}

// NewAPIServer creates a new sandbox-manager HTTP API server.
func NewAPIServer(bindAddr string, launcher SandboxLauncher) *APIServer {
	if bindAddr == "" {
		bindAddr = DefaultAPIBindAddress
	}
	return &APIServer{
		bindAddr: bindAddr,
		launcher: launcher,
	}
}

// Handler returns the HTTP handler for sandbox-manager endpoints.
func (s *APIServer) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", s.handleHealthz)
	mux.HandleFunc("POST /v1/sandboxes", s.handleCreateSandbox)
	mux.HandleFunc("DELETE /v1/sandboxes/{sandboxId}", s.handleDeleteSandbox)
	return mux
}

// Start runs the HTTP server until ctx is canceled.
func (s *APIServer) Start(ctx context.Context) error {
	srv := &http.Server{
		Addr:              s.bindAddr,
		Handler:           s.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		klog.Infof("Starting sandbox-manager API server on %s", s.bindAddr)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return srv.Shutdown(shutdownCtx)
	case err := <-errCh:
		return err
	}
}

func (s *APIServer) handleHealthz(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *APIServer) handleCreateSandbox(w http.ResponseWriter, r *http.Request) {
	var req CreateSandboxRequest
	if r.Body != nil {
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			writeJSON(w, http.StatusBadRequest, map[string]string{
				"error": "invalid request body: " + err.Error(),
			})
			return
		}
	}

	resp, err := s.launcher.CreateSandbox(r.Context(), req)
	if err != nil {
		statusCode := http.StatusInternalServerError
		switch {
		case errors.Is(err, ErrInvalidRequest):
			statusCode = http.StatusBadRequest
		case errors.Is(err, ErrNoFreeTAPSlot), errors.Is(err, ErrInsufficientResources), errors.Is(err, ErrDuplicateSandboxID):
			statusCode = http.StatusConflict
		case errors.Is(err, ErrNodeNotReady):
			statusCode = http.StatusServiceUnavailable
		}
		klog.Errorf("CreateSandbox failed: %v", err)
		writeJSON(w, statusCode, map[string]string{"error": err.Error()})
		return
	}

	writeJSON(w, http.StatusOK, resp)
}

func (s *APIServer) handleDeleteSandbox(w http.ResponseWriter, r *http.Request) {
	sandboxID := r.PathValue("sandboxId")
	if sandboxID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "sandboxId is required"})
		return
	}

	resp, err := s.launcher.DeleteSandbox(r.Context(), sandboxID)
	if err != nil {
		statusCode := http.StatusInternalServerError
		switch {
		case errors.Is(err, ErrInvalidRequest):
			statusCode = http.StatusBadRequest
		case errors.Is(err, ErrSandboxNotFound):
			statusCode = http.StatusNotFound
		}
		klog.Errorf("DeleteSandbox(%s) failed: %v", sandboxID, err)
		writeJSON(w, statusCode, map[string]string{"error": err.Error()})
		return
	}

	writeJSON(w, http.StatusOK, resp)
}

func writeJSON(w http.ResponseWriter, statusCode int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(statusCode)
	_ = json.NewEncoder(w).Encode(payload)
}
