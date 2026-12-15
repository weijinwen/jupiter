// Copyright 2020 Douyu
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
	"fmt"
	"io"
	"io/ioutil"
	"log"
	"os"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/mitchellh/mapstructure"
	"github.com/pkg/errors"
	"github.com/spf13/cast"
	"github.com/weijinwen/jupiter/pkg/util/xcast"
	"github.com/weijinwen/jupiter/pkg/util/xmap"
)

// Configuration provides configuration for application.
type Configuration struct {
	mu       sync.RWMutex
	override map[string]any
	keyDelim string

	keyMap    *sync.Map
	onChanges []func(*Configuration)
	onLoadeds []func(*Configuration)

	watchers map[string][]func(*Configuration)
	// TODO: concurrency protect
	loaded bool
}

const (
	defaultKeyDelim = "."
)

// New constructs a new Configuration with provider.
func New() *Configuration {
	return &Configuration{
		override:  make(map[string]any),
		keyDelim:  defaultKeyDelim,
		keyMap:    &sync.Map{},
		onChanges: make([]func(*Configuration), 0),
		onLoadeds: make([]func(*Configuration), 0),
		watchers:  make(map[string][]func(*Configuration)),
		loaded:    false,
	}
}

// SetKeyDelim set keyDelim of a defaultConfiguration instance.
func (c *Configuration) SetKeyDelim(delim string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.keyDelim = delim
}

// Sub returns new Configuration instance representing a sub tree of this instance.
func (c *Configuration) Sub(key string) *Configuration {
	sub := New()
	sub.mu.Lock()
	defer sub.mu.Unlock()
	sub.keyDelim = c.keyDelim
	override := c.GetStringMap(key)
	if override == nil {
		override = make(map[string]any)
	}
	sub.override = override
	return sub
}

// WriteConfig ...
func (c *Configuration) WriteConfig() error {
	// return c.provider.Write(c.override)
	return nil
}

// OnChange 注册change回调函数
func (c *Configuration) OnChange(fn func(*Configuration)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.onChanges = append(c.onChanges, fn)
}

func (c *Configuration) OnLoaded(fn func(*Configuration)) {
	c.mu.Lock()
	if c.loaded {
		c.mu.Unlock()
		fn(c)
		return
	}
	c.onLoadeds = append(c.onLoadeds, fn)
	c.mu.Unlock()
}

// IsLoaded reports whether config has been loaded (or ensured).
func (c *Configuration) IsLoaded() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.loaded
}

// EnsureLoaded 在未加载配置的情况下触发 OnLoaded 回调，
// 使仅依赖默认值或命令行参数的组件也能完成初始化。
func (c *Configuration) EnsureLoaded() {
	c.mu.Lock()
	if c.loaded {
		c.mu.Unlock()
		return
	}
	c.loaded = true
	callbacks := append([]func(*Configuration){}, c.onLoadeds...)
	c.mu.Unlock()
	for _, hook := range callbacks {
		hook(c)
	}
}

// LoadEnvironments reads os environments with prefix such as APP_
// PREFIX_FIELD1_FIELD2 will be translated into prefix.field1.field2
func (c *Configuration) LoadEnvironments(prefix string) {
	for _, env := range os.Environ() {
		key, val, ok := strings.Cut(env, "=")
		if !ok || !strings.HasPrefix(key, prefix) {
			continue
		}
		key = strings.ToLower(strings.ReplaceAll(key, "_", "."))
		_ = c.Set(key, val)
	}
}

// LoadFromDataSource ...
func (c *Configuration) LoadFromDataSource(ds DataSource, unmarshaller Unmarshaller) error {
	content, err := ds.ReadConfig()
	if err != nil {
		return err
	}

	if err := c.Load(content, unmarshaller); err != nil {
		return err
	}
	changed := ds.IsConfigChanged()
	if changed != nil {
		go func() {
			for range changed {
				content, err := ds.ReadConfig()
				if err != nil {
					log.Printf("read config failed: %v", err)
					continue
				}
				if err := c.reflush(content, unmarshaller); err != nil {
					log.Printf("reload config failed: %v", err)
					continue
				}
				c.mu.RLock()
				changes := append([]func(*Configuration){}, c.onChanges...)
				c.mu.RUnlock()
				for _, change := range changes {
					change(c)
				}
			}
		}()
	}

	return nil
}

func (c *Configuration) reflush(content []byte, unmarshal Unmarshaller) error {
	configuration := make(map[string]any)
	if err := unmarshal(content, &configuration); err != nil {
		return err
	}
	return c.apply(configuration, true)
}

// Load ...
func (c *Configuration) Load(content []byte, unmarshal Unmarshaller) error {
	if err := c.reflush(content, unmarshal); err != nil {
		return err
	}

	log.Print("load config successfully")
	c.mu.Lock()
	c.loaded = true
	callbacks := append([]func(*Configuration){}, c.onLoadeds...)
	c.mu.Unlock()
	for _, loadHook := range callbacks {
		loadHook(c)
	}
	return nil
}

