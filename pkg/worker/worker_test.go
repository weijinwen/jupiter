package worker

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type testCommand struct {
	name string
	fn   func(ctx context.Context) error
}

func (c *testCommand) Name() string { return c.name }

func (c *testCommand) Run(ctx context.Context) error { return c.fn(ctx) }

// resetRegistry 替换全局注册表，并在测试结束后恢复。
func resetRegistry(t *testing.T) {
	t.Helper()
	old := registry
	registry = &commandRegistry{
		commands:  make(map[string]Command),
		residents: make(map[string]string),
	}
	t.Cleanup(func() { registry = old })
}

func TestCommandFunc(t *testing.T) {
	called := false
	cmd := CommandFunc(func(ctx context.Context) error {
		called = true
		return nil
	})

	assert.Equal(t, "anonymous", cmd.Name())
	require.NoError(t, cmd.Run(context.Background()))
	assert.True(t, called)
}

func TestRegisterFuncAndList(t *testing.T) {
	resetRegistry(t)

	RegisterFunc("beta", func(ctx context.Context) error { return nil })
	Register(&testCommand{name: "alpha", fn: func(ctx context.Context) error { return nil }})
	RegisterFunc("alpha", func(ctx context.Context) error { return nil }) // 重复注册覆盖

	names := List()
	assert.ElementsMatch(t, []string{"alpha", "beta"}, names)

	cmd, ok := registry.Get("alpha")
	require.True(t, ok)
	assert.Equal(t, "alpha", cmd.Name())

	_, ok = registry.Get("missing")
	assert.False(t, ok)
}

func TestExecute(t *testing.T) {
	resetRegistry(t)

	RegisterFunc("success", func(ctx context.Context) error {
		assert.Equal(t, "value", ctx.Value("key"))
		return nil
	})
	RegisterFunc("failure", func(ctx context.Context) error {
		return errors.New("boom")
	})

	ctx := context.WithValue(context.Background(), "key", "value")
	require.NoError(t, Execute(ctx, "success"))

	err := Execute(context.Background(), "failure")
	require.Error(t, err)
	assert.Equal(t, "boom", err.Error())

	err = Execute(context.Background(), "not-exist")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "command not found: not-exist")
}

func TestExecuteContextCanceled(t *testing.T) {
	resetRegistry(t)

	RegisterFunc("wait", func(ctx context.Context) error {
		<-ctx.Done()
		return ctx.Err()
	})

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := Execute(ctx, "wait")
	require.Error(t, err)
	assert.ErrorIs(t, err, context.Canceled)
}

func TestWithTimeout(t *testing.T) {
	resetRegistry(t)

	base := &testCommand{
		name: "slow",
		fn: func(ctx context.Context) error {
			<-ctx.Done()
			return ctx.Err()
		},
	}
	wrapped := WithTimeout(base, 20*time.Millisecond)

	assert.Equal(t, "slow", wrapped.Name())

	start := time.Now()
	err := Execute(context.Background(), "slow")
	// 尚未注册时返回 not found
	require.Error(t, err)
	assert.True(t, strings.Contains(err.Error(), "command not found"))

	Register(wrapped)
	err = Execute(context.Background(), "slow")
	require.Error(t, err)
	assert.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Less(t, time.Since(start), time.Second)
}

func TestChain(t *testing.T) {
	var order []string
	step := func(name string, err error) Command {
		return &testCommand{name: name, fn: func(ctx context.Context) error {
			order = append(order, name)
			return err
		}}
	}

	chain := Chain(step("first", nil), step("second", nil), step("third", nil))
	assert.Equal(t, "chain", chain.Name())
	require.NoError(t, chain.Run(context.Background()))
	assert.Equal(t, []string{"first", "second", "third"}, order)

	order = nil
	sentinel := errors.New("step failed")
	chain = Chain(step("first", nil), step("second", sentinel), step("third", nil))
	err := chain.Run(context.Background())
	require.Error(t, err)
	assert.ErrorIs(t, err, sentinel)
	assert.Contains(t, err.Error(), "chain failed at second")
	assert.Equal(t, []string{"first", "second"}, order)
}

func TestChainWithStop(t *testing.T) {
	var order []string
	cmds := []Command{
		&testCommand{name: "one", fn: func(ctx context.Context) error {
			order = append(order, "one")
			return ErrStopChain
		}},
		&testCommand{name: "two", fn: func(ctx context.Context) error {
			order = append(order, "two")
			return nil
		}},
	}

	chain := ChainWithStop(cmds...)
	assert.Equal(t, "chain-with-stop", chain.Name())
	require.NoError(t, chain.Run(context.Background()))
	assert.Equal(t, []string{"one"}, order)

	order = nil
	wrappedStop := []Command{
		&testCommand{name: "one", fn: func(ctx context.Context) error {
			order = append(order, "one")
			return errors.New("wrapped: " + ErrStopChain.Error())
		}},
	}
	// 仅 errors.Is(err, ErrStopChain) 才视为正常停止。
	err := ChainWithStop(wrappedStop...).Run(context.Background())
	require.Error(t, err)
	assert.False(t, errors.Is(err, ErrStopChain))

	order = nil
	failing := errors.New("failed")
	chain = ChainWithStop(
		&testCommand{name: "first", fn: func(ctx context.Context) error { return nil }},
		&testCommand{name: "second", fn: func(ctx context.Context) error { return failing }},
		&testCommand{name: "third", fn: func(ctx context.Context) error {
			order = append(order, "third")
			return nil
		}},
	)
	err = chain.Run(context.Background())
	require.Error(t, err)
	assert.ErrorIs(t, err, failing)
	assert.Contains(t, err.Error(), "chain failed at second")
	assert.Empty(t, order)
}

func TestResolveCommandFrom(t *testing.T) {
	tests := []struct {
		name     string
		sub      string
		subArgs  []string
		legacy   string
		wantCmd  string
		wantOK   bool
		wantErr  bool
	}{
		{name: "serve", sub: "serve", wantOK: false},
		{name: "run task", sub: "run", subArgs: []string{"seed-user"}, wantCmd: "seed-user", wantOK: true},
		{name: "run without task", sub: "run", wantErr: true},
		{name: "migrate", sub: "migrate", wantCmd: "migrate", wantOK: true},
		{name: "migrate status", sub: "migrate:status", wantCmd: "migrate:status", wantOK: true},
		{name: "legacy cmd", legacy: "cleanup", wantCmd: "cleanup", wantOK: true},
		{name: "no command", wantOK: false},
		{name: "subcommand wins over legacy", sub: "migrate", legacy: "cleanup", wantCmd: "migrate", wantOK: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cmd, ok, err := resolveCommandFrom(tt.sub, tt.subArgs, tt.legacy)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantOK, ok)
			assert.Equal(t, tt.wantCmd, cmd)
		})
	}
}
