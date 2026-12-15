package constant

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestConfigKey(t *testing.T) {
	old := GetConfigPrefix()
	t.Cleanup(func() { SetConfigPrefix(old) })
	SetConfigPrefix("jupiter")

	assert.Equal(t, "jupiter.server.http", ConfigKey("server.http"))
	assert.Equal(t, "jupiter.server.http", ConfigKey("server", "http"))
	assert.Equal(t, "jupiter.a.b.c", ConfigKey("a", "b", "c"))
	assert.Equal(t, "jupiter.", ConfigKey())
}

func TestSetConfigPrefix(t *testing.T) {
	old := GetConfigPrefix()
	t.Cleanup(func() { SetConfigPrefix(old) })

	SetConfigPrefix("app")
	assert.Equal(t, "app", GetConfigPrefix())
	assert.Equal(t, "app.server.hertz", ConfigKey("server.hertz"))

	// 空前缀时不添加前导点
	SetConfigPrefix("")
	assert.Equal(t, "", GetConfigPrefix())
	assert.Equal(t, "server.hertz", ConfigKey("server.hertz"))
	assert.Equal(t, "a.b", ConfigKey("a", "b"))
	assert.Equal(t, "", ConfigKey())

	SetConfigPrefix("jupiter")
	assert.Equal(t, "jupiter.database.default", ConfigKey("database.default"))
}

func TestModuleValues(t *testing.T) {
	assert.Equal(t, Module(0), Module(ModuleInvalid))
	assert.Equal(t, Module(3), Module(ModuleClientRedis))
	assert.Equal(t, Module(11), Module(ModuleStoreGorm))
	assert.Equal(t, Module(15), Module(ModuleStoreElasticsearch))

	modules := []Module{
		ModuleClientGrpc, ModuleClientResty, ModuleClientRedis, ModuleClientRocketMQ,
		ModuleClientEtcd, ModuleClientConsul, ModuleClientKafka,
		ModuleRegistryEtcd, ModuleRegistryConsul,
		ModuleStoreMongoDB, ModuleStoreGorm, ModuleStoreTableStore,
		ModuleClusterRedis, ModuleClientSearch, ModuleStoreElasticsearch,
	}
	seen := make(map[Module]bool, len(modules))
	for _, m := range modules {
		assert.False(t, seen[m], "module value %d duplicated", m)
		seen[m] = true
		assert.NotEqual(t, ModuleInvalid, m)
	}
}

func TestEnvConstants(t *testing.T) {
	assert.Equal(t, "SENTINEL_LOG_DIR", EnvKeySentinelLogDir)
	assert.Equal(t, "SENTINEL_APP_NAME", EnvKeySentinelAppName)
	assert.Equal(t, "APP_NAME", EnvAppName)
	assert.Equal(t, "APP_ID", EnvAppID)
	assert.Equal(t, "APP_DEPLOYMENT", EnvDeployment)
	assert.Equal(t, "APP_LOG_DIR", EnvAppLogDir)
	assert.Equal(t, "APP_MODE", EnvAppMode)
	assert.Equal(t, "APP_REGION", EnvAppRegion)
	assert.Equal(t, "APP_ZONE", EnvAppZone)
	assert.Equal(t, "APP_HOST", EnvAppHost)
	assert.Equal(t, "APP_INSTANCE", EnvAppInstance)
	assert.Equal(t, "POD_IP", EnvPOD_IP)
	assert.Equal(t, "POD_NAME", EnvPOD_NAME)

	assert.Equal(t, "", DefaultDeployment)
	assert.Equal(t, "", DefaultRegion)
	assert.Equal(t, "", DefaultZone)
	assert.Equal(t, "__group", KeyBalanceGroup)
	assert.Equal(t, "default", DefaultBalanceGroup)
}