// Load loads configuration from provided data source.
func (c *Configuration) LoadFromReader(reader io.Reader, unmarshaller Unmarshaller) error {
	content, err := ioutil.ReadAll(reader)
	if err != nil {
		return err
	}
	return c.Load(content, unmarshaller)
}

func (c *Configuration) apply(conf map[string]any, replace bool) error {
	c.mu.Lock()
	oldFlat := c.traverse(c.keyDelim)
	if replace {
		c.override = conf
		c.keyMap.Clear()
	} else {
		xmap.MergeStringMap(c.override, conf)
	}
	newFlat := c.traverse(c.keyDelim)

	detectChanges := len(oldFlat) > 0 || c.loaded
	var changes = make(map[string]any)
	for k, v := range newFlat {
		c.keyMap.Store(k, v)
		if detectChanges {
			if old, ok := oldFlat[k]; !ok || !reflect.DeepEqual(old, v) {
				changes[k] = v
			}
		}
	}
	if detectChanges {
		for k := range oldFlat {
			if _, ok := newFlat[k]; !ok {
				changes[k] = nil
			}
		}
	}

	var handles []func(*Configuration)
	if len(changes) > 0 {
		for watchPrefix, fns := range c.watchers {
			for key := range changes {
				// 前缀匹配即可
				// todo 可能产生错误匹配
				if strings.HasPrefix(key, watchPrefix) {
					handles = append(handles, fns...)
					break
				}
			}
		}
	}
	c.mu.Unlock()

	if len(handles) > 0 {
		for _, handle := range handles {
			go handle(c)
		}
	}

	return nil
}

// Set ...
func (c *Configuration) Set(key string, val any) error {
	paths := strings.Split(key, c.keyDelim)
	patch := val
	for i := len(paths) - 1; i >= 0; i-- {
		patch = map[string]any{paths[i]: patch}
	}
	return c.apply(patch.(map[string]any), false)
}

// Get returns the value associated with the key
func (c *Configuration) Get(key string) any {
	return c.find(key)
}

// GetString returns the value associated with the key as a string with default defaultConfiguration.
func GetString(key string) string {
	return defaultConfiguration.GetString(key)
}

// GetString returns the value associated with the key as a string.
func (c *Configuration) GetString(key string) string {
	return cast.ToString(c.Get(key))
}

// GetBool returns the value associated with the key as a boolean with default defaultConfiguration.
func GetBool(key string) bool {
	return defaultConfiguration.GetBool(key)
}

// GetBool returns the value associated with the key as a boolean.
func (c *Configuration) GetBool(key string) bool {
	return cast.ToBool(c.Get(key))
}

// GetInt returns the value associated with the key as an integer with default defaultConfiguration.
func GetInt(key string) int {
	return defaultConfiguration.GetInt(key)
}

// GetInt returns the value associated with the key as an integer.
func (c *Configuration) GetInt(key string) int {
	return cast.ToInt(c.Get(key))
}

// GetInt64 returns the value associated with the key as an integer with default defaultConfiguration.
func GetInt64(key string) int64 {
	return defaultConfiguration.GetInt64(key)
}

// GetInt64 returns the value associated with the key as an integer.
func (c *Configuration) GetInt64(key string) int64 {
	return cast.ToInt64(c.Get(key))
}

// GetInt64Slice returns the value associated with the key as an integer slice with default defaultConfiguration.
func GetInt64Slice(key string) []int64 {
	return defaultConfiguration.GetInt64Slice(key)
}

// GetInt64Slice returns the value associated with the key as an integer slice.
func (c *Configuration) GetInt64Slice(key string) []int64 {
	return xcast.ToInt64Slice(c.Get(key))
}

// GetFloat64 returns the value associated with the key as a float64 with default defaultConfiguration.
func GetFloat64(key string) float64 {
	return defaultConfiguration.GetFloat64(key)
}

// GetFloat64 returns the value associated with the key as a float64.
func (c *Configuration) GetFloat64(key string) float64 {
	return cast.ToFloat64(c.Get(key))
}

// GetTime returns the value associated with the key as time with default defaultConfiguration.
func GetTime(key string) time.Time {
	return defaultConfiguration.GetTime(key)
}

// GetTime returns the value associated with the key as time.
func (c *Configuration) GetTime(key string) time.Time {
	return cast.ToTime(c.Get(key))
}

// GetDuration returns the value associated with the key as a duration with default defaultConfiguration.
func GetDuration(key string) time.Duration {
	return defaultConfiguration.GetDuration(key)
}

// GetDuration returns the value associated with the key as a duration.
func (c *Configuration) GetDuration(key string) time.Duration {
	return cast.ToDuration(c.Get(key))
}

// GetStringSlice returns the value associated with the key as a slice of strings with default defaultConfiguration.
func GetStringSlice(key string) []string {
	return defaultConfiguration.GetStringSlice(key)
}

