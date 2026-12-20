// Copyright 2022 Douyu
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

package worker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"unicode/utf8"
)

// outputKey 任务执行输出在 context 中的键
type outputKey struct{}

// taskOutput 采集单次任务执行的输出。
// 每次 Write 保证内容以换行结尾，便于页面按行展示；并发写入安全。
type taskOutput struct {
	mu        sync.Mutex
	buf       bytes.Buffer
	limit     int
	truncated bool
	progress  atomic.Int32
}

// SetProgress 更新本次执行的进度百分比。仅调度任务上下文支持进度上报。
func SetProgress(ctx context.Context, percent int) error {
	if percent < 0 || percent > 100 {
		return errors.New("worker progress must be between 0 and 100")
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
		if output, ok := ctx.Value(outputKey{}).(*taskOutput); ok {
			output.progress.Store(int32(percent))
			return nil
		}
	}
	return errors.New("worker progress requires a scheduled run")
}

// Write 追加一次输出，内容未以 \n 结尾时自动补一个换行
func (o *taskOutput) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.truncated {
		return len(p), nil
	}
	remaining := o.limit - o.buf.Len()
	if len(p) > remaining {
		// 截断时保留 UTF-8 字符边界。
		for remaining > 0 && !utf8.RuneStart(p[remaining]) {
			remaining--
		}
		o.buf.Write(p[:remaining])
		o.truncated = true
	} else {
		o.buf.Write(p)
		if p[len(p)-1] != '\n' {
			if o.buf.Len() < o.limit {
				o.buf.WriteByte('\n')
			} else {
				o.truncated = true
			}
		}
	}
	return len(p), nil
}

// snapshot 只复制订阅者尚未读取的字节。
func (o *taskOutput) snapshot(offset int) (string, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return string(o.buf.Bytes()[offset:]), o.truncated
}

// String 返回已采集的全部输出
func (o *taskOutput) String() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.buf.String()
}

// withOutput 为任务执行上下文注入输出采集器
func withOutput(ctx context.Context) (context.Context, *taskOutput) {
	output := &taskOutput{limit: 1 << 20}
	return context.WithValue(ctx, outputKey{}, output), output
}

// Output 返回当前任务执行的输出 Writer，任务内写入的内容会随执行日志一起落库。
// 每次 Write 默认补一个换行（内容已以 \n 结尾时不重复补），方便按行展示。
// 不在调度任务上下文中时返回 io.Discard。
func Output(ctx context.Context) io.Writer {
	if ctx == nil {
		return io.Discard
	}
	if output, ok := ctx.Value(outputKey{}).(*taskOutput); ok {
		return output
	}
	return io.Discard
}

// Writeln 向任务输出写入一行，语义同 fmt.Fprintln：参数之间加空格、末尾换行。
// 不在调度任务上下文中时静默丢弃。
func Writeln(ctx context.Context, args ...any) {
	_, _ = fmt.Fprintln(Output(ctx), args...)
}
