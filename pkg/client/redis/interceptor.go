package redis

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/fatih/color"
	"github.com/redis/go-redis/v9"

	prome "github.com/weijinwen/jupiter/pkg/core/metric"
	"github.com/weijinwen/jupiter/pkg/util/xstring"
	"github.com/weijinwen/jupiter/pkg/xlog"
)

type redigoContextKeyType struct{}

var ctxBegKey = redigoContextKeyType{}

type interceptor struct {
	beforeProcess         func(ctx context.Context, cmd redis.Cmder) (context.Context, error)
	afterProcess          func(ctx context.Context, cmd redis.Cmder) error
	beforeProcessPipeline func(ctx context.Context, cmds []redis.Cmder) (context.Context, error)
	afterProcessPipeline  func(ctx context.Context, cmds []redis.Cmder) error
}

func (i *interceptor) DialHook(next redis.DialHook) redis.DialHook {
	return next
}

func (i *interceptor) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		ctx, err := i.beforeProcess(ctx, cmd)
		if err != nil {
			return err
		}
		err = next(ctx, cmd)
		afterErr := i.afterProcess(ctx, cmd)
		if err != nil {
			return err
		}
		return afterErr
	}
}

func (i *interceptor) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		ctx, err := i.beforeProcessPipeline(ctx, cmds)
		if err != nil {
			return err
		}
		err = next(ctx, cmds)
		afterErr := i.afterProcessPipeline(ctx, cmds)
		if err != nil {
			return err
		}
		return afterErr
	}
}

// elapsed 计算命令耗时，未经过 fixedInterceptor 设置起始时间时返回 0，避免类型断言 panic。
func elapsed(ctx context.Context) time.Duration {
	beg, ok := ctx.Value(ctxBegKey).(time.Time)
	if !ok {
		return 0
	}
	return time.Since(beg)
}

func newInterceptor(compName string, config *Config, logger *xlog.Logger) *interceptor {
	return &interceptor{
		beforeProcess: func(ctx context.Context, cmd redis.Cmder) (context.Context, error) {
			return ctx, nil
		},
		afterProcess: func(ctx context.Context, cmd redis.Cmder) error {
			return nil
		},
		beforeProcessPipeline: func(ctx context.Context, cmds []redis.Cmder) (context.Context, error) {
			return ctx, nil
		},
		afterProcessPipeline: func(ctx context.Context, cmds []redis.Cmder) error {
			return nil
		},
	}
}

func (i *interceptor) setBeforeProcess(p func(ctx context.Context, cmd redis.Cmder) (context.Context, error)) *interceptor {
	i.beforeProcess = p
	return i
}

func (i *interceptor) setAfterProcess(p func(ctx context.Context, cmd redis.Cmder) error) *interceptor {
	i.afterProcess = p
	return i
}

func (i *interceptor) setBeforeProcessPipeline(p func(ctx context.Context, cmds []redis.Cmder) (context.Context, error)) *interceptor {
	i.beforeProcessPipeline = p
	return i
}

func (i *interceptor) setAfterProcessPipeline(p func(ctx context.Context, cmds []redis.Cmder) error) *interceptor {
	i.afterProcessPipeline = p
	return i
}
func fixedInterceptor(compName string, addr string, config *Config, logger *xlog.Logger) *interceptor {
	return newInterceptor(compName, config, logger).
		setBeforeProcess(func(ctx context.Context, cmd redis.Cmder) (context.Context, error) {
			return context.WithValue(ctx, ctxBegKey, time.Now()), nil
		}).
		setBeforeProcessPipeline(func(ctx context.Context, cmds []redis.Cmder) (context.Context, error) {
			return context.WithValue(ctx, ctxBegKey, time.Now()), nil
		}).setAfterProcess(func(ctx context.Context, cmd redis.Cmder) error {
		cost := elapsed(ctx)

		if config.SlowLogThreshold > time.Duration(0) && cost > config.SlowLogThreshold {
			logger.Error("slow",
				xlog.FieldErr(errors.New("redis slow command")),
				xlog.FieldName(cmd.Name()),
				xlog.FieldAddr(addr),
				xlog.FieldCost(cost))
		}
		return nil
	}).setAfterProcessPipeline(func(ctx context.Context, cmds []redis.Cmder) error {
		cost := elapsed(ctx)

		if config.SlowLogThreshold > time.Duration(0) && cost > config.SlowLogThreshold {
			logger.Error("slow",
				xlog.FieldErr(errors.New("redis slow command")),
				xlog.FieldType("pipeline"),
				xlog.FieldName(getCmdsName(cmds)),
				xlog.FieldAddr(addr),
				xlog.FieldCost(cost))
		}
		return nil
	})

}
const maxLogValueLen = 256

