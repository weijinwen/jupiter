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

package flag

import (
	"flag"
	"fmt"
	"os"
	"strconv"
	"strings"
)

var (
	flagset *FlagSet
)

func init() {
	// procName := filepath.Base(os.Args[0])
	// nfs := flag.NewFlagSet(procName, flag.ExitOnError)
	flagset = &FlagSet{
		FlagSet:  flag.CommandLine,
		flags:    defaultFlags,
		actions:  make(map[string]func(string, *FlagSet)),
		environs: make(map[string]string),
	}
}

// Flag ...
type (
	// Flag defines application flag.
	Flag interface {
		Apply(*FlagSet)
	}

	// FlagSet wraps a set of Flags.
	FlagSet struct {
		*flag.FlagSet
		flags          []Flag
		actions        map[string]func(string, *FlagSet)
		environs       map[string]string
		subcommand     string
		subcommandArgs []string
	}
)

// Register ...
func Register(fs ...Flag) {
	flagset.Register(fs...)
}

// Register ...
func (fs *FlagSet) Register(flags ...Flag) {
	fs.flags = append(fs.flags, flags...)
}

// With adds flags to the flagset.
func With(fs ...Flag) { flagset.With(fs...) }

// With adds flags to provided flagset.
func (fs *FlagSet) With(flags ...Flag) {
	fs.flags = append(fs.flags, flags...)
}

// Parse parses the flagset.
func Parse() error {
	return flagset.Parse()
}

// Lookup lookup flag value by name
func (fs *FlagSet) Lookup(name string) *flag.Flag {
	return fs.FlagSet.Lookup(name)
}

// Parse parses provided flagset.
func (fs *FlagSet) Parse() error {
	if fs.Parsed() {
		return nil
	}
	for _, f := range fs.flags {
		f.Apply(fs)
	}

	// 解析子命令：命令行第一个非 flag 参数视为子命令，
	// 其余非 flag 参数视为子命令参数（如 run <task>）。
	// 同时兼容子命令放在 flag 前后两种写法，并把 flag 参数还原后交给标准 flag 包解析。
	fs.subcommand = ""
	fs.subcommandArgs = nil
	args, positional, legacyArgs := fs.extractSubcommand(os.Args[1:])
	if len(positional) > 0 {
		fs.subcommand = positional[0]
		fs.subcommandArgs = positional[1:]
	}

	if err := fs.FlagSet.Parse(args); err != nil {
		return err
	}
	if len(legacyArgs) > 0 {
		// 标准 FlagSet 在第一个位置参数处停止解析并保留原始尾部。
		// 单独恢复 Args，避免把分隔符当成缺少值的 flag 的值。
		if err := fs.FlagSet.Parse(append([]string{"--"}, legacyArgs...)); err != nil {
			return err
		}
	}

	visited := make(map[string]bool)
	fs.FlagSet.Visit(func(f *flag.Flag) {
		visited[f.Name] = true
	})

	// 命令行未显式传入时，应用环境变量（优先级：命令行 > 环境变量 > 默认值）
	envSet := make(map[string]bool)
	fs.FlagSet.VisitAll(func(f *flag.Flag) {
		if visited[f.Name] {
			return
		}
		if env := fs.environs[f.Name]; env != "" {
			if err := f.Value.Set(env); err == nil {
				envSet[f.Name] = true
			}
		}
	})

	fs.FlagSet.VisitAll(func(f *flag.Flag) {
		if !visited[f.Name] && !envSet[f.Name] {
			return
		}
		// do action hook after parse flagset
		if action, ok := fs.actions[f.Name]; ok && action != nil {
			action(f.Name, fs)
		}
	})

	return nil
}