// GetStringSlice returns the value associated with the key as a slice of strings.
func (c *Configuration) GetStringSlice(key string) []string {
	return cast.ToStringSlice(c.Get(key))
}

// GetSlice returns the value associated with the key as a slice of strings with default defaultConfiguration.
func GetSlice(key string) []any {
	return defaultConfiguration.GetSlice(key)
}

// GetSlice returns the value associated with the key as a slice of strings.
func (c *Configuration) GetSlice(key string) []any {
	return cast.ToSlice(c.Get(key))
}

// GetStringMap returns the value associated with the key as a map of interfaces with default defaultConfiguration.
func GetStringMap(key string) map[string]any {
	return defaultConfiguration.GetStringMap(key)
}

// GetStringMap returns the value associated with the key as a map of interfaces.
func (c *Configuration) GetStringMap(key string) map[string]any {
	return cast.ToStringMap(c.Get(key))
}

// GetStringMapString returns the value associated with the key as a map of strings with default defaultConfiguration.
func GetStringMapString(key string) map[string]string {
	return defaultConfiguration.GetStringMapString(key)
}

// GetStringMapString returns the value associated with the key as a map of strings.
func (c *Configuration) GetStringMapString(key string) map[string]string {
	return cast.ToStringMapString(c.Get(key))
}

// GetStringMapStringSlice returns the value associated with the key as a map to a slice of strings with default defaultConfiguration.
func GetStringMapStringSlice(key string) map[string][]string {
	return defaultConfiguration.GetStringMapStringSlice(key)
}

// GetStringMapStringSlice returns the value associated with the key as a map to a slice of strings.
func (c *Configuration) GetStringMapStringSlice(key string) map[string][]string {
	return cast.ToStringMapStringSlice(c.Get(key))
}

// UnmarshalWithExpect unmarshal key, returns expect if failed
func UnmarshalWithExpect(key string, expect any) any {
	return defaultConfiguration.UnmarshalWithExpect(key, expect)
}

// UnmarshalWithExpect unmarshal key, returns expect if failed
func (c *Configuration) UnmarshalWithExpect(key string, expect any) any {
	if expect == nil {
		return nil
	}
	rv := reflect.ValueOf(expect)
	if rv.Kind() != reflect.Pointer || rv.IsNil() {
		_ = c.UnmarshalKey(key, expect)
		return expect
	}
	tmp := reflect.New(rv.Elem().Type())
	tmp.Elem().Set(rv.Elem())
	if err := c.UnmarshalKey(key, tmp.Interface()); err == nil {
		rv.Elem().Set(tmp.Elem())
	}
	return expect
}

// UnmarshalKey takes a single key and unmarshal it into a Struct with default defaultConfiguration.
func UnmarshalKey(key string, rawVal any, opts ...GetOption) error {
	return defaultConfiguration.UnmarshalKey(key, rawVal, opts...)
}

// ErrInvalidKey ...
var ErrInvalidKey = errors.New("invalid key, maybe not exist in config")

// UnmarshalKey takes a single key and unmarshal it into a Struct.
func (c *Configuration) UnmarshalKey(key string, rawVal any, opts ...GetOption) error {
	var options = defaultGetOptions
	for _, opt := range opts {
		opt(&options)
	}

	config := mapstructure.DecoderConfig{
		DecodeHook: mapstructure.StringToTimeDurationHookFunc(),
		Result:     rawVal,
		TagName:    options.TagName,
		Squash:     true,
	}
	decoder, err := mapstructure.NewDecoder(&config)
	if err != nil {
		return err
	}
	if key == "" {
		c.mu.RLock()
		defer c.mu.RUnlock()
		return decoder.Decode(c.override)
	}

	value := c.Get(key)
	if value == nil {
		return errors.Wrap(ErrInvalidKey, key)
	}

	return decoder.Decode(value)
}

func (c *Configuration) find(key string) any {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if dd, ok := c.keyMap.Load(key); ok {
		return dd
	}

	paths := strings.Split(key, c.keyDelim)
	var cur any = c.override
	for _, p := range paths {
		m, ok := cur.(map[string]any)
		if !ok {
			m2, err := cast.ToStringMapE(cur)
			if err != nil {
				cur = nil
				break
			}
			m = m2
		}
		cur, ok = m[p]
		if !ok {
			cur = nil
			break
		}
	}
	c.keyMap.Store(key, cur)
	return cur
}

// Traverse returns flattened configuration map with the given separator.
func (c *Configuration) Traverse(sep string) map[string]any {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.traverse(sep)
}

func lookup(prefix string, target map[string]any, data map[string]any, sep string) {
	for k, v := range target {
		pp := fmt.Sprintf("%s%s%s", prefix, sep, k)
		if prefix == "" {
			pp = k
		}
		if dd, err := cast.ToStringMapE(v); err == nil {
			lookup(pp, dd, data, sep)
		} else {
			data[pp] = v
		}
	}
}

func (c *Configuration) traverse(sep string) map[string]any {
	data := make(map[string]any)
	lookup("", c.override, data, sep)
	return data
}
