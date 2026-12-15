package singleton

import (
	"reflect"
	"testing"

	"github.com/weijinwen/jupiter/pkg/core/constant"
)

func TestStore(t *testing.T) {
	{
		type args struct {
			module constant.Module
			key    string
			val    any
		}
		tests := []struct {
			name string
			args args
		}{
			// TODO: Add test cases.
			{
				name: "test1",
				args: args{
					module: constant.ModuleClientEtcd,
					key:    "key",
					val:    "5test1",
				},
			},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				Store(tt.args.module, tt.args.key, tt.args.val)
			})
		}
	}

	{
		type args struct {
			module constant.Module
			key    string
		}
		tests := []struct {
			name  string
			args  args
			want  any
			want1 bool
		}{
			// TODO: Add test cases.
			{
				name: "test1",
				args: args{
					module: constant.ModuleClientEtcd,
					key:    "key",
				},
				want:  "5test1",
				want1: true,
			},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				got, got1 := Load(tt.args.module, tt.args.key)
				if !reflect.DeepEqual(got, tt.want) {
					t.Errorf("Load() got = %v, want %v", got, tt.want)
				}
				if got1 != tt.want1 {
					t.Errorf("Load() got1 = %v, want %v", got1, tt.want1)
				}
			})
		}
	}
}

func Test_genkey(t *testing.T) {
	type args struct {
		module constant.Module
		key    string
	}
	tests := []struct {
		name string
		args args
		want string
	}{
		{
			name: "test1",
			args: args{
				module: constant.ModuleClientEtcd,
				key:    "key",
			},
			want: "5:key",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := genkey(tt.args.module, tt.args.key); got != tt.want {
				t.Errorf("genkey() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestGenkeyNoCollision(t *testing.T) {
	a := genkey(constant.Module(1), "23x")
	b := genkey(constant.Module(12), "3x")
	if a == b {
		t.Fatalf("genkey collision: %q", a)
	}
}

func TestStoreLoadIsolation(t *testing.T) {
	Store(constant.Module(1), "23x", "first")
	Store(constant.Module(12), "3x", "second")

	if v, ok := Load(constant.Module(1), "23x"); !ok || v != "first" {
		t.Fatalf("unexpected value for module 1: %v, %v", v, ok)
	}
	if v, ok := Load(constant.Module(12), "3x"); !ok || v != "second" {
		t.Fatalf("unexpected value for module 12: %v, %v", v, ok)
	}
}