// extractSubcommand 从命令行参数中拆出 flag 参数与非 flag 位置参数。
// 需要区分带值 flag 与其后的值（如 --config config.toml），避免把值误判为子命令。
func (fs *FlagSet) extractSubcommand(args []string) (flags, positional, legacyArgs []string) {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			if legacyArgs == nil {
				legacyArgs = args[i+1:]
			}
			positional = append(positional, args[i+1:]...)
			break
		}
		if !strings.HasPrefix(arg, "-") || arg == "-" {
			if legacyArgs == nil {
				legacyArgs = args[i:]
			}
			positional = append(positional, arg)
			continue
		}
		flags = append(flags, arg)
		if strings.Contains(arg, "=") {
			continue
		}
		name := strings.TrimLeft(arg, "-")
		f := fs.FlagSet.Lookup(name)
		if f == nil {
			continue
		}
		// bool flag 不消耗后续参数，其余 flag 需要把下一个参数作为值一起保留
		if bf, ok := f.Value.(interface{ IsBoolFlag() bool }); ok && bf.IsBoolFlag() {
			continue
		}
		if i+1 < len(args) {
			i++
			flags = append(flags, args[i])
		}
	}
	return flags, positional, legacyArgs
}

// Subcommand 返回解析到的子命令，无子命令时返回空字符串。
func Subcommand() string { return flagset.Subcommand() }

// Subcommand 返回解析到的子命令，无子命令时返回空字符串。
func (fs *FlagSet) Subcommand() string { return fs.subcommand }

// SubcommandArgs 返回子命令的所有位置参数。
func SubcommandArgs() []string { return flagset.SubcommandArgs() }

// SubcommandArgs 返回子命令的所有位置参数。
func (fs *FlagSet) SubcommandArgs() []string { return fs.subcommandArgs }

// BoolE parses bool flag of the flagset with error returned.
func BoolE(name string) (bool, error) { return flagset.BoolE(name) }

// BoolE parses bool flag of provided flagset with error returned.
func (fs *FlagSet) BoolE(name string) (bool, error) {
	flag := fs.Lookup(name)
	if flag != nil {
		return strconv.ParseBool(flag.Value.String())
	}

	return false, fmt.Errorf("undefined flag name: %s", name)
}

// Bool parses bool flag of the flagset.
func Bool(name string) bool { return flagset.Bool(name) }

// Bool parses bool flag of provided flagset.
func (fs *FlagSet) Bool(name string) bool {
	ret, _ := fs.BoolE(name)
	return ret
}

// StringE parses string flag of the flagset with error returned.
func StringE(name string) (string, error) { return flagset.StringE(name) }

// StringE parses string flag of provided flagset with error returned.
func (fs *FlagSet) StringE(name string) (string, error) {
	flag := fs.Lookup(name)
	if flag != nil {
		return flag.Value.String(), nil
	}

	return "", fmt.Errorf("undefined flag name: %s", name)
}

// String parses string flag of the flagset.
func String(name string) string { return flagset.String(name) }

// String parses string flag of provided flagset.
func (fs *FlagSet) String(name string) string {
	ret, _ := fs.StringE(name)
	return ret
}

// IntE parses int flag of the flagset with error returned.
func IntE(name string) (int64, error) { return flagset.IntE(name) }

// IntE parses int flag of provided flagset with error returned.
func (fs *FlagSet) IntE(name string) (int64, error) {
	flag := fs.Lookup(name)
	if flag != nil {
		return strconv.ParseInt(flag.Value.String(), 10, 64)
	}

	return 0, fmt.Errorf("undefined flag name: %s", name)
}

// Int parses int flag of the flagset.
func Int(name string) int64 { return flagset.Int(name) }

// Int parses int flag of provided flagset.
func (fs *FlagSet) Int(name string) int64 {
	ret, _ := fs.IntE(name)
	return ret
}

// UintE parses int flag of the flagset with error returned.
func UintE(name string) (uint64, error) { return flagset.UintE(name) }

// UintE parses int flag of provided flagset with error returned.
func (fs *FlagSet) UintE(name string) (uint64, error) {
	flag := fs.Lookup(name)
	if flag != nil {
		return strconv.ParseUint(flag.Value.String(), 10, 64)
	}

	return 0, fmt.Errorf("undefined flag name: %s", name)
}

// Uint parses int flag of the flagset.
func Uint(name string) uint64 { return flagset.Uint(name) }

// Uint parses int flag of provided flagset.
func (fs *FlagSet) Uint(name string) uint64 {
	ret, _ := fs.UintE(name)
	return ret
}