func truncateLogString(s string, maxLen int) string {
	if maxLen <= 0 || len(s) <= maxLen {
		return s
	}
	cut := maxLen
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "...(truncated)"
}

func sanitizeCmdArgs(cmd redis.Cmder) []any {
	orig := cmd.Args()
	if len(orig) == 0 {
		return nil
	}
	args := make([]any, len(orig))
	copy(args, orig)

	name := strings.ToLower(cmd.Name())
	switch name {
	case "auth":
		for i := 1; i < len(args); i++ {
			args[i] = "***"
		}
		return args
	case "hello":
		for i := 1; i < len(args); i++ {
			if s, ok := args[i].(string); ok && strings.EqualFold(s, "auth") {
				if i+2 < len(args) {
					args[i+2] = "***"
					i += 2
				} else if i+1 < len(args) {
					args[i+1] = "***"
					i++
				}
			}
		}
	}

	for i := 1; i < len(args); i++ {
		switch v := args[i].(type) {
		case string:
			if len(v) > maxLogValueLen {
				args[i] = truncateLogString(v, maxLogValueLen)
			}
		case []byte:
			if len(v) > maxLogValueLen {
				args[i] = truncateLogString(string(v), maxLogValueLen)
			}
		}
	}
	return args
}

func debugInterceptor(compName string, addr string, config *Config, logger *xlog.Logger) *interceptor {

	return newInterceptor(compName, config, logger).
		setAfterProcess(func(ctx context.Context, cmd redis.Cmder) error {
			cost := elapsed(ctx)
			err := cmd.Err()
			args := sanitizeCmdArgs(cmd)
			fmt.Println(xstring.CallerName(6))
			fmt.Printf("[redis ] %s (%s) :\n", addr, cost) // nolint
			if err != nil {
				fmt.Print(color.RedString("# %s %+v, ERR=(%s)\n\n", cmd.Name(), args, err.Error())) // nolint
			} else {
				fmt.Print(color.YellowString("# %s %+v: %s\n\n", cmd.Name(), args, response(cmd))) // nolint
			}
			return nil
		}).
		setAfterProcessPipeline(func(ctx context.Context, cmds []redis.Cmder) error {
			cost := elapsed(ctx)
			fmt.Println(xstring.CallerName(8))
			fmt.Printf("[redis pipeline] %s (%s) :\n", addr, cost) // nolint
			for _, cmd := range cmds {
				err := cmd.Err()
				args := sanitizeCmdArgs(cmd)
				if err != nil {
					fmt.Print(color.RedString("* %s %+v, ERR=<%s>\n", cmd.Name(), args, err.Error())) // nolint
				} else {
					fmt.Print(color.YellowString("* %s %+v: %s\n", cmd.Name(), args, response(cmd))) // nolint
				}
			}
			fmt.Print("  \n") // nolint
			return nil
		})
}
func metricInterceptor(compName string, addr string, config *Config, logger *xlog.Logger) *interceptor {

	return newInterceptor(compName, config, logger).
		setAfterProcess(func(ctx context.Context, cmd redis.Cmder) error {
			cost := elapsed(ctx)
			err := cmd.Err()
			name := strings.ToUpper(cmd.Name())
			prome.LibHandleHistogram.WithLabelValues(prome.TypeRedis, name, addr).Observe(cost.Seconds())
			if err != nil {
				if errors.Is(err, redis.Nil) {
					prome.LibHandleCounter.Inc(prome.TypeRedis, name, addr, "Empty")
				} else {
					prome.LibHandleCounter.Inc(prome.TypeRedis, name, addr, "Error")
				}
			} else {
				prome.LibHandleCounter.Inc(prome.TypeRedis, name, addr, "OK")
			}
			return nil
		}).setAfterProcessPipeline(func(ctx context.Context, cmds []redis.Cmder) error {
		cost := elapsed(ctx)
		prome.LibHandleHistogram.WithLabelValues(prome.TypeRedis, "PIPELINE", addr).Observe(cost.Seconds())
		for _, cmd := range cmds {
			name := strings.ToUpper(cmd.Name())
			if cmd.Err() != nil {
				if errors.Is(cmd.Err(), redis.Nil) {
					prome.LibHandleCounter.Inc(prome.TypeRedis, name, addr, "Empty")
				} else {
					prome.LibHandleCounter.Inc(prome.TypeRedis, name, addr, "Error")
				}
			} else {
				prome.LibHandleCounter.Inc(prome.TypeRedis, name, addr, "OK")
			}
		}
		return nil
	})
}
func accessInterceptor(compName string, addr string, config *Config, logger *xlog.Logger) *interceptor {
	return newInterceptor(compName, config, logger).
		setAfterProcess(func(ctx context.Context, cmd redis.Cmder) error {
			var fields = make([]xlog.Field, 0, 15)
			var err = cmd.Err()
			cost := elapsed(ctx)
			fields = append(fields, xlog.FieldKey(compName),
				xlog.FieldMethod(cmd.Name()),
				xlog.FieldAddr(addr),
				xlog.Any("req", sanitizeCmdArgs(cmd)),
				xlog.FieldCost(cost))

			// error
			if err != nil {
				fields = append(fields, xlog.FieldErr(err))
				if errors.Is(err, redis.Nil) {
					logger.Warn("access", fields...)
					return nil
				}
				logger.Error("access", fields...)
				return nil
			}
			fields = append(fields, xlog.Any("res", response(cmd)))
			logger.Info("access", fields...)

			return nil
		},
		).setAfterProcessPipeline(func(ctx context.Context, cmds []redis.Cmder) error {
		cost := elapsed(ctx)

		for _, cmd := range cmds {
			var fields = make([]xlog.Field, 0, 15)
			var err = cmd.Err()
			fields = append(fields, xlog.FieldKey(compName),
				xlog.FieldType("pipeline"),
				xlog.FieldMethod(cmd.Name()),
				xlog.FieldAddr(addr),
				xlog.Any("req", sanitizeCmdArgs(cmd)),
				xlog.FieldCost(cost))

			// error
			if err != nil {
				fields = append(fields, xlog.FieldErr(err))
				if errors.Is(err, redis.Nil) {
					logger.Warn("access", fields...)
					continue
				}
				logger.Error("access", fields...)
				continue
			}
			fields = append(fields, xlog.Any("res", response(cmd)))
			logger.Info("access", fields...)

			continue
		}
		return nil
	})
}

