package mongox

import (
	"context"
	"time"

	"github.com/weijinwen/jupiter/pkg/xlog"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

/*
DB: 返回name定义的mysql DB handler
name: 唯一名称
opts: Open Option, 用于覆盖配置文件中定义的配置
example: DB := DB("StdConfig", orm.RawConfig(constant.ConfigKey("mongodb.StdConfig"))
*/

func newSession(config *Config) *mongo.Client {

	// check config param
	isConfigErr(config)

	mps := uint64(config.PoolLimit)

	clientOpts := options.Client()
	clientOpts.MaxPoolSize = &mps
	clientOpts.SocketTimeout = &config.SocketTimeout
	client, err := mongo.Connect(context.Background(), clientOpts.ApplyURI(config.DSN))
	if err != nil {
		config.logger.Panic("dial mongo", xlog.FieldAddr(config.DSN), xlog.Any("error", err))
	}

	// mongo.Connect 不会真正建立连接，这里主动 Ping 一次尽早暴露配置或网络错误
	pingCtx, cancel := context.WithTimeout(context.Background(), config.SocketTimeout)
	err = client.Ping(pingCtx, nil)
	cancel()
	if err != nil {
		disconnectCtx, disconnectCancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = client.Disconnect(disconnectCtx)
		disconnectCancel()
		config.logger.Panic("ping mongo", xlog.FieldAddr(config.DSN), xlog.Any("error", err))
	}

	// 同名实例重建时断开旧连接，避免泄漏
	if old, loaded := _instances.Swap(config.Name, client); loaded {
		if oldClient, ok := old.(*mongo.Client); ok && oldClient != nil && oldClient != client {
			disconnectCtx, disconnectCancel := context.WithTimeout(context.Background(), 5*time.Second)
			_ = oldClient.Disconnect(disconnectCtx)
			disconnectCancel()
		}
	}
	return client
}

func isConfigErr(config *Config) {
	if config.SocketTimeout == time.Duration(0) {
		config.logger.Panic("invalid config", xlog.FieldExtMessage("socketTimeout"))
	}

	if config.PoolLimit == 0 {
		config.logger.Panic("invalid config", xlog.FieldExtMessage("poolLimit"))
	}
}
