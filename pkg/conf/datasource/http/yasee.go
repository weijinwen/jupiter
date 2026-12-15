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

package http

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"sync"
	"time"

	"github.com/go-resty/resty/v2"
	"github.com/weijinwen/jupiter/pkg/util/xgo"
	"github.com/weijinwen/jupiter/pkg/xlog"
)

/*
基于http的配置轮询的配置获取
*/
type yaseeDataSource struct {
	lastRevision int64
	enableWatch  bool
	client       *resty.Client
	addr         string
	changed      chan struct{}
	done         chan struct{}
	data         string
	mu           sync.RWMutex
	closed       bool
	closeOnce    sync.Once
}

// default client resp struct
type yaseeRes struct {
	Code int        `json:"code"`
	Msg  string     `json:"msg"`
	Data ConfigData `json:"data"`
}

// ConfigData ...
type ConfigData struct {
	Content      string `json:"content"`
	LastRevision int64  `json:"last_revision"`
}

// NewDataSource ...
func NewDataSource(addr string, enableWatch bool) *yaseeDataSource {
	yasee := &yaseeDataSource{
		client:      resty.New(),
		addr:        addr,
		enableWatch: enableWatch,
	}
	if enableWatch {
		yasee.changed = make(chan struct{}, 1)
		yasee.done = make(chan struct{})
		xgo.Go(yasee.watch)
	}
	return yasee
}

// ReadConfig ...
func (y *yaseeDataSource) ReadConfig() ([]byte, error) {
	// 检查watch 如果watch为真，走长轮询逻辑
	if y.enableWatch {
		y.mu.RLock()
		data := y.data
		y.mu.RUnlock()
		if data != "" {
			return []byte(data), nil
		}
	}
	content, err := y.getConfigInner(y.addr, y.enableWatch)
	if err != nil {
		return nil, err
	}
	if y.enableWatch {
		y.mu.Lock()
		if y.data == "" {
			y.data = content
		}
		y.mu.Unlock()
	}
	return []byte(content), nil
}

// IsConfigChanged ...
func (y *yaseeDataSource) IsConfigChanged() <-chan struct{} {
	return y.changed
}

// Close ...
func (y *yaseeDataSource) Close() error {
	y.closeOnce.Do(func() {
		y.mu.Lock()
		y.closed = true
		if y.done != nil {
			close(y.done)
		}
		if y.changed != nil {
			close(y.changed)
		}
		y.mu.Unlock()
	})
	return nil
}

func (y *yaseeDataSource) sleep(d time.Duration) bool {
	select {
	case <-y.done:
		return false
	case <-time.After(d):
		return true
	}
}

func (y *yaseeDataSource) watch() {
	for {
		select {
		case <-y.done:
			return
		default:
		}
		resp, err := y.client.R().SetQueryParam("watch", strconv.FormatBool(y.enableWatch)).Get(y.addr)
		// client get err
		if err != nil {
			xlog.Jupiter().Error("yaseeDataSource", xlog.String("listenConfig curl err", err.Error()))
			if !y.sleep(time.Second * 1) {
				return
			}
			continue
		}
		if resp.StatusCode() != 200 {
			xlog.Jupiter().Error("yaseeDataSource", xlog.String("listenConfig status err", resp.Status()))
			if !y.sleep(time.Second * 1) {
				return
			}
			continue
		}
		var yaseeRes yaseeRes
		if err := json.Unmarshal(resp.Body(), &yaseeRes); err != nil {
			y.updateConfig(string(resp.Body()), 0)
			if !y.sleep(time.Second * 1) {
				return
			}
			continue
		}
		// default code != 200 means not change
		if yaseeRes.Code != 200 {
			xlog.Jupiter().Info("yaseeDataSource", xlog.Int64("code", int64(yaseeRes.Code)))
			if !y.sleep(time.Second * 1) {
				return
			}
			continue
		}
		y.updateConfig(yaseeRes.Data.Content, yaseeRes.Data.LastRevision)
	}
}

func (y *yaseeDataSource) updateConfig(data string, version int64) {
	y.mu.Lock()
	defer y.mu.Unlock()
	if y.closed {
		return
	}
	// record the config change data
	y.data = data
	y.lastRevision = version
	xlog.Jupiter().Info("yaseeDataSource", xlog.String("change", data))
	if y.changed != nil {
		select {
		case y.changed <- struct{}{}:
		default:
		}
	}
}

func (y *yaseeDataSource) getConfigInner(addr string, enableWatch bool) (string, error) {
	urlParse, err := url.Parse(addr)
	if err != nil {
		return "", fmt.Errorf("config addr is wrong, err:%v", err.Error())
	}
	appName := urlParse.Query().Get("name")
	appEnv := urlParse.Query().Get("env")
	target := urlParse.Query().Get("target")
	port := urlParse.Query().Get("port")
	commonKey := fmt.Sprintf("%s-%s-%s-%s", appName, appEnv, target, port)
	if commonKey == "" {
		return "", fmt.Errorf("config check key is null")
	}

	content, err := y.getConfig(addr, enableWatch)
	if err != nil {
		cached, readErr := ReadConfigFromFile(commonKey, "configCacheDir")
		if readErr != nil {
			return "", errors.New("read config from both server and cache fail")
		}
		return cached, nil
	}
	WriteConfigToFile(commonKey, "configCacheDir", content)
	return content, nil
}

func (y *yaseeDataSource) getConfig(addr string, enableWatch bool) (string, error) {
	resp, err := y.client.SetDebug(false).R().SetQueryParam("watch", strconv.FormatBool(enableWatch)).Get(addr)
	if err != nil {
		return "", errors.New("get config err")
	}
	if resp.StatusCode() != 200 {
		return "", fmt.Errorf("get config reply err code:%v", resp.Status())
	}
	configRes := yaseeRes{}
	if err := json.Unmarshal(resp.Body(), &configRes); err != nil {
		return string(resp.Body()), nil
	}
	if configRes.Code != 200 {
		return "", fmt.Errorf("get config reply err code:%v", resp.Status())
	}
	return configRes.Data.Content, nil
}