func response(cmd redis.Cmder) string {
	var out string
	switch recv := cmd.(type) {
	case *redis.Cmd:
		out = fmt.Sprintf("%v", recv.Val())
	case *redis.StringCmd:
		out = recv.Val()
	case *redis.StatusCmd:
		out = recv.Val()
	case *redis.IntCmd:
		out = fmt.Sprintf("%v", recv.Val())
	case *redis.FloatCmd:
		out = fmt.Sprintf("%v", recv.Val())
	case *redis.DurationCmd:
		out = fmt.Sprintf("%v", recv.Val())
	case *redis.BoolCmd:
		out = fmt.Sprintf("%v", recv.Val())
	case *redis.CommandsInfoCmd:
		out = fmt.Sprintf("%v", recv.Val())
	case *redis.StringSliceCmd:
		out = fmt.Sprintf("%v", recv.Val())
	case *redis.IntSliceCmd:
		out = fmt.Sprintf("%v", recv.Val())
	case *redis.BoolSliceCmd:
		out = fmt.Sprintf("%v", recv.Val())
	case *redis.FloatSliceCmd:
		out = fmt.Sprintf("%v", recv.Val())
	case *redis.SliceCmd:
		out = fmt.Sprintf("%v", recv.Val())
	case *redis.MapStringStringCmd:
		out = fmt.Sprintf("%v", recv.Val())
	case *redis.ZSliceCmd:
		out = fmt.Sprintf("%v", recv.Val())
	case *redis.ScanCmd:
		keys, cursor := recv.Val()
		out = fmt.Sprintf("cursor=%d keys=%v", cursor, keys)
	default:
		return ""
	}
	return truncateLogString(out, maxLogValueLen)
}
func getCmdsName(cmds []redis.Cmder) string {
	cmdNameMap := map[string]bool{}
	cmdName := []string{}
	for _, cmd := range cmds {
		if !cmdNameMap[cmd.Name()] {
			cmdName = append(cmdName, cmd.Name())
			cmdNameMap[cmd.Name()] = true
		}
	}
	return strings.Join(cmdName, "_")
}
