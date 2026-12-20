package application

import (
	"os"
	"time"

	"github.com/weijinwen/jupiter/pkg/flag"
)

var (
	appHost  = os.Getenv("JUPITER_APP_HOST")
	hostname string
)

func init() {
	hostname = resolveHostname(os.Hostname)
}

// resolveHostname 获取主机名，失败时依次回落环境变量 HOSTNAME 与 "unknown"，避免导入包即 panic
func resolveHostname(get func() (string, error)) string {
	if hn, err := get(); err == nil && hn != "" {
		return hn
	}
	if hn := os.Getenv("HOSTNAME"); hn != "" {
		return hn
	}
	return "unknown"
}

// 通用状态信息
type RuntimeStats struct {
	IP       string `json:"ip"`
	Hostname string `json:"hostname"`
	Time     string `json:"time"` // 每次展示数据的时间
	Err      string `json:"err"`
}

func NewRuntimeStats() RuntimeStats {
	return RuntimeStats{
		IP:       EnvServerHost(),
		Hostname: Hostname(),
		Time:     time.Now().Format("2006-01-02 15:04:05"),
	}
}

// Hostname gets hostname.
func Hostname() string {
	return hostname
}

// EnvServerHost gets JUPITER_APP_HOST.
func EnvServerHost() string {
	host := flag.String("host")
	if host != "" {
		return host
	}

	if appHost == "" {
		return "127.0.0.1"
	}
	return appHost
}
