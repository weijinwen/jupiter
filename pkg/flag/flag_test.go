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

package flag

import (
	stdflag "flag"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newTestFlagSet() *FlagSet {
	return &FlagSet{
		FlagSet:  stdflag.NewFlagSet("test", stdflag.ContinueOnError),
		actions:  make(map[string]func(string, *FlagSet)),
		environs: make(map[string]string),
	}
}

func withArgs(t *testing.T, args ...string) {
	t.Helper()
	old := os.Args
	os.Args = args
	t.Cleanup(func() { os.Args = old })
}

func TestFlagSetParseUsesEnvForNonBoolFlag(t *testing.T) {
	t.Setenv("TEST_CONFIG", "env.toml")
	withArgs(t, "prog")

	var configAddr string
	fs := newTestFlagSet()
	fs.Register(&StringFlag{
		Name:     "config",
		EnvVar:   "TEST_CONFIG",
		Default:  "default.toml",
		Variable: &configAddr,
	})

	require.NoError(t, fs.Parse())
	assert.Equal(t, "env.toml", fs.String("config"))
	assert.Equal(t, "env.toml", configAddr)
}

func TestFlagSetParseEnvFallbackForBoolAndAction(t *testing.T) {
	t.Setenv("TEST_WATCH", "true")
	withArgs(t, "prog")

	var watchVal bool
	actionCalled := false
	fs := newTestFlagSet()
	fs.Register(&BoolFlag{
		Name:     "watch",
		EnvVar:   "TEST_WATCH",
		Default:  false,
		Variable: &watchVal,
		Action: func(string, *FlagSet) {
			actionCalled = true
		},
	})

	require.NoError(t, fs.Parse())
	assert.True(t, watchVal)
	assert.True(t, fs.Bool("watch"))
	assert.True(t, actionCalled)
}

func TestFlagSetParseCLIOverridesEnv(t *testing.T) {
	t.Setenv("TEST_WATCH", "false")
	withArgs(t, "prog", "--watch=true")

	var watchVal bool
	fs := newTestFlagSet()
	fs.Register(&BoolFlag{
		Name:     "watch",
		EnvVar:   "TEST_WATCH",
		Default:  false,
		Variable: &watchVal,
	})

	require.NoError(t, fs.Parse())
	assert.True(t, watchVal)
}

func TestFlagSetParseDoesNotRunActionWithoutValue(t *testing.T) {
	withArgs(t, "prog")
	t.Setenv("TEST_EMPTY_ENV", "")

	actionCalled := false
	fs := newTestFlagSet()
	fs.Register(&StringFlag{
		Name:    "config",
		EnvVar:  "TEST_EMPTY_ENV",
		Default: "",
		Action: func(string, *FlagSet) {
			actionCalled = true
		},
	})

	require.NoError(t, fs.Parse())
	assert.False(t, actionCalled)
}
