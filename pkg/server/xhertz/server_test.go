// Copyright 2026 Douyu
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package xhertz

import (
	"context"
	"testing"
	"time"

	hzapp "github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server/registry"
	"github.com/cloudwego/hertz/pkg/protocol/consts"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func Test_Server(t *testing.T) {
	c := DefaultConfig()
	c.Port = 0
	s := c.MustBuild()
	s.GET("/health", func(ctx context.Context, rc *hzapp.RequestContext) {
		rc.SetStatusCode(consts.StatusOK)
	})

	assert.True(t, s.Healthz())
	assert.NotNil(t, s.Info())

	errCh := make(chan error, 1)
	go func() { errCh <- s.Serve() }()

	time.Sleep(time.Second)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	assert.NoError(t, s.GracefulStop(ctx))

	select {
	case err := <-errCh:
		assert.NoError(t, err)
	case <-time.After(3 * time.Second):
		t.Fatal("Serve() did not return after GracefulStop")
	}
}

func Test_Server_OptionsApplied(t *testing.T) {
	c := DefaultConfig()
	c.Port = 0
	c.ReadTimeout = time.Second
	c.WriteTimeout = 2 * time.Second
	c.IdleTimeout = 30 * time.Second
	c.ShutdownTimeout = 10 * time.Second

	s := c.MustBuild()
	opts := s.Hertz.GetOptions()
	assert.Equal(t, time.Second, opts.ReadTimeout)
	assert.Equal(t, 2*time.Second, opts.WriteTimeout)
	assert.Equal(t, 30*time.Second, opts.IdleTimeout)
	assert.Equal(t, 10*time.Second, opts.ExitWaitTimeout)
	assert.Equal(t, "http", s.Info().Scheme)
}

func Test_Server_GracefulStopBeforeServe(t *testing.T) {
	c := DefaultConfig()
	c.Port = 0
	s := c.MustBuild()

	assert.NoError(t, s.GracefulStop(context.Background()))
	// 已停止的 server 再次 Serve 应立即返回，不再阻塞
	assert.NoError(t, s.Serve())
	assert.NoError(t, s.Stop())
}

func Test_Server_StopBeforeServe(t *testing.T) {
	c := DefaultConfig()
	c.Port = 0
	s := c.MustBuild()

	assert.NoError(t, s.Stop())
	assert.NoError(t, s.GracefulStop(context.Background()))
	assert.NoError(t, s.Serve())
}

type failingDeregisterRegistry struct{}

func (failingDeregisterRegistry) Register(*registry.Info) error   { return nil }
func (failingDeregisterRegistry) Deregister(*registry.Info) error { return assert.AnError }

func TestGracefulStopClosesListenerWhenDeregisterFails(t *testing.T) {
	c := DefaultConfig().WithHost("127.0.0.1").WithPort(0)
	s := c.MustBuild()
	t.Cleanup(func() { _ = s.listener.Close() })
	s.Hertz.GetOptions().Registry = failingDeregisterRegistry{}

	errCh := make(chan error, 1)
	go func() { errCh <- s.Serve() }()
	require.Eventually(t, s.IsRunning, 3*time.Second, 5*time.Millisecond)

	require.ErrorIs(t, s.GracefulStop(t.Context()), assert.AnError)
	select {
	case err := <-errCh:
		require.NoError(t, err)
	case <-time.After(3 * time.Second):
		t.Fatal("Serve did not return after GracefulStop failed")
	}
}
