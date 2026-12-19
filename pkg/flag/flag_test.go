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
	"io"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newTestFlagSet() *FlagSet {
	fs := stdflag.NewFlagSet("test", stdflag.ContinueOnError)
	fs.SetOutput(io.Discard)
	return &FlagSet{
		FlagSet:  fs,
		actions:  make(map[string]func(string, *FlagSet)),
		environs: make(map[string]string),
	}
}

func withArgs(t *testing.T, args ...string) {
	t.Helper()
	oldArgs := os.Args
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		os.Args = append([]string{"test"}, args...)
	} else {
		os.Args = args
	}
	t.Cleanup(func() { os.Args = oldArgs })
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

func TestStringFlagDefaultAndParse(t *testing.T) {
	t.Run("default value", func(t *testing.T) {
		withArgs(t)
		fs := newTestFlagSet()
		var got string
		fs.Register(&StringFlag{Name: "name", Usage: "name", Default: "default", Variable: &got})
		require.NoError(t, fs.Parse())

		assert.Equal(t, "default", got)
		val, err := fs.StringE("name")
		require.NoError(t, err)
		assert.Equal(t, "default", val)
		assert.Equal(t, "default", fs.String("name"))
	})

	t.Run("command line value", func(t *testing.T) {
		withArgs(t, "--name=alice")
		fs := newTestFlagSet()
		fs.Register(&StringFlag{Name: "name", Default: "default"})
		require.NoError(t, fs.Parse())

		assert.Equal(t, "alice", fs.String("name"))
	})

	t.Run("multiple names", func(t *testing.T) {
		withArgs(t, "--second=value")
		fs := newTestFlagSet()
		fs.Register(&StringFlag{Name: "first, second", Default: "default"})
		require.NoError(t, fs.Parse())

		assert.Equal(t, "default", fs.String("first"))
		assert.Equal(t, "value", fs.String("second"))
	})
}

func TestBoolIntUintFloatFlags(t *testing.T) {
	withArgs(t, "--enabled", "--count=42", "--size=7", "--ratio=3.14")
	fs := newTestFlagSet()
	var (
		enabled bool
		count   int
		size    uint
		ratio   float64
	)
	fs.Register(
		&BoolFlag{Name: "enabled", Default: false, Variable: &enabled},
		&IntFlag{Name: "count", Default: 1, Variable: &count},
		&UintFlag{Name: "size", Default: 2, Variable: &size},
		&Float64Flag{Name: "ratio", Default: 0.5, Variable: &ratio},
	)
	require.NoError(t, fs.Parse())

	assert.True(t, enabled)
	assert.True(t, fs.Bool("enabled"))
	assert.Equal(t, int64(42), fs.Int("count"))
	assert.Equal(t, int64(42), int64(count))
	assert.Equal(t, uint64(7), fs.Uint("size"))
	assert.Equal(t, uint(7), size)
	assert.InDelta(t, 3.14, fs.Float64("ratio"), 1e-9)
	assert.InDelta(t, 3.14, ratio, 1e-9)
}

func TestFlagParseErrors(t *testing.T) {
	tests := []struct {
		name string
		flag Flag
		args []string
	}{
		{name: "invalid bool", flag: &BoolFlag{Name: "b"}, args: []string{"--b=notbool"}},
		{name: "invalid int", flag: &IntFlag{Name: "i"}, args: []string{"--i=notint"}},
		{name: "invalid uint", flag: &UintFlag{Name: "u"}, args: []string{"--u=-1"}},
		{name: "invalid float", flag: &Float64Flag{Name: "f"}, args: []string{"--f=notfloat"}},
		{name: "undefined flag", flag: &StringFlag{Name: "s"}, args: []string{"--unknown=x"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			withArgs(t, tt.args...)
			fs := newTestFlagSet()
			fs.Register(tt.flag)
			assert.Error(t, fs.Parse())
		})
	}
}

