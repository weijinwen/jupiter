package redis

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func writeSelfSignedCertPEM(t *testing.T, dir string) (certPath, keyPath string) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)

	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "localhost"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		IsCA:         true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	require.NoError(t, err)

	keyDER, err := x509.MarshalECPrivateKey(priv)
	require.NoError(t, err)

	certPath = filepath.Join(dir, "ca.pem")
	keyPath = filepath.Join(dir, "key.pem")
	require.NoError(t, os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600))
	require.NoError(t, os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o600))
	return certPath, keyPath
}

func TestConfig_SentinelAndTLSSanitizeAndValidation(t *testing.T) {
	c := DefaultConfig()
	c.MasterName = "mymaster"
	c.SentinelPassword = "sentinel-secret"
	s := c.sanitized()
	assert.Equal(t, "***", s.SentinelPassword)
	assert.Equal(t, "sentinel-secret", c.SentinelPassword)

	// 单侧 cert/key 报错
	bad := DefaultConfig()
	bad.TLSCertFile = "/tmp/only-cert.pem"
	tlsCfg, err := bad.buildTLSConfig()
	assert.Error(t, err)
	assert.Nil(t, tlsCfg)

	// 无效 CA PEM 报错
	dir := t.TempDir()
	invalidCA := filepath.Join(dir, "bad.pem")
	require.NoError(t, os.WriteFile(invalidCA, []byte("not-a-pem"), 0o600))
	badCA := DefaultConfig()
	badCA.TLSCACertFile = invalidCA
	tlsCfg, err = badCA.buildTLSConfig()
	assert.Error(t, err)
	assert.Nil(t, tlsCfg)

	// 有效自签名 CA 与 mTLS 证书
	certPath, keyPath := writeSelfSignedCertPEM(t, dir)
	valid := DefaultConfig()
	valid.TLSCACertFile = certPath
	valid.TLSCertFile = certPath
	valid.TLSKeyFile = keyPath
	tlsCfg, err = valid.buildTLSConfig()
	require.NoError(t, err)
	require.NotNil(t, tlsCfg)
	assert.Equal(t, uint16(tls.VersionTLS12), tlsCfg.MinVersion)
	assert.NotNil(t, tlsCfg.RootCAs)
	assert.Len(t, tlsCfg.Certificates, 1)
}

func TestBuild_WithOptionsHookApplied(t *testing.T) {
	addr := startMockRESPServer(t)
	var called atomic.Bool
	c := DefaultConfig()
	c.name = "with-options-test"
	c.Addr = []string{addr}
	c.WithOptions(func(o *redis.UniversalOptions) {
		called.Store(true)
		o.ClientName = "jupiter-test"
	})

	cli, err := c.Build()
	require.NoError(t, err)
	defer func() { _ = cli.Close() }()
	assert.True(t, called.Load())
}

func TestGetJSONAs_And_GetOrSetJSON(t *testing.T) {
	type item struct {
		ID int `json:"id"`
	}
	fake := &fakeUniversalClient{}
	client := &Client{UniversalClient: fake}

	// 未命中时调用 loader 并回填缓存
	loaderCalls := 0
	got, err := GetOrSetJSON(context.Background(), client, "item:1", time.Minute, func(ctx context.Context) (item, error) {
		loaderCalls++
		return item{ID: 42}, nil
	})
	require.NoError(t, err)
	assert.Equal(t, item{ID: 42}, got)
	assert.Equal(t, 1, loaderCalls)

	// 命中缓存不再调用 loader
	got, err = GetOrSetJSON(context.Background(), client, "item:1", time.Minute, func(ctx context.Context) (item, error) {
		loaderCalls++
		return item{ID: 99}, nil
	})
	require.NoError(t, err)
	assert.Equal(t, item{ID: 42}, got)
	assert.Equal(t, 1, loaderCalls)

	// loader 报错不写缓存
	boom := errors.New("loader failed")
	_, err = GetOrSetJSON(context.Background(), client, "item:2", time.Minute, func(ctx context.Context) (item, error) {
		return item{}, boom
	})
	assert.ErrorIs(t, err, boom)
	_, err = GetJSONAs[item](context.Background(), client, "item:2")
	assert.ErrorIs(t, err, redis.Nil)

	// 底层非 Nil 错误直接透传，不触发 loader
	connErr := errors.New("redis down")
	fake.getErr = connErr
	_, err = GetOrSetJSON(context.Background(), client, "item:3", time.Minute, func(ctx context.Context) (item, error) {
		loaderCalls++
		return item{ID: 1}, nil
	})
	assert.ErrorIs(t, err, connErr)
	assert.Equal(t, 1, loaderCalls)
}

