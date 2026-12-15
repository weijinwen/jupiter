package jupiter_test

import (
	"os"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/gin-gonic/gin"
	"github.com/weijinwen/jupiter"
	"github.com/weijinwen/jupiter/pkg/client/redis"
	"github.com/weijinwen/jupiter/pkg/conf"
	"github.com/weijinwen/jupiter/pkg/server/xgin"
	"github.com/weijinwen/jupiter/pkg/store/gorm"
	"github.com/weijinwen/jupiter/pkg/xlog"
)

// Example_quickstart 演示 docs/quickstart.md 中的最小应用写法。
func Example_quickstart() {
	app, err := jupiter.New()
	if err != nil {
		panic(err)
	}

	ginServer := xgin.StdConfig("http").MustBuild()
	ginServer.GET("/health", func(c *gin.Context) {
		c.JSON(200, gin.H{"status": "ok"})
	})
	_ = app.Serve(ginServer)

	if err := app.Run(); err != nil {
		panic(err)
	}
}

// Example_configFromReader 演示 docs/config.md 中代码加载配置的写法。
func Example_configFromReader() {
	f, err := os.Open("config.toml")
	if err != nil {
		panic(err)
	}
	defer f.Close()

	if err := conf.LoadFromReader(f, toml.Unmarshal); err != nil {
		panic(err)
	}
}

// Example_componentConfig 演示各组件的配置构建入口。
func Example_componentConfig() {
	ginServer := xgin.DefaultConfig().
		WithHost("0.0.0.0").
		WithPort(8080).
		MustBuild()
	_ = ginServer

	redisClient := redis.StdConfig("default").MustSingleton()
	_ = redisClient

	db := gorm.StdConfig("default").MustBuild()
	_ = db
}

// Example_xlog 演示 docs/quickstart.md 与 docs/xlog.md 中的日志用法。
func Example_xlog() {
	logger := xlog.Jupiter()
	logger.Info("应用启动成功", xlog.String("module", "example"))
	logger.Error("发生错误", xlog.String("module", "example"))
	logger.Sugar().Infof("started at %s", time.Now().Format(time.RFC3339))
}