func TestFlagTypeEUndefined(t *testing.T) {
	fs := newTestFlagSet()

	_, err := fs.StringE("missing")
	assert.ErrorContains(t, err, "undefined flag name: missing")
	_, err = fs.BoolE("missing")
	assert.ErrorContains(t, err, "undefined flag name: missing")
	_, err = fs.IntE("missing")
	assert.ErrorContains(t, err, "undefined flag name: missing")
	_, err = fs.UintE("missing")
	assert.ErrorContains(t, err, "undefined flag name: missing")
	_, err = fs.Float64E("missing")
	assert.ErrorContains(t, err, "undefined flag name: missing")

	assert.Equal(t, "", fs.String("missing"))
	assert.False(t, fs.Bool("missing"))
	assert.Equal(t, int64(0), fs.Int("missing"))
	assert.Equal(t, uint64(0), fs.Uint("missing"))
	assert.Equal(t, 0.0, fs.Float64("missing"))
	assert.Nil(t, fs.Lookup("missing"))
}

func TestActionTriggeredOnlyForExplicitFlags(t *testing.T) {
	t.Run("default not triggered", func(t *testing.T) {
		withArgs(t)
		fs := newTestFlagSet()
		var called []string
		fs.Register(&StringFlag{
			Name:    "name",
			Default: "default",
			Action: func(name string, fs *FlagSet) {
				called = append(called, name)
			},
		})
		require.NoError(t, fs.Parse())
		assert.Empty(t, called)
	})

	t.Run("explicit flag triggered once even on repeated Parse", func(t *testing.T) {
		withArgs(t, "--name=alice")
		fs := newTestFlagSet()
		calls := 0
		var actionFS *FlagSet
		fs.Register(&StringFlag{
			Name:    "name",
			Default: "default",
			Action: func(name string, set *FlagSet) {
				calls++
				actionFS = set
			},
		})
		require.NoError(t, fs.Parse())
		require.NoError(t, fs.Parse())

		assert.Equal(t, 1, calls)
		assert.Equal(t, fs, actionFS)
		assert.Equal(t, "alice", fs.String("name"))
	})
}

func TestEnvFallbackBehavior(t *testing.T) {
	t.Run("empty string default falls back to env", func(t *testing.T) {
		t.Setenv("JUPITER_TEST_STR_ENV", "from-env")
		withArgs(t)
		fs := newTestFlagSet()
		fs.Register(&StringFlag{Name: "envstr", EnvVar: "JUPITER_TEST_STR_ENV", Default: ""})
		require.NoError(t, fs.Parse())

		assert.Equal(t, "from-env", fs.String("envstr"))
		assert.Equal(t, "from-env", fs.String("envstr"))
	})

	t.Run("non-empty string default overridden by env", func(t *testing.T) {
		t.Setenv("JUPITER_TEST_STR_ENV2", "from-env")
		withArgs(t)
		fs := newTestFlagSet()
		fs.Register(&StringFlag{Name: "envstr", EnvVar: "JUPITER_TEST_STR_ENV2", Default: "default"})
		require.NoError(t, fs.Parse())

		assert.Equal(t, "from-env", fs.String("envstr"))
	})

	t.Run("bool default overridden by env", func(t *testing.T) {
		t.Setenv("JUPITER_TEST_BOOL_ENV", "true")
		withArgs(t)
		fs := newTestFlagSet()
		fs.Register(&BoolFlag{Name: "envbool", EnvVar: "JUPITER_TEST_BOOL_ENV", Default: false})
		require.NoError(t, fs.Parse())

		assert.True(t, fs.Bool("envbool"))
	})

	t.Run("explicit flag has priority", func(t *testing.T) {
		t.Setenv("JUPITER_TEST_STR_ENV3", "from-env")
		withArgs(t, "--envstr=from-arg")
		fs := newTestFlagSet()
		fs.Register(&StringFlag{Name: "envstr", EnvVar: "JUPITER_TEST_STR_ENV3", Default: ""})
		require.NoError(t, fs.Parse())

		assert.Equal(t, "from-arg", fs.String("envstr"))
	})
}