func TestScanKeys_And_DelByPrefix(t *testing.T) {
	fake := &fakeUniversalClient{
		scanPages: [][]string{
			{"app:1", "app:2"},
			{"app:2", "app:3"},
		},
	}
	client := &Client{UniversalClient: fake}

	keys, err := client.ScanKeys(context.Background(), "app:*", 2)
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"app:1", "app:2", "app:3"}, keys)

	// 空前缀必须报错
	deleted, err := client.DelByPrefix(context.Background(), "", 2)
	assert.Error(t, err)
	assert.Equal(t, int64(0), deleted)

	deleted, err = client.DelByPrefix(context.Background(), "app:", 2)
	require.NoError(t, err)
	assert.Equal(t, int64(3), deleted)
	assert.ElementsMatch(t, []string{"app:1", "app:2", "app:3"}, fake.unlinked)
}

func TestLock_TTL_And_WithLockContextOnLost(t *testing.T) {
	fake := &fakeUniversalClient{evalResult: int64(1500)}
	client := &Client{UniversalClient: fake}

	lock := client.NewDistributedLock("ttl-key", &LockOptions{
		Expiration:       5 * time.Second,
		DisableAutoRenew: true,
	})
	ttl, err := lock.TTL(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 1500*time.Millisecond, ttl)

	fake.mu.Lock()
	fake.evalResult = int64(-2)
	fake.mu.Unlock()
	_, err = lock.TTL(context.Background())
	assert.ErrorIs(t, err, ErrLockNotHeld)

	// WithLockContext 在自动续约返回 ErrLockNotHeld 时取消 lockCtx 并触发 OnLockLost
	fakeLost := &fakeUniversalClient{evalResult: int64(0)}
	clientLost := &Client{UniversalClient: fakeLost}
	var lostCount atomic.Int32
	var canceled atomic.Bool
	err = clientLost.WithLockContext(context.Background(), "ctx-lost-key", func(lockCtx context.Context) error {
		select {
		case <-lockCtx.Done():
			canceled.Store(true)
			return nil
		case <-time.After(1 * time.Second):
			return errors.New("lockCtx was not canceled")
		}
	}, &LockOptions{
		Expiration: 210 * time.Millisecond,
		OnLockLost: func() { lostCount.Add(1) },
	})
	require.NoError(t, err)
	assert.True(t, canceled.Load())
	assert.Equal(t, int32(1), lostCount.Load())
}

func TestLock_NetworkPartitionExpiresAndTriggersOnLockLost(t *testing.T) {
	fake := &fakeUniversalClient{alwaysEvalErr: errors.New("i/o timeout")}
	client := &Client{UniversalClient: fake}

	var lostCount atomic.Int32
	var canceled atomic.Bool
	err := client.WithLockContext(context.Background(), "partition-key", func(lockCtx context.Context) error {
		select {
		case <-lockCtx.Done():
			canceled.Store(true)
			return nil
		case <-time.After(1 * time.Second):
			return errors.New("lockCtx was not canceled after lease expiration")
		}
	}, &LockOptions{
		Expiration: 150 * time.Millisecond,
		OnLockLost: func() { lostCount.Add(1) },
	})
	require.NoError(t, err)
	assert.True(t, canceled.Load())
	assert.Equal(t, int32(1), lostCount.Load())
}

func TestLock_EmptyConfigPreservesInfiniteRetryDefault(t *testing.T) {
	client := &Client{config: &Config{}}
	assert.Equal(t, -1, client.DefaultLockOptions().MaxRetries)
}
