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

package conf

import (
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLoadEnvironments(t *testing.T) {
	t.Setenv("APP_TEST_FOO_BAR", "baz")
	c := New()
	c.LoadEnvironments("APP_")
	assert.Equal(t, "baz", c.GetString("app.test.foo.bar"))
	assert.Equal(t, "baz", c.GetString("app.test.foo.bar"))
}

func TestConfiguration_Sub(t *testing.T) {
	c := New()
	require.NoError(t, c.Load([]byte("[a]\nb = 1\n"), toml.Unmarshal))
	sub := c.Sub("a")
	require.NotNil(t, sub)
	assert.Equal(t, 1, sub.GetInt("b"))
	assert.Nil(t, sub.Get("missing"))
}

func TestConfiguration_Set(t *testing.T) {
	c := New()
	require.NoError(t, c.Set("a.b", 1))
	require.NoError(t, c.Set("a.c", 2))
	assert.Equal(t, 1, c.GetInt("a.b"))
	assert.Equal(t, 2, c.GetInt("a.c"))
}

func TestConfiguration_LoadReplacesDeletedKeys(t *testing.T) {
	c := New()
	require.NoError(t, c.Load([]byte("[a]\nb = 1\nc = 2\n"), toml.Unmarshal))
	assert.Equal(t, 2, c.GetInt("a.c"))

	require.NoError(t, c.Load([]byte("[a]\nb = 1\n"), toml.Unmarshal))
	assert.Equal(t, 1, c.GetInt("a.b"))
	assert.Nil(t, c.Get("a.c"))
}

func TestConfiguration_UnmarshalWithExpectKeepsDefaultOnError(t *testing.T) {
	type cfg struct {
		Port int
	}
	c := New()
	require.NoError(t, c.Load([]byte("[srv]\nport = \"bad\"\n"), toml.Unmarshal))

	orig := cfg{Port: 8080}
	res := c.UnmarshalWithExpect("srv", &orig)
	assert.Equal(t, 8080, orig.Port)
	assert.Equal(t, 8080, res.(*cfg).Port)
}

func TestConfiguration_EnsureLoaded(t *testing.T) {
	c := New()
	called := 0
	c.OnLoaded(func(*Configuration) { called++ })
	assert.False(t, c.IsLoaded())

	c.EnsureLoaded()
	assert.True(t, c.IsLoaded())
	assert.Equal(t, 1, called)

	c.EnsureLoaded()
	assert.Equal(t, 1, called)

	// loaded 之后再注册立即执行
	c.OnLoaded(func(*Configuration) { called++ })
	assert.Equal(t, 2, called)
}

type fakeDataSource struct {
	mu      sync.Mutex
	content []byte
	readErr error
	changed chan struct{}
}

func (f *fakeDataSource) ReadConfig() ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.readErr != nil {
		return nil, f.readErr
	}
	return append([]byte(nil), f.content...), nil
}

func (f *fakeDataSource) IsConfigChanged() <-chan struct{} { return f.changed }

func (f *fakeDataSource) Close() error { return nil }

func (f *fakeDataSource) set(content string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.content = []byte(content)
	f.readErr = err
}

func TestConfiguration_LoadFromDataSourceReload(t *testing.T) {
	ds := &fakeDataSource{content: []byte("[a]\nb = 1\nc = 2\n"), changed: make(chan struct{}, 1)}
	c := New()
	notified := make(chan *Configuration, 4)
	c.OnChange(func(cfg *Configuration) { notified <- cfg })

	require.NoError(t, c.LoadFromDataSource(ds, toml.Unmarshal))
	assert.Equal(t, 2, c.GetInt("a.c"))

	// 正常热更新：删除的键应被移除并触发 OnChange
	ds.set("[a]\nb = 3\n", nil)
	ds.changed <- struct{}{}
	select {
	case <-notified:
	case <-time.After(time.Second):
		t.Fatal("OnChange not called")
	}
	assert.Equal(t, 3, c.GetInt("a.b"))
	assert.Nil(t, c.Get("a.c"))

	// 解析失败不应触发 OnChange，也不应破坏原配置
	ds.set("[a\n", nil)
	ds.changed <- struct{}{}
	select {
	case <-notified:
		t.Fatal("OnChange should not be called on unmarshal error")
	case <-time.After(100 * time.Millisecond):
	}
	assert.Equal(t, 3, c.GetInt("a.b"))

	// 读取失败不应触发 OnChange
	ds.set("", errors.New("read failed"))
	ds.changed <- struct{}{}
	select {
	case <-notified:
		t.Fatal("OnChange should not be called on read error")
	case <-time.After(100 * time.Millisecond):
	}
}