func TestPackageLevelFlagRegistrationAndParse(t *testing.T) {
	t.Setenv("JUPITER_TEST_PKG_ENV", "env-value")
	oldFlagSet := flagset
	oldArgs := os.Args
	t.Cleanup(func() {
		flagset = oldFlagSet
		os.Args = oldArgs
	})

	fs := newTestFlagSet()
	fs.SetOutput(io.Discard)
	flagset = fs
	os.Args = []string{"app", "--pkg-str=hello", "--pkg-bool"}

	Register(
		&StringFlag{Name: "pkg-str", Default: "default"},
		&BoolFlag{Name: "pkg-bool", Default: false},
		&StringFlag{Name: "pkg-env", EnvVar: "JUPITER_TEST_PKG_ENV", Default: ""},
	)
	With(&IntFlag{Name: "pkg-int", Default: 5})

	require.NoError(t, Parse())
	assert.Equal(t, "hello", String("pkg-str"))
	assert.True(t, Bool("pkg-bool"))
	assert.Equal(t, "env-value", String("pkg-env"))
	assert.Equal(t, int64(5), Int("pkg-int"))
}

func TestSubcommandParsing(t *testing.T) {
	t.Run("subcommand before flags", func(t *testing.T) {
		withArgs(t, "app", "migrate", "--config=config.toml")
		fs := newTestFlagSet()
		fs.Register(&StringFlag{Name: "config", Default: ""})
		require.NoError(t, fs.Parse())
		assert.Equal(t, "migrate", fs.Subcommand())
		assert.Empty(t, fs.SubcommandArgs())
		assert.Equal(t, "config.toml", fs.String("config"))
	})

	t.Run("subcommand after flags", func(t *testing.T) {
		withArgs(t, "app", "--config=config.toml", "run", "seed-user", "--cmd-timeout=5m")
		fs := newTestFlagSet()
		fs.Register(&StringFlag{Name: "config", Default: ""}, &StringFlag{Name: "cmd-timeout", Default: "30m"})
		require.NoError(t, fs.Parse())
		assert.Equal(t, "run", fs.Subcommand())
		assert.Equal(t, []string{"seed-user"}, fs.SubcommandArgs())
		assert.Equal(t, "config.toml", fs.String("config"))
		assert.Equal(t, "5m", fs.String("cmd-timeout"))
		assert.Equal(t, []string{"run", "seed-user", "--cmd-timeout=5m"}, fs.FlagSet.Args())
		assert.Equal(t, "seed-user", fs.Arg(1))
		assert.Equal(t, 3, fs.NArg())
	})

	t.Run("flag with separate value before subcommand", func(t *testing.T) {
		withArgs(t, "app", "--config", "config.toml", "migrate")
		fs := newTestFlagSet()
		fs.Register(&StringFlag{Name: "config", Default: ""})
		require.NoError(t, fs.Parse())
		assert.Equal(t, "migrate", fs.Subcommand())
		assert.Equal(t, "config.toml", fs.String("config"))
		assert.Equal(t, []string{"migrate"}, fs.Args())
	})

	t.Run("no subcommand", func(t *testing.T) {
		withArgs(t, "app", "--config=config.toml")
		fs := newTestFlagSet()
		fs.Register(&StringFlag{Name: "config", Default: ""})
		require.NoError(t, fs.Parse())
		assert.Equal(t, "", fs.Subcommand())
		assert.Empty(t, fs.SubcommandArgs())
	})

	t.Run("arguments after delimiter", func(t *testing.T) {
		withArgs(t, "app", "--config=config.toml", "--", "run", "-task", "--")
		fs := newTestFlagSet()
		fs.Register(&StringFlag{Name: "config"})
		require.NoError(t, fs.Parse())
		assert.Equal(t, "run", fs.Subcommand())
		assert.Equal(t, []string{"-task", "--"}, fs.SubcommandArgs())
		assert.Equal(t, []string{"run", "-task", "--"}, fs.Args())
	})

	t.Run("missing flag value with a subcommand", func(t *testing.T) {
		withArgs(t, "app", "run", "seed-user", "--config")
		fs := newTestFlagSet()
		fs.Register(&StringFlag{Name: "config"})
		require.ErrorContains(t, fs.Parse(), "flag needs an argument: -config")
	})
}
