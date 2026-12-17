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

package store

import (
	"context"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	redisv9 "github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valkey-io/valkey-go"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/volcano-sh/agentcube/pkg/common/types"
)

func TestStoreLifecycleAtomicOperations(t *testing.T) {
	backends := []struct {
		name  string
		setup func(t *testing.T, mr *miniredis.Miniredis) Store
	}{
		{
			name: "redis",
			setup: func(t *testing.T, mr *miniredis.Miniredis) Store {
				t.Helper()
				cli := redisv9.NewClient(&redisv9.Options{Addr: mr.Addr()})
				t.Cleanup(func() { _ = cli.Close() })
				return &redisStore{
					cli:                cli,
					sessionPrefix:      "session:",
					expiryIndexKey:     "session:expiry",
					idleExpiryIndexKey: "session:idle_expiry",
				}
			},
		},
		{
			name: "valkey",
			setup: func(t *testing.T, mr *miniredis.Miniredis) Store {
				t.Helper()
				cli, err := valkey.NewClient(valkey.ClientOption{
					InitAddress:       []string{mr.Addr()},
					DisableCache:      true,
					ForceSingleClient: true,
				})
				require.NoError(t, err)
				t.Cleanup(func() { cli.Close() })
				return &valkeyStore{
					cli:                cli,
					sessionPrefix:      "session:",
					expiryIndexKey:     "session:expiry",
					idleExpiryIndexKey: "session:idle_expiry",
				}
			},
		},
	}

	for _, backend := range backends {
		t.Run(backend.name, func(t *testing.T) {
			mr := miniredis.RunT(t)
			st := backend.setup(t, mr)
			ctx := context.Background()
			now := time.Now().UTC().Truncate(time.Second)

			t.Run("StoreSandbox rejects duplicate without overwriting indices", func(t *testing.T) {
				sb1 := &types.SandboxInfo{
					SessionID:        "dup-sess",
					SandboxID:        "dup-sess",
					OwnerID:          types.E2BDefaultOwnerID,
					SandboxNamespace: "default",
					CreatedAt:        now,
					ExpiresAt:        now.Add(2 * time.Minute),
					Status:           types.SandboxStatusCreating,
					Backend:          types.SandboxBackendVMPool,
					NodeName:         "node-a",
					NodeIP:           "10.0.0.1",
					SandboxNodeUID:   "uid-a",
				}
				require.NoError(t, st.StoreSandbox(ctx, sb1))

				sb2 := *sb1
				sb2.ExpiresAt = now.Add(10 * time.Minute)
				sb2.NodeName = "node-b"
				err := st.StoreSandbox(ctx, &sb2)
				require.ErrorIs(t, err, ErrAlreadyExists)

				got, err := st.GetSandboxBySessionID(ctx, "dup-sess")
				require.NoError(t, err)
				assert.Equal(t, "node-a", got.NodeName)
				assert.Equal(t, sb1.ExpiresAt.Unix(), got.ExpiresAt.Unix())
			})

			t.Run("creating and deleting are hidden from ListActive and reject renewals", func(t *testing.T) {
				sb := &types.SandboxInfo{
					SessionID:        "vis-sess",
					SandboxID:        "vis-sess",
					OwnerID:          types.E2BDefaultOwnerID,
					SandboxNamespace: "default",
					CreatedAt:        now,
					ExpiresAt:        now.Add(5 * time.Minute),
					MaxExpiresAt:     now.Add(1 * time.Hour),
					IdleTimeout:      metav1.Duration{Duration: 2 * time.Minute},
					Status:           types.SandboxStatusCreating,
					Backend:          types.SandboxBackendVMPool,
					NodeName:         "node-1",
					NodeIP:           "10.0.0.1",
					SandboxNodeUID:   "uid-1",
				}
				require.NoError(t, st.StoreSandbox(ctx, sb))

				active, err := st.ListActiveSandboxes(ctx, types.E2BDefaultOwnerID, "default")
				require.NoError(t, err)
				for _, item := range active {
					assert.NotEqual(t, "vis-sess", item.SessionID)
				}

				_, err = st.UpdateSandboxExpiry(ctx, "vis-sess", now.Add(10*time.Minute), false)
				assert.ErrorIs(t, err, ErrConflict)

				err = st.UpdateSessionLastActivity(ctx, "vis-sess", now)
				assert.ErrorIs(t, err, ErrConflict)
			})

			t.Run("RebindCreatingSandbox and ActivateSandbox lifecycle", func(t *testing.T) {
				sb := &types.SandboxInfo{
					SessionID:        "life-sess",
					SandboxID:        "life-sess",
					OwnerID:          types.E2BDefaultOwnerID,
					SandboxNamespace: "default",
					CreatedAt:        now,
					ExpiresAt:        now.Add(2 * time.Minute),
					MaxExpiresAt:     now.Add(1 * time.Hour),
					IdleTimeout:      metav1.Duration{Duration: 3 * time.Minute},
					Status:           types.SandboxStatusCreating,
					Backend:          types.SandboxBackendVMPool,
					NodeName:         "node-1",
					NodeIP:           "10.0.0.1",
					SandboxNodeUID:   "uid-1",
				}
				require.NoError(t, st.StoreSandbox(ctx, sb))

				// Wrong expected node fails with ErrConflict
				err := st.RebindCreatingSandbox(ctx, "life-sess", "wrong-node", "uid-1", "node-2", "10.0.0.2", "uid-2")
				assert.ErrorIs(t, err, ErrConflict)

				// Valid rebind succeeds
				require.NoError(t, st.RebindCreatingSandbox(ctx, "life-sess", "node-1", "uid-1", "node-2", "10.0.0.2", "uid-2"))

				// Activate with old node fails
				running := *sb
				running.NodeName = "node-2"
				running.NodeIP = "10.0.0.2"
				running.SandboxNodeUID = "uid-2"
				running.Status = types.SandboxStatusRunning
				running.ExpiresAt = now.Add(15 * time.Minute)
				running.EnvdAccessToken = "tok-123"
				running.EnvdVersion = "0.1.0"
				running.EntryPoints = []types.SandboxEntryPoint{{Protocol: "HTTP", Endpoint: "10.0.0.2:8080"}}

				err = st.ActivateSandbox(ctx, "life-sess", "node-1", "uid-1", &running, now)
				assert.ErrorIs(t, err, ErrConflict)

				// Activate past creation deadline fails
				err = st.ActivateSandbox(ctx, "life-sess", "node-2", "uid-2", &running, now.Add(3*time.Minute))
				assert.ErrorIs(t, err, ErrConflict)

				// Activate with matching node within deadline succeeds
				require.NoError(t, st.ActivateSandbox(ctx, "life-sess", "node-2", "uid-2", &running, now))

				// Now visible in ListActiveSandboxes and renewable
				active, err := st.ListActiveSandboxes(ctx, types.E2BDefaultOwnerID, "default")
				require.NoError(t, err)
				var found bool
				for _, item := range active {
					if item.SessionID == "life-sess" {
						found = true
						assert.Equal(t, types.SandboxStatusRunning, item.Status)
						assert.Equal(t, "tok-123", item.EnvdAccessToken)
					}
				}
				assert.True(t, found)

				// GC BeginSandboxDeletion with OnlyIfExpired=true must reject while active
				_, err = st.BeginSandboxDeletion(ctx, "life-sess", BeginDeleteOptions{
					Now:           now.Add(1 * time.Minute),
					RetryAt:       now.Add(2 * time.Minute),
					OnlyIfExpired: true,
				})
				assert.ErrorIs(t, err, ErrConflict)

				// GC BeginSandboxDeletion succeeds once idle deadline (now + 3m) passes
				delInfo, err := st.BeginSandboxDeletion(ctx, "life-sess", BeginDeleteOptions{
					Now:           now.Add(4 * time.Minute),
					RetryAt:       now.Add(5 * time.Minute),
					OnlyIfExpired: true,
				})
				require.NoError(t, err)
				assert.Equal(t, types.SandboxStatusDeleting, delInfo.Status)

				// Deleting session rejects further expiry/activity updates
				_, err = st.UpdateSandboxExpiry(ctx, "life-sess", now.Add(20*time.Minute), false)
				assert.ErrorIs(t, err, ErrConflict)
				err = st.UpdateSessionLastActivity(ctx, "life-sess", now.Add(4*time.Minute))
				assert.ErrorIs(t, err, ErrConflict)
			})
		})
	}
}
