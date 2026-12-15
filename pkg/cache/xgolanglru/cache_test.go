package xgolanglru

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newTestConfig() *Config {
	return &Config{
		Expire:        time.Minute,
		DisableMetric: true,
		Size:          100,
		Name:          "test",
	}
}

func TestZeroValueCached(t *testing.T) {
	c := New[int, int](newTestConfig())
	calls := 0
	fn := func() (int, error) {
		calls++
		return 0, nil
	}

	v1, err := c.GetAndSetCacheData("key", 1, fn)
	require.NoError(t, err)
	assert.Equal(t, 0, v1)
	assert.Equal(t, 1, calls)

	v2, err := c.GetAndSetCacheData("key", 1, fn)
	require.NoError(t, err)
	assert.Equal(t, 0, v2)
	assert.Equal(t, 1, calls)
}

func TestStdConfigDefaultExpire(t *testing.T) {
	c := StdConfig("default")
	assert.Equal(t, 2*time.Minute, c.Expire)
	assert.Equal(t, "default", c.Name)
}