// Float64E parses int flag of the flagset with error returned.
func Float64E(name string) (float64, error) { return flagset.Float64E(name) }

// Float64E parses int flag of provided flagset with error returned.
func (fs *FlagSet) Float64E(name string) (float64, error) {
	flag := fs.Lookup(name)
	if flag != nil {
		return strconv.ParseFloat(flag.Value.String(), 64)
	}

	return 0.0, fmt.Errorf("undefined flag name: %s", name)
}

// Float64 parses int flag of the flagset.
func Float64(name string) float64 { return flagset.Float64(name) }

// Float64 parses int flag of provided flagset.
func (fs *FlagSet) Float64(name string) float64 {
	ret, _ := fs.Float64E(name)
	return ret
}

// BoolFlag is a bool flag implements of Flag interface.
type BoolFlag struct {
	Name     string
	Usage    string
	EnvVar   string
	Default  bool
	Variable *bool
	Action   func(string, *FlagSet)
}

// Apply implements of Flag Apply function.
func (f *BoolFlag) Apply(set *FlagSet) {
	for _, field := range strings.Split(f.Name, ",") {
		field = strings.TrimSpace(field)
		if f.Variable != nil {
			set.FlagSet.BoolVar(f.Variable, field, f.Default, f.Usage)
		} else {
			set.FlagSet.Bool(field, f.Default, f.Usage)
		}

		set.actions[field] = f.Action
		set.environs[field] = os.Getenv(f.EnvVar)
	}
}

// StringFlag is a string flag implements of Flag interface.
type StringFlag struct {
	Name     string
	Usage    string
	EnvVar   string
	Default  string
	Variable *string
	// Action hooked after call fs.Parse()
	Action func(string, *FlagSet)
}

// Apply implements of Flag Apply function.
func (f *StringFlag) Apply(set *FlagSet) {
	for _, field := range strings.Split(f.Name, ",") {
		field = strings.TrimSpace(field)
		if f.Variable != nil {
			set.FlagSet.StringVar(f.Variable, field, f.Default, f.Usage)
		} else {
			set.FlagSet.String(field, f.Default, f.Usage)
		}
		set.actions[field] = f.Action
		set.environs[field] = os.Getenv(f.EnvVar)
	}
}

// IntFlag is an int flag implements of Flag interface.
type IntFlag struct {
	Name     string
	Usage    string
	Default  int
	Variable *int
	Action   func(string, *FlagSet)
}

// Apply implements of Flag Apply function.
func (f *IntFlag) Apply(set *FlagSet) {
	for _, field := range strings.Split(f.Name, ",") {
		field = strings.TrimSpace(field)
		if f.Variable != nil {
			set.FlagSet.IntVar(f.Variable, field, f.Default, f.Usage)
		} else {
			set.FlagSet.Int(field, f.Default, f.Usage)
		}
		set.actions[field] = f.Action
	}
}

// UintFlag is an uint flag implements of Flag interface.
type UintFlag struct {
	Name     string
	Usage    string
	Default  uint
	Variable *uint
	Action   func(string, *FlagSet)
}

// Apply implements of Flag Apply function.
func (f *UintFlag) Apply(set *FlagSet) {
	for _, field := range strings.Split(f.Name, ",") {
		field = strings.TrimSpace(field)
		if f.Variable != nil {
			set.FlagSet.UintVar(f.Variable, field, f.Default, f.Usage)
		} else {
			set.FlagSet.Uint(field, f.Default, f.Usage)
		}
		set.actions[field] = f.Action
	}
}

// Float64Flag is a float flag implements of Flag interface.
type Float64Flag struct {
	Name     string
	Usage    string
	Default  float64
	Variable *float64
	Action   func(string, *FlagSet)
}

// Apply implements of Flag Apply function.
func (f *Float64Flag) Apply(set *FlagSet) {
	for _, field := range strings.Split(f.Name, ",") {
		field = strings.TrimSpace(field)
		if f.Variable != nil {
			set.FlagSet.Float64Var(f.Variable, field, f.Default, f.Usage)
		} else {
			set.FlagSet.Float64(field, f.Default, f.Usage)
		}
		set.actions[field] = f.Action
	}
}
