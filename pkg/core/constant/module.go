package constant

type Module int

const (
	ModuleInvalid = Module(iota)

	ModuleClientGrpc
	ModuleClientResty
	ModuleClientRedis
	ModuleClientRocketMQ
	ModuleClientEtcd
	ModuleClientConsul
	ModuleClientKafka

	ModuleRegistryEtcd
	ModuleRegistryConsul

	_ // 原 ModuleStoreMongoDB，占位保持后续枚举值兼容
	ModuleStoreGorm
	ModuleStoreTableStore
	ModuleClusterRedis
	ModuleClientSearch
	ModuleStoreElasticsearch
)
